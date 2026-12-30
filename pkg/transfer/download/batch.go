package download

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/lookup"
	"github.com/calypr/git-drs/pkg/drs/terra"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
	"github.com/calypr/git-drs/pkg/logger"

	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/calypr/syfon/client/apierror"
	"golang.org/x/sync/semaphore"
)

const (
	MaxHTTPConcurrency    = 4
	smallHTTPDownloadSize = 32 << 20
)

// ErrBatchRemoteUnavailable identifies a permanent failure shared by a batch.
var ErrBatchRemoteUnavailable = errors.New("remote unavailable for download batch")

func batchRemoteError(err error) error {
	var response *apierror.APIError
	if errors.As(err, &response) && (response.Status == http.StatusUnauthorized || response.Status == http.StatusForbidden) {
		return fmt.Errorf("%w: %w", ErrBatchRemoteUnavailable, err)
	}
	return err
}

type Request struct {
	OID         string
	CachePath   string
	Size        int64
	Placeholder bool
}

type Result struct {
	Object *drsapi.DrsObject
	Globus bool
}

type resolvedDownload struct {
	request  Request
	object   *drsapi.DrsObject
	verified *terra.ResolvedObject
	local    bool
	access   ResolvedAccess
	err      error
}

// Batch resolves access and downloads one bounded batch. Results follow
// request order, regardless of which transport serves an object.
func Batch(ctx context.Context, remote *drs.Connection, options Options, anvil terra.Resolver, requests []Request, preferSingleLookup bool, onStage func(string), onStart func(int, bool) (context.Context, error)) ([]Result, error) {
	results := make([]Result, len(requests))
	var startMu sync.Mutex
	err := BatchEach(ctx, remote, options, anvil, requests, preferSingleLookup, BatchCallbacks{
		Stage: func(stage string) {
			if stage == "" {
				stage = "Waiting for download"
			}
			onStage(stage)
		},
		Start: func(_ context.Context, i int, external bool, planErr error) (context.Context, bool, error) {
			if planErr != nil {
				return nil, false, planErr
			}
			startMu.Lock()
			defer startMu.Unlock()
			ctx, err := onStart(i, external)
			return ctx, true, err
		},
		Complete: func(_ context.Context, i int, result Result) error {
			results[i] = result
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// BatchCallbacks owns the lifetime of an individual destination. Acquire can
// return a nil release without error when wait is false and a lock is busy.
// Start can reuse a completed cache object even when planning failed.
// A blank Stage clears planning status. BeginHTTP runs once the transfer has a slot.
// Complete runs while the destination is still owned. Callbacks can run concurrently.
type BatchCallbacks struct {
	Stage     func(string)
	Acquire   func(ctx context.Context, index int, wait bool) (release func(), err error)
	Start     func(ctx context.Context, index int, globus bool, planErr error) (transferCtx context.Context, transfer bool, err error)
	BeginHTTP func(ctx context.Context, index int) context.Context
	Complete  func(ctx context.Context, index int, result Result) error
}

// BatchEach resolves access in bulk, then completes each successful object
// independently. An object failure leaves the other objects eligible to finish.
func BatchEach(ctx context.Context, remote *drs.Connection, options Options, anvil terra.Resolver, requests []Request, preferSingleLookup bool, callbacks BatchCallbacks) error {
	plans, planErr := resolveDownloadBatch(ctx, remote, options, anvil, requests, preferSingleLookup, callbacks.Stage)
	if planErr != nil {
		// A failed request for metadata may coincide with another process
		// finishing the local download. Give the cache a chance to satisfy it.
		plans = make([]resolvedDownload, len(requests))
		for i, request := range requests {
			plans[i] = resolvedDownload{request: request, err: planErr}
		}
	}
	callbacks.Stage("")

	workers := max(1, min(options.HTTPConcurrency, MaxHTTPConcurrency))
	destinations := make(map[string]struct{}, len(plans))
	for _, plan := range plans {
		path := filepath.Clean(plan.request.CachePath)
		if _, duplicate := destinations[path]; duplicate {
			// Legacy callers can pass multiple requests for the same path.
			// Keep them on the serial path, including across transports.
			return downloadSerialBatch(ctx, remote, options, anvil, plans, callbacks)
		}
		destinations[path] = struct{}{}
	}

	slots := semaphore.NewWeighted(int64(workers))
	globusSlots := semaphore.NewWeighted(1)
	itemErrors := make([]error, len(plans))
	var globusIndices []int
	var group sync.WaitGroup
	for i, plan := range plans {
		if isGlobusURL(plan.access.AccessURL.Url) {
			globusIndices = append(globusIndices, i)
			continue
		}
		group.Go(func() {
			weight := int64(1)
			if plan.request.Size <= 0 || plan.request.Size > smallHTTPDownloadSize ||
				(plan.object != nil && plan.object.Size > smallHTTPDownloadSize) {
				weight = int64(workers)
			}
			itemErrors[i] = downloadBatchItem(ctx, remote, options, anvil, plan, callbacks, i, slots, weight)
		})
	}
	var globusErr error
	if len(globusIndices) > 0 {
		group.Go(func() {
			globusErr = runGlobusItems(ctx, options, plans, globusIndices, callbacks, globusSlots)
		})
	}
	group.Wait()
	return errors.Join(append(itemErrors, globusErr, ctx.Err())...)
}

func (c BatchCallbacks) acquire(ctx context.Context, i int, wait bool) (func(), error) {
	if c.Acquire == nil {
		return func() {}, nil
	}
	return c.Acquire(ctx, i, wait)
}

func downloadBatchItem(ctx context.Context, remote *drs.Connection, options Options, anvil terra.Resolver, plan resolvedDownload, callbacks BatchCallbacks, i int, slots *semaphore.Weighted, weight int64) error {
	release, err := callbacks.acquire(ctx, i, true)
	if err != nil {
		return err
	}
	defer release()

	external := isGlobusURL(plan.access.AccessURL.Url)
	transferCtx, transfer, err := callbacks.Start(ctx, i, external, plan.err)
	if err != nil {
		return err
	}
	if transfer {
		if plan.err != nil {
			return plan.err
		}
		if err := slots.Acquire(ctx, weight); err != nil {
			return err
		}
		if !external && callbacks.BeginHTTP != nil {
			transferCtx = callbacks.BeginHTTP(transferCtx, i)
		}
		transferCtx, cancel := context.WithCancel(transferCtx)
		stop := context.AfterFunc(ctx, cancel)
		err = transferBatchItem(transferCtx, remote, options, anvil, plan, external)
		stop()
		cancel()
		slots.Release(weight)
		if err != nil {
			return err
		}
	}
	return callbacks.Complete(ctx, i, Result{Object: plan.object, Globus: external && transfer})
}

func transferBatchItem(ctx context.Context, remote *drs.Connection, options Options, anvil terra.Resolver, plan resolvedDownload, external bool) error {
	request := plan.request
	if external {
		return DownloadGlobusBatch(ctx, options, []GlobusDownload{plan.globusDownload()})
	}
	if plan.local {
		ctx = logger.WithoutHTTPDebug(ctx)
	}
	if plan.verified != nil {
		return terraToCache(ctx, anvil, plan.verified.DRSURI, request.CachePath, plan.verified)
	}
	if plan.object == nil {
		if err := TerraToCache(ctx, anvil, pointer.NormalizeDRSURI(request.OID), request.CachePath); err != nil {
			return fmt.Errorf("download DRS URI %s: %w", request.OID, err)
		}
	} else if err := resolvedToCache(ctx, remote, options, request.OID, request.CachePath, plan.object, plan.access); err != nil {
		return fmt.Errorf("download OID %s (DRS record %s): %w", request.OID, plan.object.Id, err)
	}
	return nil
}

func downloadSerialBatch(ctx context.Context, remote *drs.Connection, options Options, anvil terra.Resolver, plans []resolvedDownload, callbacks BatchCallbacks) error {
	slots := semaphore.NewWeighted(1)
	var errs []error
	for i, plan := range plans {
		if err := downloadBatchItem(ctx, remote, options, anvil, plan, callbacks, i, slots, 1); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p resolvedDownload) globusDownload() GlobusDownload {
	return GlobusDownload{OID: p.request.OID, CachePath: p.request.CachePath, Object: p.object,
		AccessURL: p.access.AccessURL.Url, Placeholder: p.request.Placeholder}
}

func runGlobusItems(ctx context.Context, options Options, plans []resolvedDownload, indices []int, callbacks BatchCallbacks, slots *semaphore.Weighted) error {
	var downloads []GlobusDownload
	var ready []int
	var releases []func()
	var deferred []int
	var errs []error
	for _, i := range indices {
		release, err := callbacks.acquire(ctx, i, false)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if release == nil {
			deferred = append(deferred, i)
			continue
		}
		_, transfer, err := callbacks.Start(ctx, i, true, nil)
		if err != nil || !transfer {
			if err == nil {
				err = callbacks.Complete(ctx, i, Result{Object: plans[i].object})
			}
			release()
			errs = append(errs, err)
			continue
		}
		ready = append(ready, i)
		releases = append(releases, release)
		downloads = append(downloads, plans[i].globusDownload())
	}
	var waiting sync.WaitGroup
	deferredErrors := make([]error, len(deferred))
	// Enqueue the grouped task before starting any individual deferred task.
	if len(downloads) > 0 {
		if err := slots.Acquire(ctx, 1); err != nil {
			for _, release := range releases {
				release()
			}
			return errors.Join(append(errs, err)...)
		}
	}
	for n, i := range deferred {
		waiting.Go(func() {
			deferredErrors[n] = downloadBatchItem(ctx, nil, options, nil, plans[i], callbacks, i, slots, 1)
		})
	}
	if len(downloads) > 0 {
		err := DownloadGlobusBatch(ctx, options, downloads)
		slots.Release(1)
		if err != nil {
			errs = append(errs, fmt.Errorf("Globus batch download failed: %w", err))
		}
		for n, i := range ready {
			d := plans[i].globusDownload()
			// Globus can recover verified peers even when its task fails.
			if err == nil || (globusHasUsableSHA256(d.OID, d.Object, d.Placeholder) &&
				verifyGlobusDownload(ctx, d.CachePath, d.OID, d.Object, d.Placeholder) == nil) {
				errs = append(errs, callbacks.Complete(ctx, i, Result{Object: d.Object, Globus: true}))
			}
			releases[n]()
		}
	}
	waiting.Wait()
	return errors.Join(append(errs, deferredErrors...)...)
}

func resolveDownloadBatch(ctx context.Context, remote *drs.Connection, options Options, anvil terra.Resolver, requests []Request, preferSingleLookup bool, onStage func(string)) ([]resolvedDownload, error) {
	if len(requests) > 0 && anvil == nil && (remote == nil || remote.Client == nil) {
		return nil, fmt.Errorf("%w: DRS client unavailable", ErrBatchRemoteUnavailable)
	}

	contentResolver := options.lookupContent(ctx, remote, anvil)
	if len(requests) == 1 && preferSingleLookup && anvil == nil &&
		(requests[0].Placeholder || pointer.IsDRSURI(requests[0].OID) || !contentResolver.Enabled()) {
		request := requests[0]
		onStage("Resolving DRS record and download access")
		access, obj, err := resolveObjectAccess(ctx, remote, options, request.OID)
		if err != nil {
			return nil, fmt.Errorf("resolve DRS record and download access for %s: %w", request.OID, err)
		}
		return []resolvedDownload{{request: request, object: obj, access: access}}, nil
	}

	plans := make([]resolvedDownload, len(requests))
	checksums := make([]string, 0, len(requests))
	var contentDigests []string
	for i, request := range requests {
		plans[i].request = request
		if !pointer.IsDRSURI(request.OID) {
			switch {
			case anvil != nil && request.Placeholder:
				plans[i].err = fmt.Errorf("Terra cannot resolve placeholder pointer %s", request.OID)
			case !request.Placeholder && contentResolver.Enabled():
				contentDigests = append(contentDigests, request.OID)
			default:
				checksums = append(checksums, request.OID)
			}
			continue
		}
		if anvil == nil {
			obj, err := getObjectByURI(ctx, remote, pointer.NormalizeDRSURI(request.OID))
			if err != nil {
				plans[i].err = fmt.Errorf("look up DRS record %s: %w", request.OID, err)
				continue
			}
			plans[i].object = &obj
		}
	}
	if len(contentDigests) > 0 {
		onStage("Looking up DRS records")
		matches, itemErrors, err := contentResolver.ResolveEach(ctx, contentDigests)
		for i := range plans {
			plan := &plans[i]
			oid := plan.request.OID
			if plan.err != nil || plan.request.Placeholder || pointer.IsDRSURI(oid) {
				continue
			}
			if err != nil {
				plan.err = err
			} else if itemErr := itemErrors[oid]; itemErr != nil {
				plan.err = itemErr
			} else {
				match := matches[oid]
				plan.local = match.Local
				plan.verified = match.Terra
				if match.Terra == nil {
					plan.object = &match.Object
				}
			}
		}
	}
	if anvil != nil || len(plans) == 0 {
		return plans, nil
	}
	if len(checksums) > 0 {
		onStage("Looking up DRS records")
		records, err := lookup.ObjectsByHashesForScope(ctx, remote.Client, remote.Organization, remote.ProjectId, checksums)
		for i := range plans {
			if plans[i].object != nil || plans[i].err != nil {
				continue
			}
			oid := plans[i].request.OID
			if err != nil {
				plans[i].err = fmt.Errorf("look up DRS record by checksum for oid %s: %w", oid, batchRemoteError(err))
				continue
			}
			matches := records[oid]
			if len(matches) == 0 {
				plans[i].err = fmt.Errorf("no matching DRS record found for oid %s in the configured scope", oid)
				continue
			}
			plans[i].object = &matches[0]
		}
	}

	objects := make([]drsapi.DrsObject, 0, len(plans))
	for _, plan := range plans {
		if plan.err == nil && !plan.local {
			objects = append(objects, *plan.object)
		}
	}
	var accesses map[string]ResolvedAccess
	var err error
	if len(objects) > 0 {
		onStage("Requesting download access")
		accesses, err = BulkResolvedAccessURLsForObjects(ctx, remote, options, objects)
	}
	for i := range plans {
		if plans[i].err != nil {
			continue
		}
		if plans[i].local {
			plans[i].access, plans[i].err = planResolvedAccess(logger.WithoutHTTPDebug(ctx), remote, options, *plans[i].object)
			continue
		}
		id := plans[i].object.Id
		access, ok := accesses[id]
		if !ok {
			if err != nil {
				plans[i].err = fmt.Errorf("resolve download access for DRS record %s: %w", id, err)
			} else {
				plans[i].err = fmt.Errorf("download access was not resolved for DRS record %s", id)
			}
			continue
		}
		plans[i].access = access
	}
	return plans, nil
}
