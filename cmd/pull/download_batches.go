package pull

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/calypr/git-drs/internal/config"
	"github.com/calypr/git-drs/internal/lfs"
	"github.com/calypr/git-drs/internal/lookup"
	"github.com/calypr/git-drs/internal/remoteruntime"
	"github.com/calypr/git-drs/internal/resolver"
	"github.com/calypr/git-drs/internal/transfer"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

type pendingPullDownload struct {
	file      pointerFile
	cachePath string
	initial   cachedObjectState
}

type pullDownloadSession struct {
	remote              config.Remote
	drs                 *remoteruntime.GitContext
	anvil               resolver.Resolver
	progress            *transfer.PullProgressRenderer
	placeholderRecords  map[string]drsapi.DrsObject
	unverifiedDownloads map[string]bool
}

func (s *pullDownloadSession) downloadBatch(ctx context.Context, batch []pendingPullDownload, single bool) error {
	// Use the same order across checkouts even when their pointer paths differ.
	lockOrder := slices.Clone(batch)
	slices.SortFunc(lockOrder, func(a, b pendingPullDownload) int { return strings.Compare(a.cachePath, b.cachePath) })
	var previousPath string
	for _, download := range lockOrder {
		if download.cachePath == previousPath {
			continue
		}
		lock, err := lfs.LockDownload(ctx, download.cachePath)
		if err != nil {
			return fmt.Errorf("lock cached object for %s: %w", download.file.Oid, err)
		}
		defer lock.Close()
		previousPath = download.cachePath
	}

	active := make([]pendingPullDownload, 0, len(batch))
	for _, download := range batch {
		changed, err := cachedObjectChanged(download.cachePath, download.initial)
		if err == nil && changed {
			download.initial, err = inspectCachedPointer(download.cachePath, download.file)
		}
		if err != nil {
			return fmt.Errorf("check cached object for %s: %w", download.file.Oid, err)
		}
		if !download.initial.complete {
			active = append(active, download)
		}
	}
	if len(active) == 0 {
		return nil
	}

	objects, access, err := s.resolveBatch(ctx, active, single)
	if err != nil {
		return err
	}
	s.progress.OnStage("Waiting for download")
	var globusDownloads []transfer.GlobusDownload
	globusOIDs := make(map[string]bool)
	for _, download := range active {
		f := download.file
		obj := objects[f.Oid]
		url := access[obj.Id].AccessURL.Url
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(url)), "globus://") {
			continue
		}
		globusDownloads = append(globusDownloads, transfer.GlobusDownload{
			OID: f.Oid, CachePath: download.cachePath, Object: &obj, AccessURL: url, Placeholder: f.Placeholder,
			ObjectsRoot: s.drs.LFSObjectsRoot, RepositoryRoot: s.drs.RepositoryRoot,
		})
		globusOIDs[f.Oid] = true
		s.progress.OnExternalTransferStart(toPullFile(f))
	}
	if err := transfer.DownloadGlobusBatch(ctx, s.drs, globusDownloads); err != nil {
		return fmt.Errorf("Globus batch download failed: %w", err)
	}
	for _, download := range active {
		f := download.file
		obj, found := objects[f.Oid]
		if f.Placeholder && found {
			s.placeholderRecords[f.Oid] = obj
		}
		if !globusOIDs[f.Oid] {
			if err := s.downloadObject(ctx, download, objects, access); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *pullDownloadSession) resolveBatch(ctx context.Context, batch []pendingPullDownload, single bool) (map[string]drsapi.DrsObject, map[string]transfer.ResolvedAccess, error) {
	objects := make(map[string]drsapi.DrsObject, len(batch))
	if single && s.anvil == nil {
		oid := batch[0].file.Oid
		s.progress.OnStage("Resolving DRS record and download access")
		var access transfer.ResolvedAccess
		var obj *drsapi.DrsObject
		var err error
		if lfs.IsDRSURI(oid) {
			access, obj, err = transfer.ResolvedAccessURLForDRSURI(ctx, s.drs, normalizeDRSPointerOID(oid))
		} else {
			access, obj, err = transfer.ResolvedAccessURLForHashScope(ctx, s.drs, oid)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("resolve DRS record and download access for %s: %w", oid, err)
		}
		objects[oid] = *obj
		return objects, map[string]transfer.ResolvedAccess{obj.Id: access}, nil
	}

	checksums := make([]string, 0, len(batch))
	for _, download := range batch {
		oid := download.file.Oid
		if !lfs.IsDRSURI(oid) {
			checksums = append(checksums, oid)
			continue
		}
		if s.anvil == nil {
			obj, err := transfer.GetObjectForDRSURI(ctx, s.drs, normalizeDRSPointerOID(oid))
			if err != nil {
				return nil, nil, fmt.Errorf("look up DRS record %s: %w", oid, err)
			}
			objects[oid] = obj
		}
	}
	if len(checksums) > 0 {
		if s.anvil != nil {
			return nil, nil, fmt.Errorf("remote %q can only hydrate DRS URI pointers; selected file has a SHA-256 pointer", s.remote)
		}
		s.progress.OnStage("Looking up DRS records")
		records, err := lookup.ObjectsByHashesForScope(ctx, s.drs, checksums)
		if err != nil {
			return nil, nil, fmt.Errorf("look up DRS records by checksum: %w", err)
		}
		for _, oid := range checksums {
			if len(records[oid]) == 0 {
				return nil, nil, fmt.Errorf("no matching DRS record found for oid %s in the configured scope", oid)
			}
			objects[oid] = records[oid][0]
		}
	}
	if len(objects) == 0 {
		return objects, nil, nil
	}
	s.progress.OnStage("Requesting download access")
	toSign := make([]drsapi.DrsObject, 0, len(objects))
	for _, download := range batch {
		if obj, found := objects[download.file.Oid]; found {
			toSign = append(toSign, obj)
		}
	}
	access, err := transfer.BulkResolvedAccessURLsForObjects(ctx, s.drs, toSign)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve download access: %w", err)
	}
	return objects, access, nil
}

