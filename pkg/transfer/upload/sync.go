package upload

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/lookup"
	"github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/pointer"

	"github.com/calypr/git-drs/pkg/logger"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

type batchSyncSession struct {
	ctx              context.Context
	rt               *pushRuntime
	reporter         UploadProgressReporter
	filesByOID       map[string]pushFile
	oids             []string
	drsObjByOID      map[string]*drsapi.DrsObject
	localRecords     map[string]*drsapi.DrsObject
	existingByHash   map[string][]drsapi.DrsObject
	presentInScope   map[string]bool
	noScopedPresence bool
	uploadRequired   map[string]bool
	unavailable      []string
	worktreeRoot     string
}

func (s *batchSyncSession) debug(message string, args ...any) {
	if s != nil && s.rt != nil && s.rt.Logger != nil {
		s.rt.Logger.DebugContext(s.ctx, message, args...)
	}
}

type pushFile struct {
	info         lfs.LfsFileInfo
	paths        []string
	sizeConflict bool
}

// Options describes local paths and transfer tuning for a push.
type Options struct {
	Tuning         Tuning
	ObjectsRoot    string
	DRSObjectsRoot string
	WorktreeRoot   string
	Recheck        bool // Prefetch scoped presence for every normalized OID before processing batches.
}

func Sync(ctx context.Context, cl *drs.Connection, files map[string]lfs.LfsFileInfo, options Options, reporter UploadProgressReporter) error {
	session := &batchSyncSession{
		ctx:            ctx,
		rt:             newPushRuntime(cl, options),
		worktreeRoot:   options.WorktreeRoot,
		reporter:       reporter,
		drsObjByOID:    make(map[string]*drsapi.DrsObject),
		uploadRequired: make(map[string]bool),
	}
	if len(files) == 0 {
		return nil
	}
	session.debug("normalizing push files")
	session.normalizeFiles(files)
	log := logger.RepositoryLogger(session.rt.Logger)
	log.InfoContext(ctx, "checking push metadata", "objects", len(session.oids))
	oids := session.oids
	total := len(oids)
	var scopedPresence map[string]bool
	if options.Recheck {
		// Rechecks need the full presence snapshot before processing any batch so
		// every 250-object batch can reuse these results without another request.
		var presenceErr error
		scopedPresence, presenceErr = session.lookupScopedPresence()
		if presenceErr != nil {
			return presenceErr
		}
	}
	for start := 0; start < total; start += metadataRegisterBatchSize {
		end := min(start+metadataRegisterBatchSize, total)
		session.status("DRS: synchronizing objects %d-%d of %d", start+1, end, total)
		if err := session.syncObjects(oids[start:end], scopedPresence); err != nil {
			return err
		}
	}

	if len(session.unavailable) > 0 {
		examples := session.unavailable[:min(len(session.unavailable), 3)]
		return fmt.Errorf("%d required payload(s) unavailable locally. Restore the original files and rerun git drs push. Missing examples: %s",
			len(session.unavailable), strings.Join(examples, ", "))
	}
	return nil
}

func (s *batchSyncSession) status(format string, args ...any) {
	if s.reporter != nil {
		s.reporter.OnStatus(fmt.Sprintf(format, args...))
	}
}

func (s *batchSyncSession) syncObjects(oids []string, scopedPresence map[string]bool) error {
	s.oids = oids
	clear(s.drsObjByOID)
	clear(s.localRecords)
	clear(s.uploadRequired)
	if scopedPresence == nil {
		var err error
		scopedPresence, err = s.lookupScopedPresence()
		if err != nil {
			return err
		}
	}
	if err := s.lookupMetadata(scopedPresence); err != nil {
		return err
	}
	registrations, err := s.planMetadataRegistration()
	if err != nil {
		return err
	}
	receipts := make(map[string]string, len(registrations))
	retargeted := make(map[string]bool)
	for _, registration := range registrations {
		oid := registration.oid
		if !s.uploadRequired[oid] {
			continue
		}
		if s.presentInScope[oid] {
			existing, err := lookup.FindMatchingRecord(s.existingByHash[oid], s.rt.Scope.Organization, s.rt.Scope.Project)
			if err != nil {
				return fmt.Errorf("resolve current upload target for oid %s: %w", oid, err)
			}
			retargeted[oid] = firstAccessURL(existing) != firstAccessURL(s.drsObjByOID[oid])
		}
		receipt, err := uploadedPushReceiptPath(s.rt, oid, s.filesByOID[oid].info, s.drsObjByOID[oid])
		if err != nil {
			return err
		}
		if receipt == "" {
			continue
		}
		if retargeted[oid] {
			receipt += ".target-v2"
		}
		receipts[oid] = receipt
		if info, err := os.Lstat(receipt); err == nil && !s.rt.Tuning.ForceUpload {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("upload receipt for oid %s is not a regular file", oid)
			}
			s.uploadRequired[oid] = false
			s.debug("resuming metadata registration for uploaded payload", "oid", oid)
			candidate := uploadCandidate{oid: oid, file: s.filesByOID[oid].info, obj: s.drsObjByOID[oid]}
			if err := removeSnapshotAfterReceipt(s.rt, candidate); err != nil {
				if log := logger.RepositoryLogger(s.rt.Logger); log != nil {
					log.WarnContext(s.ctx, "could not remove retained upload snapshot", "oid", oid, "error", err)
				}
			}
		} else if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("check upload receipt for oid %s: %w", oid, err)
		}
	}
	unavailableBefore := len(s.unavailable)
	candidates, err := s.identifyUploadCandidates()
	if err != nil {
		return err
	}
	for i := range candidates {
		candidates[i].receipt = receipts[candidates[i].oid]
		candidates[i].retarget = retargeted[candidates[i].oid]
	}
	if len(candidates) > 0 {
		if err := s.executeUploadPlan(candidates); err != nil {
			return err
		}
	}
	if len(s.unavailable) > unavailableBefore {
		return nil
	}
	if err := s.registerMetadata(registrations); err != nil {
		return err
	}
	for _, path := range receipts {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove completed upload receipt: %w", err)
		}
	}
	return nil
}

func (s *batchSyncSession) normalizeFiles(files map[string]lfs.LfsFileInfo) {
	s.filesByOID = make(map[string]pushFile, len(files))
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		f := files[path]
		oid := record.NormalizeOid(f.Oid)
		if oid == "" {
			continue
		}
		// DRS URI pointers identify an existing remote object; they are not
		// SHA-256 checksums. Leave them to the URI-aware fetch path rather than
		// sending the authority/object value through checksum lookup,
		// registration, or upload synchronization.
		if pointer.IsDRSURI(oid) {
			s.debug("skipping DRS URI pointer during checksum push synchronization", "oid", oid)
			continue
		}
		if f.Name == "" {
			f.Name = path
		}
		entry, exists := s.filesByOID[oid]
		if !exists {
			f.Oid = oid
			entry.info = f
			s.oids = append(s.oids, oid)
		} else if f.Size != entry.info.Size {
			entry.sizeConflict = true
		}
		if f.Name != "" && !slices.Contains(entry.paths, f.Name) {
			entry.paths = append(entry.paths, f.Name)
		}
		s.filesByOID[oid] = entry
	}
	sort.Strings(s.oids)
}
