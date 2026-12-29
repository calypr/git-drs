package pull

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/calypr/git-drs/internal/lfs"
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
	drs      *remoteruntime.GitContext
	anvil    resolver.Resolver
	progress *transfer.PullProgressRenderer
	results  map[string]pullDownloadResult
}

type pullDownloadResult struct {
	record           *drsapi.DrsObject
	verifyOnCheckout bool
}

func (s *pullDownloadSession) needsCheckoutVerification() bool {
	for _, result := range s.results {
		if result.verifyOnCheckout {
			return true
		}
	}
	return false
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

	requests := make([]transfer.DownloadRequest, len(active))
	for i, download := range active {
		f := download.file
		requests[i] = transfer.DownloadRequest{OID: f.Oid, CachePath: download.cachePath, Placeholder: f.Placeholder}
	}
	results, err := transfer.DownloadBatch(ctx, s.drs, s.anvil, requests, single, s.progress.OnStage, func(i int, external bool) (context.Context, error) {
		download := active[i]
		f := download.file
		if external {
			s.progress.OnExternalTransferStart(toPullFile(f))
			return ctx, nil
		}
		if download.initial.exists && !transfer.IncompleteDownloadCheckpoint(download.cachePath, f.Size) {
			if err := os.Remove(download.cachePath); err != nil && !os.IsNotExist(err) {
				return nil, fmt.Errorf("remove incomplete cached object %s: %w", download.cachePath, err)
			}
		}
		s.progress.OnDownloadStart(toPullFile(f))
		return progressContextForPointer(ctx, s.progress, f), nil
	})
	if err != nil {
		return err
	}
	for i, result := range results {
		download := active[i]
		f := download.file
		if f.Placeholder && result.Object != nil {
			s.results[f.Oid] = pullDownloadResult{record: result.Object}
		}
		if result.Globus {
			continue
		}
		if result.Object != nil && !f.Placeholder && !lfs.IsDRSURI(f.Oid) && expectedPointerSHA256(f) != "" {
			s.results[f.Oid] = pullDownloadResult{verifyOnCheckout: true}
			continue
		}
		if err := verifyPointerAtPathWithProgress(download.cachePath, f, func(n int64) { s.progress.OnVerificationProgress(f.Name, n) }); err != nil {
			_ = os.Remove(download.cachePath)
			return fmt.Errorf("downloaded invalid cached object for oid %s: %w", f.Oid, err)
		}
		rememberVerifiedPath(download.cachePath, f)
	}
	return nil
}