func (s *pullDownloadSession) downloadObject(ctx context.Context, download pendingPullDownload, objects map[string]drsapi.DrsObject, accesses map[string]transfer.ResolvedAccess) error {
	f, dstPath := download.file, download.cachePath
	if download.initial.exists && !transfer.IncompleteDownloadCheckpoint(dstPath, f.Size) {
		if err := os.Remove(dstPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to remove incomplete cached object %s: %w", dstPath, err)
		}
	}
	s.progress.OnDownloadStart(toPullFile(f))
	downloadCtx := progressContextForPointer(ctx, s.progress, f)
	if obj, ok := objects[f.Oid]; ok {
		access, ok := accesses[obj.Id]
		if !ok {
			return fmt.Errorf("download access was not resolved for DRS record %s", obj.Id)
		}
		if err := transfer.DownloadResolvedToCachePathWithAccess(downloadCtx, s.drs, f.Oid, dstPath, &obj, access); err != nil {
			debugCtx := buildPullDownloadDebugContext(ctx, s.drs, f.Oid)
			return fmt.Errorf("failed to download oid %s to %s: %w\npull-debug: %s", f.Oid, dstPath, err, debugCtx)
		}
		if !f.Placeholder && !lfs.IsDRSURI(f.Oid) && expectedPointerSHA256(f) != "" {
			s.unverifiedDownloads[f.Oid] = true
			return nil
		}
	} else {
		if s.anvil == nil || !lfs.IsDRSURI(f.Oid) {
			return fmt.Errorf("DRS record was not resolved for oid %s", f.Oid)
		}
		if err := resolver.DownloadToCache(downloadCtx, s.anvil, normalizeDRSPointerOID(f.Oid), dstPath); err != nil {
			debugCtx := buildPullDownloadDebugContext(ctx, s.drs, f.Oid)
			return fmt.Errorf("failed to download DRS URI %s to %s: %w\npull-debug: %s", f.Oid, dstPath, err, debugCtx)
		}
	}
	if err := verifyPointerAtPathWithProgress(dstPath, f, func(n int64) { s.progress.OnVerificationProgress(f.Name, n) }); err != nil {
		_ = os.Remove(dstPath)
		return fmt.Errorf("downloaded invalid cached object for oid %s: %w", f.Oid, err)
	}
	rememberVerifiedPath(dstPath, f)
	return nil
}
