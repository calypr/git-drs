package upload

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/calypr/git-drs/pkg/drs/lookup"
	localdrsobject "github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/drslog"
	"github.com/calypr/git-drs/pkg/gitrepo/lfs"
	remoteruntime "github.com/calypr/git-drs/pkg/remote"
	"github.com/calypr/git-drs/pkg/remote/config"
	"github.com/calypr/git-drs/pkg/transfer/progress"
	drsapi "github.com/calypr/syfon/apigen/drs"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	syaccess "github.com/calypr/syfon/client/access"
	sycommon "github.com/calypr/syfon/client/common"
	"github.com/calypr/syfon/client/hash"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

type UploadProgressReporter interface {
	OnMetadataPlan(progress.MetadataPlanSummary)
	OnMetadataProgress(progress.MetadataProgressEvent)
	OnUploadPlan(progress.UploadPlanSummary)
	OnUploadProgress(progress.UploadProgressEvent)
}

type batchSyncSession struct {
	ctx            context.Context
	rt             *pushRuntime
	reporter       UploadProgressReporter
	filesByOID     map[string]pushFile
	oids           []string
	drsObjByOID    map[string]*drsapi.DrsObject
	existingByHash map[string][]drsapi.DrsObject
	presentInScope map[string]bool
	uploadRequired map[string]bool
	unavailable    []string
	worktreeRoot   string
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

type uploadCandidate struct {
	oid          string
	obj          *drsapi.DrsObject
	file         lfs.LfsFileInfo
	size         int64
	src          string
	unregistered bool
	retarget     bool
	receipt      string
}

type pushRegistration struct {
	oid    string
	record internalapi.InternalRecord
}

const metadataLookupBatchSize = 500
const metadataExistenceBatchSize = 10000
const metadataRegisterBatchSize = 250

func Sync(cl *remoteruntime.GitContext, ctx context.Context, files map[string]lfs.LfsFileInfo, reporter UploadProgressReporter) error {
	session := &batchSyncSession{
		ctx:            ctx,
		rt:             newPushRuntime(cl),
		reporter:       reporter,
		drsObjByOID:    make(map[string]*drsapi.DrsObject),
		uploadRequired: make(map[string]bool),
	}
	if len(files) == 0 {
		return nil
	}
	gitCommonDir, lfsRoot, err := lfs.GetGitRootDirectories(ctx)
	if err != nil {
		return fmt.Errorf("resolve Git object roots: %w", err)
	}
	session.rt.ObjectsRoot = filepath.Join(lfsRoot, "objects")
	session.rt.DRSObjectsRoot = filepath.Join(gitCommonDir, "drs", "lfs", "objects")

	session.debug("normalizing push files")
	session.normalizeFiles(files)
	log := drslog.RepositoryLogger(session.rt.Logger)
	log.InfoContext(ctx, "checking push metadata", "objects", len(session.oids))
	oids := session.oids
	total := len(oids)
	for start := 0; start < total; start += metadataRegisterBatchSize {
		end := min(start+metadataRegisterBatchSize, total)
		fmt.Fprintf(os.Stdout, "DRS: synchronizing objects %d-%d of %d\n", start+1, end, total)
		if err := session.syncObjects(oids[start:end]); err != nil {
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

func (s *batchSyncSession) syncObjects(oids []string) error {
	s.oids = oids
	clear(s.drsObjByOID)
	clear(s.uploadRequired)
	scopedPresence, err := s.lookupScopedPresence()
	if err != nil {
		return err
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
		if _, err := os.Stat(receipt); err == nil && !s.rt.Tuning.ForceUpload {
			s.uploadRequired[oid] = false
			s.debug("resuming metadata registration for uploaded payload", "oid", oid)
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
		oid := localdrsobject.NormalizeOid(f.Oid)
		if oid == "" {
			continue
		}
		// DRS URI pointers identify an existing remote object; they are not
		// SHA-256 checksums. Leave them to the URI-aware fetch path rather than
		// sending the authority/object value through checksum lookup,
		// registration, or upload synchronization.
		if lfs.IsDRSURI(oid) {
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

func (s *batchSyncSession) lookupScopedPresence() (map[string]bool, error) {
	if strings.TrimSpace(s.rt.Scope.Organization) == "" || strings.TrimSpace(s.rt.Scope.Project) == "" {
		s.debug("bulk missing sha256 check requires an organization and project; using legacy metadata lookup")
		return nil, nil
	}
	present := make(map[string]bool, len(s.oids))
	batches := chunkStrings(s.oids, metadataExistenceBatchSize)
	for idx, batch := range batches {
		fmt.Fprintf(os.Stdout, "DRS: checking remote metadata existence batch %d/%d (%d object(s))\n", idx+1, len(batches), len(batch))
		s.debug("metadata existence lookup batch", "batch", idx+1, "batches", len(batches), "size", len(batch))
		missing, err := lookup.MissingSHA256ForScope(s.ctx, s.rt.API, batch)
		if err != nil {
			if errors.Is(err, lookup.ErrBulkMissingSHA256Unsupported) {
				fmt.Fprintln(os.Stdout, "DRS: remote Syfon does not support bulk SHA-256 existence checks; falling back to legacy metadata lookup")
				s.debug("bulk missing sha256 endpoint unsupported; using legacy metadata lookup")
				return nil, nil
			}
			return nil, fmt.Errorf("batch metadata existence check failed: %w", err)
		}
		missingSet := make(map[string]struct{}, len(missing))
		for _, oid := range missing {
			missingSet[strings.ToLower(localdrsobject.NormalizeOid(oid))] = struct{}{}
		}
		for _, oid := range batch {
			_, isMissing := missingSet[strings.ToLower(localdrsobject.NormalizeOid(oid))]
			present[oid] = !isMissing
		}
	}
	return present, nil
}

func (s *batchSyncSession) lookupMetadata(scopedPresence map[string]bool) error {
	s.existingByHash = make(map[string][]drsapi.DrsObject, len(s.oids))
	s.presentInScope = make(map[string]bool, len(s.oids))
	if scopedPresence == nil {
		return s.lookupMetadataLegacy()
	}
	for _, oid := range s.oids {
		s.presentInScope[oid] = scopedPresence[oid]
	}

	missingOIDs := make([]string, 0)
	for _, oid := range s.oids {
		if !s.presentInScope[oid] {
			missingOIDs = append(missingOIDs, oid)
		}
	}
	if len(missingOIDs) > 0 {
		fmt.Fprintf(os.Stdout, "DRS: checking reusable metadata for %d missing object(s)\n", len(missingOIDs))
		for idx, batch := range chunkStrings(missingOIDs, metadataLookupBatchSize) {
			s.debug("reusable metadata lookup batch", "batch", idx+1, "batches", (len(missingOIDs)+metadataLookupBatchSize-1)/metadataLookupBatchSize, "size", len(batch))
			objectsByHash, err := lookup.ObjectsByHashes(s.ctx, s.rt.API, batch)
			if err != nil {
				return fmt.Errorf("reusable metadata lookup failed: %w", err)
			}
			for _, oid := range batch {
				s.existingByHash[oid] = append(s.existingByHash[oid], objectsByHash[oid]...)
			}
		}
	}

	urlOIDs := make([]string, 0)
	for _, oid := range s.oids {
		if !s.presentInScope[oid] {
			continue
		}
		pending, err := hasPendingPushUpload(s.rt, oid)
		if err != nil {
			return fmt.Errorf("check pending upload for oid %s: %w", oid, err)
		}
		if s.rt.Tuning.ForceUpload || pending {
			urlOIDs = append(urlOIDs, oid)
			continue
		}
		localObj, err := localdrsobject.ReadObject(s.rt.DRSObjectsRoot, oid)
		if err == nil && localObj != nil && firstAccessURL(localObj) != "" {
			urlOIDs = append(urlOIDs, oid)
		}
	}
	for _, batch := range chunkStrings(urlOIDs, metadataLookupBatchSize) {
		objectsByHash, err := lookup.ObjectsByHashesForScope(s.ctx, s.rt.API, batch)
		if err != nil {
			return fmt.Errorf("targeted metadata lookup failed: %w", err)
		}
		for _, oid := range batch {
			s.existingByHash[oid] = objectsByHash[oid]
		}
	}
	return nil
}

func (s *batchSyncSession) lookupMetadataLegacy() error {
	batches := chunkStrings(s.oids, metadataLookupBatchSize)
	for idx, batch := range batches {
		fmt.Fprintf(os.Stdout, "DRS: checking remote metadata batch %d/%d (%d checksum(s), one Syfon request)\n", idx+1, len(batches), len(batch))
		s.debug("metadata lookup batch", "batch", idx+1, "batches", len(batches), "size", len(batch))
		objectsByHash, err := lookup.ObjectsByHashes(s.ctx, s.rt.API, batch)
		if err != nil {
			return fmt.Errorf("batch hash lookup failed: %w", err)
		}
		for _, oid := range batch {
			s.existingByHash[oid] = append(s.existingByHash[oid], objectsByHash[oid]...)
		}
	}
	for _, oid := range s.oids {
		if match, err := lookup.FindMatchingRecord(s.existingByHash[oid], s.rt.Scope.Organization, s.rt.Scope.Project); err == nil && match != nil {
			s.presentInScope[oid] = true
		}
	}
	return nil
}

func chunkStrings(items []string, size int) [][]string {
	if len(items) == 0 {
		return nil
	}
	if size <= 0 || len(items) <= size {
		return [][]string{items}
	}
	chunks := make([][]string, 0, (len(items)+size-1)/size)
	for start := 0; start < len(items); start += size {
		end := start + size
		if end > len(items) {
			end = len(items)
		}
		chunks = append(chunks, items[start:end])
	}
	return chunks
}

func (s *batchSyncSession) planMetadataRegistration() ([]pushRegistration, error) {
	var registrations []pushRegistration
	register := func(oid string, obj *drsapi.DrsObject) {
		registrations = append(registrations, pushRegistration{oid: oid, record: s.metadataRecordForOID(oid, obj)})
	}

	for idx, oid := range s.oids {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		if idx > 0 && idx%500 == 0 {
			s.debug("processing metadata object", "object", idx, "total", len(s.oids))
		}
		recs, lookedUp := s.existingByHash[oid]
		if s.presentInScope[oid] && !lookedUp && !s.rt.Tuning.ForceUpload {
			continue
		}
		pendingUpload, err := hasPendingPushUpload(s.rt, oid)
		if err != nil {
			return nil, fmt.Errorf("check pending upload for oid %s: %w", oid, err)
		}
		obj, err := s.getOrCreateDRSObjectCandidate(oid)
		if err != nil {
			return nil, err
		}
		s.drsObjByOID[oid] = obj

		if s.presentInScope[oid] {
			match, matchErr := lookup.FindMatchingRecord(recs, s.rt.Scope.Organization, s.rt.Scope.Project)
			if matchErr != nil || match == nil {
				if s.rt.Tuning.ForceUpload {
					return nil, fmt.Errorf("force upload requires the existing scoped record for oid %s", oid)
				}
				return nil, fmt.Errorf("cannot resolve the existing scoped record for oid %s", oid)
			}
			s.drsObjByOID[oid] = match
			if localObj, readErr := localdrsobject.ReadObject(s.rt.DRSObjectsRoot, oid); readErr == nil {
				if localURL := firstAccessURL(localObj); localURL != "" && localURL != firstAccessURL(match) {
					obj.Id = match.Id
					s.drsObjByOID[oid] = obj
					register(oid, obj)
				}
			}
			s.uploadRequired[oid] = s.rt.Tuning.ForceUpload || pendingUpload
			continue
		}
		if len(recs) == 0 {
			// add-url deliberately does not place payload bytes in the local LFS
			// cache. Its locally stored DRS object is nevertheless actionable
			// because it points at an existing external object. Register that
			// metadata without scheduling an upload.
			if localObjectHasResolvableAccessMethod(s.rt.DRSObjectsRoot, oid) {
				s.drsObjByOID[oid] = obj
				register(oid, obj)
				s.uploadRequired[oid] = pendingUpload
				continue
			}

			register(oid, obj)
			s.uploadRequired[oid] = true
			continue
		}
		if match, err := lookup.FindMatchingRecord(recs, s.rt.Scope.Organization, s.rt.Scope.Project); err == nil && match != nil {
			s.presentInScope[oid] = true
			// The record is normally already registered in this scope, so avoid
			// rewriting it on every push. An explicit local access URL (for
			// example one created by add-url) is an intentional metadata change,
			// however, and must be propagated even when the server can already
			// resolve the object by checksum.
			localObj, readErr := localdrsobject.ReadObject(s.rt.DRSObjectsRoot, oid)
			localSHA256 := objectSHA256(obj)
			if s.filesByOID[oid].info.Placeholder && readErr != nil && (localSHA256 == "" || strings.EqualFold(localSHA256, oid)) {
				s.drsObjByOID[oid] = match
				s.uploadRequired[oid] = s.rt.Tuning.ForceUpload || pendingUpload
				continue
			}
			localURL := firstAccessURL(obj)
			if readErr == nil && localObj != nil {
				localURL = firstAccessURL(localObj)
			}
			placeholderRegistered := !s.filesByOID[oid].info.Placeholder || localdrsobject.HasPlaceholderChecksum(match, oid)
			remoteSHA256 := objectSHA256(match)
			if localSHA256 != "" && remoteSHA256 != "" && !strings.EqualFold(localSHA256, remoteSHA256) {
				return nil, fmt.Errorf("local sha256 %s conflicts with remote sha256 %s for placeholder oid %s", localSHA256, remoteSHA256, oid)
			}
			if (localURL != "" && localURL != firstAccessURL(match)) || !placeholderRegistered || missingSHA256Checksum(obj, match) {
				s.drsObjByOID[oid] = obj
				register(oid, obj)
				s.uploadRequired[oid] = s.rt.Tuning.ForceUpload || pendingUpload
			} else {
				s.drsObjByOID[oid] = match
				s.uploadRequired[oid] = s.rt.Tuning.ForceUpload || pendingUpload
			}
			continue
		}

		reusable := s.findReusableRecord(recs)
		if reusable != nil && !s.rt.Tuning.ForceUpload {
			reuseObj, err := s.buildReusableScopedObject(oid, reusable)
			if err != nil {
				return nil, err
			}
			s.drsObjByOID[oid] = reuseObj
			register(oid, reuseObj)
			s.uploadRequired[oid] = pendingUpload
			continue
		}

		register(oid, obj)
		s.uploadRequired[oid] = true
	}

	return registrations, nil
}

func (s *batchSyncSession) registerMetadata(registrations []pushRegistration) error {
	if len(registrations) == 0 {
		return nil
	}
	toRegister := make([]internalapi.InternalRecord, 0, len(registrations))
	for _, registration := range registrations {
		toRegister = append(toRegister, registration.record)
	}

	if s.reporter != nil {
		s.reporter.OnMetadataPlan(progress.MetadataPlanSummary{TotalObjects: len(toRegister)})
		s.reporter.OnMetadataProgress(progress.MetadataProgressEvent{
			Completed: 0,
			Total:     len(toRegister),
			Phase:     progress.MetadataProgressRegistering,
		})
	}

	drslog.RepositoryLogger(s.rt.Logger).InfoContext(s.ctx, "registering missing metadata", "records", len(toRegister))
	for start := 0; start < len(toRegister); start += metadataRegisterBatchSize {
		end := start + metadataRegisterBatchSize
		if end > len(toRegister) {
			end = len(toRegister)
		}
		batch := toRegister[start:end]
		registered, err := s.rt.API.Client.InternalAPI().InternalBulkCreateWithResponse(s.ctx, internalapi.InternalBulkCreateJSONRequestBody(
			internalapi.BulkCreateRequest{Records: batch},
		))
		if err != nil {
			return fmt.Errorf("bulk register failed for batch %d-%d: %w", start+1, end, err)
		}
		if registered.JSON201 == nil {
			return fmt.Errorf("bulk register failed for batch %d-%d: unexpected response %d", start+1, end, registered.StatusCode())
		}
		if registered.JSON201.Records == nil || len(*registered.JSON201.Records) != len(batch) {
			return fmt.Errorf("bulk register failed for batch %d-%d: incomplete record response", start+1, end)
		}
		matched := make([]bool, len(batch))
		for _, rec := range *registered.JSON201.Records {
			matchIndex := -1
			for i, requested := range batch {
				if !matched[i] && sameRegistrationIdentity(requested, rec) {
					matchIndex = i
					break
				}
			}
			if matchIndex < 0 {
				return fmt.Errorf("bulk register failed for batch %d-%d: response included an unrequested or mismatched record", start+1, end)
			}
			matched[matchIndex] = true
			if obj := s.drsObjByOID[registrations[start+matchIndex].oid]; obj != nil && strings.TrimSpace(obj.Id) == "" {
				obj.Id = strings.TrimSpace(rec.Did)
			}
		}
		for _, wasMatched := range matched {
			if !wasMatched {
				return fmt.Errorf("bulk register failed for batch %d-%d: response did not confirm every requested record", start+1, end)
			}
		}
		if s.reporter != nil {
			s.reporter.OnMetadataProgress(progress.MetadataProgressEvent{
				Completed: end,
				Total:     len(toRegister),
				Phase:     progress.MetadataProgressRegistering,
			})
		}
	}
	if s.reporter != nil {
		s.reporter.OnMetadataProgress(progress.MetadataProgressEvent{
			Completed: len(toRegister),
			Total:     len(toRegister),
			Phase:     progress.MetadataProgressCompleted,
		})
	}
	return nil
}

func sameRegistrationIdentity(requested, registered internalapi.InternalRecord) bool {
	if requested.Hashes == nil || len(*requested.Hashes) == 0 {
		return false
	}
	if !sameRegistrationScope(requested, registered) {
		return false
	}
	if registered.Hashes == nil {
		return false
	}
	for checksumType, checksum := range *requested.Hashes {
		if (*registered.Hashes)[checksumType] != checksum {
			return false
		}
	}
	return true
}

func sameRegistrationScope(requested, registered internalapi.InternalRecord) bool {
	if sameOptionalString(requested.Organization, registered.Organization) && sameOptionalString(requested.Project, registered.Project) {
		return true
	}
	// Syfon bulk create can return scope through controlled_access alone.
	if registered.Organization != nil || registered.Project != nil || requested.Organization == nil || registered.ControlledAccess == nil {
		return false
	}
	project := ""
	if requested.Project != nil {
		project = *requested.Project
	}
	resource, err := syaccess.ResourcePath(*requested.Organization, project)
	if err != nil || resource == "" {
		return false
	}
	return slices.ContainsFunc(*registered.ControlledAccess, func(value string) bool {
		return syaccess.NormalizeAccessResource(value) == resource
	})
}

func sameOptionalString(requested, registered *string) bool {
	if requested == nil {
		return registered == nil
	}
	return registered != nil && *requested == *registered
}

func (s *batchSyncSession) metadataRecordForOID(oid string, obj *drsapi.DrsObject) internalapi.InternalRecord {
	record := localdrsobject.ConvertToInternalRecord(obj, s.rt.Scope.Organization, s.rt.Scope.Project)
	if s.filesByOID[oid].info.Placeholder {
		hashes := internalapi.HashInfo{"git-drs-placeholder": localdrsobject.PlaceholderChecksumValue(oid)}
		if record.Hashes != nil {
			for checksumType, checksum := range *record.Hashes {
				if strings.EqualFold(strings.TrimSpace(checksumType), "git-drs-placeholder") {
					continue
				}
				if strings.EqualFold(checksumType, "sha256") && localdrsobject.NormalizeOid(checksum) == oid {
					continue
				}
				hashes[checksumType] = checksum
			}
		}
		record.Hashes = &hashes
	}
	return record
}

func missingSHA256Checksum(local, remote *drsapi.DrsObject) bool {
	want := objectSHA256(local)
	return want != "" && objectSHA256(remote) == ""
}

func objectSHA256(obj *drsapi.DrsObject) string {
	if obj == nil {
		return ""
	}
	for _, checksum := range obj.Checksums {
		checksumType := strings.ToLower(strings.TrimSpace(checksum.Type))
		if checksumType == "sha256" || checksumType == "sha-256" {
			return hash.NormalizeChecksum(checksum.Checksum)
		}
	}
	return ""
}

func (s *batchSyncSession) findReusableRecord(records []drsapi.DrsObject) *drsapi.DrsObject {
	for i := range records {
		record := records[i]
		if hasResolvableAccessMethod(&record) {
			return &record
		}
	}
	return nil
}

func (s *batchSyncSession) buildReusableScopedObject(oid string, existing *drsapi.DrsObject) (*drsapi.DrsObject, error) {
	file := s.filesByOID[oid].info
	obj, err := scopedDRSObjectForPush(s.rt, oid, file.Name, file.Size, existing)
	if err != nil {
		return nil, fmt.Errorf("failed to build scoped reusable object for oid %s: %w", oid, err)
	}
	if existing != nil && existing.AccessMethods != nil {
		obj.AccessMethods = existing.AccessMethods
	}
	return obj, nil
}

func (s *batchSyncSession) getOrCreateDRSObjectCandidate(oid string) (*drsapi.DrsObject, error) {
	file := s.filesByOID[oid].info
	if localObj, err := localdrsobject.ReadObject(s.rt.DRSObjectsRoot, oid); err == nil && localObj != nil {
		obj, err := scopedDRSObjectForPush(s.rt, oid, file.Name, file.Size, localObj)
		if err != nil {
			return nil, err
		}
		// add-url records carry an explicit source URL that must survive the
		// normal scoped-object normalization used for push.
		if firstAccessURL(localObj) != "" {
			obj.AccessMethods = localObj.AccessMethods
		}
		return obj, nil
	}
	size := file.Size
	obj, err := scopedDRSObjectForPush(s.rt, oid, file.Name, size, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build drs object for oid %s: %w", oid, err)
	}
	return obj, nil
}

func scopedDRSObjectForPush(rt *pushRuntime, oid string, path string, size int64, existing *drsapi.DrsObject) (*drsapi.DrsObject, error) {
	if rt == nil {
		return existing, nil
	}
	if existing != nil && size < 0 {
		size = existing.Size
	}

	name := strings.TrimSpace(filepath.Base(path))
	if name == "" || name == "." {
		if existing != nil && existing.Name != nil && strings.TrimSpace(*existing.Name) != "" {
			name = strings.TrimSpace(*existing.Name)
		}
	}
	if name == "" || name == "." {
		name = oid
	}

	did := uuid.NewSHA1(localdrsobject.UUIDNamespace, []byte(fmt.Sprintf("%s:%s", rt.Scope.Project, localdrsobject.NormalizeOid(oid)))).String()
	if existing != nil && existing.Id != "" {
		did = existing.Id
	}

	obj, err := localdrsobject.BuildWithPrefix(name, oid, size, did, rt.Scope.Bucket, rt.Scope.Organization, rt.Scope.Project, rt.Scope.StoragePref)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return obj, nil
	}

	if shouldPreserveExistingAccessMethodsForPush(existing, obj, oid) {
		obj.AccessMethods = existing.AccessMethods
	}

	obj.Aliases = existing.Aliases
	obj.Checksums = existing.Checksums
	obj.Contents = existing.Contents
	obj.Description = existing.Description
	obj.MimeType = existing.MimeType
	if existing.Version != nil {
		obj.Version = existing.Version
	}
	if !existing.CreatedTime.IsZero() {
		obj.CreatedTime = existing.CreatedTime
	}
	if existing.UpdatedTime != nil {
		obj.UpdatedTime = existing.UpdatedTime
	}
	return obj, nil
}

func shouldPreserveExistingAccessMethodsForPush(existing *drsapi.DrsObject, generated *drsapi.DrsObject, oid string) bool {
	existingURL := firstAccessURL(existing)
	if existingURL == "" {
		return false
	}
	generatedURL := firstAccessURL(generated)
	if existingURL == generatedURL {
		return true
	}
	existingBucket, existingKey, existingOK := parseStorageURL(existingURL)
	if !existingOK {
		return true
	}
	generatedBucket, generatedKey, generatedOK := parseStorageURL(generatedURL)
	normalizedOID := strings.Trim(strings.TrimPrefix(strings.TrimSpace(oid), "sha256:"), "/")
	existingKey = strings.Trim(existingKey, "/")
	if strings.EqualFold(existingBucket, "objects") {
		return false
	}
	if generatedOK && existingKey == "" {
		return false
	}
	if generatedOK && !strings.EqualFold(existingBucket, generatedBucket) && existingKey == normalizedOID {
		return false
	}
	if generatedOK && existingKey == generatedKey && strings.EqualFold(existingBucket, generatedBucket) {
		return true
	}
	return true
}

func firstAccessURL(obj *drsapi.DrsObject) string {
	if obj == nil || obj.AccessMethods == nil || len(*obj.AccessMethods) == 0 {
		return ""
	}
	am := (*obj.AccessMethods)[0]
	if am.AccessUrl == nil {
		return ""
	}
	return strings.TrimSpace(am.AccessUrl.Url)
}

func parseStorageURL(raw string) (bucket string, key string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "s3", "gs", "azblob":
		return u.Host, strings.Trim(u.Path, "/"), true
	default:
		return "", "", false
	}
}

func (s *batchSyncSession) identifyUploadCandidates() ([]uploadCandidate, error) {
	candidates := make([]uploadCandidate, 0)
	for _, oid := range s.oids {
		if !s.rt.Tuning.ForceUpload && !s.uploadRequired[oid] {
			continue
		}

		entry := s.filesByOID[oid]
		file := entry.info
		if entry.sizeConflict {
			return nil, fmt.Errorf("aliases for oid %s declare conflicting sizes; refusing to upload or register a payload with ambiguous size", oid)
		}
		if s.worktreeRoot == "" {
			root, rootErr := resolveUploadWorktreeRoot(s.ctx)
			if rootErr != nil {
				return nil, rootErr
			}
			s.worktreeRoot = root
		}
		srcPath, canUpload, sourceErr := resolveUploadSourcePathsAt(s.ctx, s.rt.ObjectsRoot, oid, entry.paths, file.IsPointer, s.worktreeRoot)
		if ctxErr := s.ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		obj := s.drsObjByOID[oid]
		candidate := uploadCandidate{oid: oid, obj: obj, file: file, src: srcPath, unregistered: !s.presentInScope[oid]}
		if s.rt != nil && strings.TrimSpace(s.rt.DRSObjectsRoot) != "" && obj != nil {
			expected := uploadChecksumForCandidate(file, obj)
			snapshotPath, snapshotErr := verifiedUploadSnapshotPath(s.rt, candidate, expected)
			if snapshotErr != nil {
				return nil, snapshotErr
			}
			if info, statErr := os.Lstat(snapshotPath); statErr == nil {
				if !canUpload && info.Mode().IsRegular() {
					// Upload code verifies this file again under the stable staging lock.
					// If another process finishes and removes it first, failing is safe.
					srcPath, canUpload, sourceErr = snapshotPath, true, nil
				}
			} else if !os.IsNotExist(statErr) {
				return nil, fmt.Errorf("inspect retained upload snapshot %s: %w", snapshotPath, statErr)
			}
		}
		if !canUpload {
			if sourceErr != nil && !file.IsPointer {
				return nil, fmt.Errorf("failed to resolve upload source for oid %s: %w", oid, sourceErr)
			}
			s.unavailable = append(s.unavailable, fmt.Sprintf("%q (sha256:%s)", file.Name, oid))
			if log := drslog.RepositoryLogger(s.rt.Logger); log != nil {
				log.WarnContext(s.ctx, "skipping upload without local payload",
					"stage", "resolve local payload", "oid", oid, "file", file.Name, "source_error", sourceErr)
			}
			continue
		}

		stat, err := os.Lstat(srcPath)
		if err != nil {
			return nil, fmt.Errorf("failed to stat upload source %s: %w", srcPath, err)
		}
		if !stat.Mode().IsRegular() {
			return nil, fmt.Errorf("upload source %s is not a regular file", srcPath)
		}

		candidate.src = srcPath
		candidate.size = stat.Size()
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

func resolveUploadWorktreeRoot(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolve upload worktree root: %w", err)
	}
	root := strings.TrimSuffix(string(output), "\n")
	if root == "" || !filepath.IsAbs(root) {
		return "", fmt.Errorf("Git returned invalid upload worktree root %q", root)
	}
	return filepath.Clean(root), nil
}

func hasResolvableAccessMethod(obj *drsapi.DrsObject) bool {
	if obj == nil || obj.AccessMethods == nil || len(*obj.AccessMethods) == 0 {
		return false
	}
	for _, am := range *obj.AccessMethods {
		if strings.TrimSpace(string(am.Type)) == "" || am.AccessUrl == nil {
			continue
		}
		if strings.TrimSpace(am.AccessUrl.Url) != "" {
			return true
		}
	}
	return false
}

func localObjectHasResolvableAccessMethod(objectsRoot, oid string) bool {
	obj, err := localdrsobject.ReadObject(objectsRoot, oid)
	return err == nil && hasResolvableAccessMethod(obj)
}

func (s *batchSyncSession) executeUploadPlan(candidates []uploadCandidate) (retErr error) {
	threshold := s.rt.Tuning.MultiPartThreshold
	if threshold <= 0 {
		threshold = config.DefaultMultipartThresholdMiB * 1024 * 1024
	}
	concurrency := s.rt.Tuning.UploadConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}

	small, large := splitCandidatesByThreshold(candidates, threshold)
	log := drslog.RepositoryLogger(s.rt.Logger)
	plan := buildUploadPlanSummary(candidates)
	start := time.Now()
	var completedFiles, completedBytes atomic.Int64
	log.InfoContext(s.ctx, "upload plan prepared", "total", plan.TotalFiles, "bytes", plan.TotalBytes,
		"parallel_small", len(small), "sequential_large", len(large), "concurrency", concurrency, "multipart_threshold_bytes", threshold)
	defer func() {
		fields := []any{"total", plan.TotalFiles, "completed", completedFiles.Load(),
			"remaining", int64(plan.TotalFiles) - completedFiles.Load(), "completed_bytes", completedBytes.Load(), "elapsed", time.Since(start)}
		if retErr != nil {
			log.ErrorContext(s.ctx, "upload plan failed", append(fields, "error", retErr)...)
			return
		}
		log.InfoContext(s.ctx, "upload plan completed", fields...)
	}()
	upload := func(ctx context.Context, c uploadCandidate, multipart bool) error {
		if err := s.uploadCandidate(ctx, c, multipart); err != nil {
			return err
		}
		completedFiles.Add(1)
		completedBytes.Add(c.size)
		return nil
	}
	if s.reporter != nil {
		s.reporter.OnUploadPlan(plan)
	}

	if len(small) > 0 {
		eg, egCtx := errgroup.WithContext(s.ctx)
		queue := make(chan uploadCandidate)
		for i := 0; i < min(concurrency, len(small)); i++ {
			eg.Go(func() error {
				for c := range queue {
					if err := upload(egCtx, c, false); err != nil {
						return err
					}
				}
				return nil
			})
		}
		eg.Go(func() error {
			defer close(queue)
			for _, c := range small {
				select {
				case <-egCtx.Done():
					return egCtx.Err()
				case queue <- c:
				}
			}
			return nil
		})
		if err := eg.Wait(); err != nil {
			return err
		}
	}

	for _, c := range large {
		if err := upload(s.ctx, c, true); err != nil {
			return err
		}
	}
	return nil
}

func (s *batchSyncSession) uploadCandidate(ctx context.Context, c uploadCandidate, multipart bool) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	log := drslog.RepositoryLogger(s.rt.Logger).With("path", c.file.Name, "oid", c.oid, "did", c.obj.Id,
		"bytes", c.size, "multipart", multipart || c.size >= sycommon.FileSizeLimit)
	start := time.Now()
	var mu sync.Mutex
	var nextProgressLog time.Time
	var bytesProcessed int64
	log.InfoContext(ctx, "upload started")
	defer func() {
		if retErr != nil {
			mu.Lock()
			processed := bytesProcessed
			mu.Unlock()
			log.WarnContext(ctx, "upload failed", "bytes_processed", processed, "elapsed", time.Since(start), "error", retErr)
			return
		}
		log.InfoContext(ctx, "upload completed", "elapsed", time.Since(start))
	}()
	if err := markPendingPushUpload(s.rt, c.oid); err != nil {
		return fmt.Errorf("record pending upload for oid %s: %w", c.oid, err)
	}
	s.reportUploadStarted(c)
	uploadCtx := s.progressContextForCandidate(ctx, c, func(ev sycommon.ProgressEvent) {
		mu.Lock()
		defer mu.Unlock()
		bytesProcessed = max(bytesProcessed, ev.BytesSoFar)
		if now := time.Now(); bytesProcessed > 0 && !now.Before(nextProgressLog) {
			log.InfoContext(ctx, "upload progress", "bytes_processed", bytesProcessed, "elapsed", now.Sub(start))
			nextProgressLog = now.Add(30 * time.Second)
		}
	})
	uploadCtx = drslog.WithHTTPLogAttrs(uploadCtx, "path", c.file.Name, "did", c.obj.Id)
	if err := uploadFileForCandidate(s.rt, uploadCtx, c); err != nil {
		return fmt.Errorf("upload %s (oid %s): %w", c.file.Name, c.oid, err)
	}
	if c.receipt != "" {
		if err := writePushMarker(c.receipt); err != nil {
			return fmt.Errorf("record upload receipt for oid %s: %w", c.oid, err)
		}
	}
	if err := clearPendingPushUpload(s.rt, c.oid); err != nil {
		return fmt.Errorf("clear pending upload for oid %s: %w", c.oid, err)
	}
	s.reportUploadCompleted(c)
	return nil
}

func buildUploadPlanSummary(candidates []uploadCandidate) progress.UploadPlanSummary {
	files := make([]progress.UploadPlanFile, 0, len(candidates))
	var totalBytes int64
	for _, c := range candidates {
		files = append(files, progress.UploadPlanFile{
			OID:   c.oid,
			Path:  c.file.Name,
			Bytes: c.size,
		})
		totalBytes += c.size
	}
	return progress.UploadPlanSummary{
		Files:      files,
		TotalFiles: len(files),
		TotalBytes: totalBytes,
	}
}

func (s *batchSyncSession) progressContextForCandidate(ctx context.Context, c uploadCandidate, logProgress func(sycommon.ProgressEvent)) context.Context {
	ctx = sycommon.WithOid(ctx, c.oid)
	return sycommon.WithProgress(ctx, func(ev sycommon.ProgressEvent) error {
		if ev.Event != "progress" {
			return nil
		}
		logProgress(ev)
		if s.reporter != nil {
			s.reporter.OnUploadProgress(progress.UploadProgressEvent{
				OID:            c.oid,
				Path:           c.file.Name,
				BytesSoFar:     ev.BytesSoFar,
				BytesSinceLast: ev.BytesSinceLast,
				TotalBytes:     c.size,
				Phase:          progress.UploadProgressUploading,
			})
		}
		return nil
	})
}

func (s *batchSyncSession) reportUploadStarted(c uploadCandidate) {
	if s.reporter == nil {
		return
	}
	s.reporter.OnUploadProgress(progress.UploadProgressEvent{
		OID:        c.oid,
		Path:       c.file.Name,
		BytesSoFar: 0,
		TotalBytes: c.size,
		Phase:      progress.UploadProgressUploading,
	})
}

func (s *batchSyncSession) reportUploadCompleted(c uploadCandidate) {
	if s.reporter == nil {
		return
	}
	s.reporter.OnUploadProgress(progress.UploadProgressEvent{
		OID:        c.oid,
		Path:       c.file.Name,
		BytesSoFar: c.size,
		TotalBytes: c.size,
		Phase:      progress.UploadProgressCompleted,
	})
}

func splitCandidatesByThreshold(candidates []uploadCandidate, threshold int64) (small, large []uploadCandidate) {
	for _, c := range candidates {
		if threshold > 0 && c.size >= threshold {
			large = append(large, c)
			continue
		}
		small = append(small, c)
	}
	return small, large
}
