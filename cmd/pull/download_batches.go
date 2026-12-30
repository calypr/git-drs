package pull

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/terra"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
	"github.com/calypr/git-drs/pkg/logger"

	"github.com/calypr/git-drs/pkg/transfer/download"
	transferprogress "github.com/calypr/git-drs/pkg/transfer/progress"
	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/gofrs/flock"
)

type pullFailures struct {
	causes []error
}

func (f *pullFailures) add(err error) {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			f.add(cause)
		}
		return
	}
	f.causes = append(f.causes, err)
	logger.InfoFile("pull download failed", "error", err)
}

func (f *pullFailures) err() error {
	if len(f.causes) == 0 {
		return nil
	}
	return f
}

func (f *pullFailures) Unwrap() []error { return f.causes }

func (f *pullFailures) Error() string {
	const maxExamples = 5
	var message strings.Builder
	message.WriteString("pull finished with download errors")
	for _, cause := range f.causes[:min(len(f.causes), maxExamples)] {
		detail := strings.Join(strings.Fields(logger.RedactText(cause.Error())), " ")
		if runes := []rune(detail); len(runes) > 300 {
			detail = string(runes[:297]) + "..."
		}
		fmt.Fprintf(&message, "\n  - %s", detail)
	}
	if remaining := len(f.causes) - maxExamples; remaining > 0 {
		fmt.Fprintf(&message, "\n  … %d more (see the repository's git-drs log)", remaining)
	}
	return message.String()
}

type pendingPullDownload struct {
	file      pointerFile
	cachePath string
	initial   cachedObjectState
}

type pullDownloadSession struct {
	drs      *drs.Connection
	options  download.Options
	anvil    terra.Resolver
	progress *transferprogress.PullProgressRenderer
	complete func(context.Context, pendingPullDownload, pullDownloadResult) error
}

type pullDownloadResult struct {
	record           *drsapi.DrsObject
	verifyOnCheckout bool
}

func (s *pullDownloadSession) downloadBatch(ctx context.Context, batch []pendingPullDownload, single bool) error {
	// A single object can be supplied by another process while we wait. In
	// that case it needs no metadata lookup or signed URL.
	var singleLock *flock.Flock
	if len(batch) == 1 {
		pending := batch[0]
		lock, err := cache.LockDownload(ctx, pending.cachePath)
		if err != nil {
			return fmt.Errorf("lock cached object for %s: %w", pending.file.Oid, err)
		}
		singleLock = lock
		defer lock.Close()
		state, err := currentPullCacheState(pending)
		if err != nil {
			return err
		}
		if state.complete {
			return s.finishObject(ctx, pending, pullDownloadResult{})
		}
	}

	requests := make([]download.Request, len(batch))
	for i, pending := range batch {
		f := pending.file
		requests[i] = download.Request{OID: f.Oid, CachePath: pending.cachePath, Size: f.Size, Placeholder: f.Placeholder}
	}
	reused := make([]bool, len(batch))
	return download.BatchEach(ctx, s.drs, s.options, s.anvil, requests, single, download.BatchCallbacks{
		Stage: s.progress.OnStage,
		Acquire: func(ctx context.Context, i int, wait bool) (func(), error) {
			pending := batch[i]
			if singleLock != nil {
				return func() { _ = singleLock.Close() }, nil
			}
			var lock *flock.Flock
			var err error
			if wait {
				lock, err = cache.LockDownload(ctx, pending.cachePath)
			} else {
				lock, err = cache.TryLockDownload(ctx, pending.cachePath)
			}
			if err != nil {
				return nil, fmt.Errorf("lock cached object for %s: %w", pending.file.Oid, err)
			}
			if lock == nil {
				return nil, nil
			}
			return func() { _ = lock.Close() }, nil
		},
		Start: func(ctx context.Context, i int, external bool, planErr error) (context.Context, bool, error) {
			pending := batch[i]
			f := pending.file
			state, err := currentPullCacheState(pending)
			if err != nil {
				return nil, false, err
			}
			if state.complete {
				reused[i] = true
				return ctx, false, nil
			}
			if planErr != nil {
				return nil, false, fmt.Errorf("%q: %w", f.Name, planErr)
			}
			if external {
				s.progress.OnExternalTransferStart(toPullFile(f))
				return ctx, true, nil
			}
			if state.exists && !download.IncompleteDownloadCheckpoint(pending.cachePath, f.Size) {
				if err := os.Remove(pending.cachePath); err != nil && !os.IsNotExist(err) {
					return nil, false, fmt.Errorf("remove incomplete cached object %s: %w", pending.cachePath, err)
				}
			}
			return ctx, true, nil
		},
		BeginHTTP: func(ctx context.Context, i int) context.Context {
			f := batch[i].file
			s.progress.OnDownloadStart(toPullFile(f))
			return progressContextForPointer(ctx, s.progress, f)
		},
		Complete: func(ctx context.Context, i int, result download.Result) error {
			pending := batch[i]
			f := pending.file
			var completed pullDownloadResult
			if f.Placeholder {
				completed.record = result.Object
			}
			if !reused[i] && !result.Globus {
				if result.Object != nil && !f.Placeholder && !pointer.IsDRSURI(f.Oid) && expectedPointerSHA256(f) != "" {
					completed.verifyOnCheckout = true
				} else {
					if err := verifyPointerAtPathWithProgress(pending.cachePath, f, func(n int64) { s.progress.OnVerificationProgress(f.Name, n) }); err != nil {
						_ = os.Remove(pending.cachePath)
						return fmt.Errorf("downloaded invalid cached object for oid %s: %w", f.Oid, err)
					}
					rememberVerifiedPath(pending.cachePath, f)
				}
			}
			return s.finishObject(ctx, pending, completed)
		},
	})
}

func currentPullCacheState(pending pendingPullDownload) (cachedObjectState, error) {
	state := pending.initial
	changed, err := cachedObjectChanged(pending.cachePath, state)
	if err == nil && changed {
		state, err = inspectCachedPointer(pending.cachePath, pending.file)
	}
	if err != nil {
		return state, fmt.Errorf("check cached object for %s: %w", pending.file.Oid, err)
	}
	return state, nil
}

func (s *pullDownloadSession) finishObject(ctx context.Context, pending pendingPullDownload, result pullDownloadResult) error {
	if s.complete != nil {
		return s.complete(ctx, pending, result)
	}
	return nil
}
