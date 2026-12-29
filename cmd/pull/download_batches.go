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
	"github.com/calypr/git-drs/internal/transfer/download"
	transferprogress "github.com/calypr/git-drs/internal/transfer/progress"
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
	progress *transferprogress.PullProgressRenderer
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
	for _, pending := range lockOrder {
		if pending.cachePath == previousPath {
			continue
		}
		lock, err := lfs.LockDownload(ctx, pending.cachePath)
		if err != nil {
			return fmt.Errorf("lock cached object for %s: %w", pending.file.Oid, err)
		}
		defer lock.Close()
		previousPath = pending.cachePath
	}

	active := make([]pendingPullDownload, 0, len(batch))
	for _, pending := range batch {
		changed, err := cachedObjectChanged(pending.cachePath, pending.initial)
		if err == nil && changed {
			pending.initial, err = inspectCachedPointer(pending.cachePath, pending.file)
		}
		if err != nil {
			return fmt.Errorf("check cached object for %s: %w", pending.file.Oid, err)
		}
		if !pending.initial.complete {
			active = append(active, pending)
		}
	}
	if len(active) == 0 {
		return nil
	}

	requests := make([]download.Request, len(active))
	for i, pending := range active {
		f := pending.file
		requests[i] = download.Request{OID: f.Oid, CachePath: pending.cachePath, Placeholder: f.Placeholder}
	}
	results, err := download.Batch(ctx, s.drs, s.anvil, requests, single, s.progress.OnStage, func(i int, external bool) (context.Context, error) {
		pending := active[i]
		f := pending.file
		if external {
			s.progress.OnExternalTransferStart(toPullFile(f))
			return ctx, nil
		}
		if pending.initial.exists && !download.IncompleteDownloadCheckpoint(pending.cachePath, f.Size) {
			if err := os.Remove(pending.cachePath); err != nil && !os.IsNotExist(err) {
				return nil, fmt.Errorf("remove incomplete cached object %s: %w", pending.cachePath, err)
			}
		}
		s.progress.OnDownloadStart(toPullFile(f))
		return progressContextForPointer(ctx, s.progress, f), nil
	})
	if err != nil {
		return err
	}
	for i, result := range results {
		pending := active[i]
		f := pending.file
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
		if err := verifyPointerAtPathWithProgress(pending.cachePath, f, func(n int64) { s.progress.OnVerificationProgress(f.Name, n) }); err != nil {
			_ = os.Remove(pending.cachePath)
			return fmt.Errorf("downloaded invalid cached object for oid %s: %w", f.Oid, err)
		}
		rememberVerifiedPath(pending.cachePath, f)
	}
	return nil
}
