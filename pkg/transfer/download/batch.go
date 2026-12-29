package download

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/lookup"
	"github.com/calypr/git-drs/pkg/drs/terra"
	"github.com/calypr/git-drs/pkg/lfs/pointer"

	drsapi "github.com/calypr/syfon/apigen/drs"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

const (
	MaxHTTPConcurrency    = 4
	smallHTTPDownloadSize = 32 << 20
)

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
	request Request
	object  *drsapi.DrsObject
	access  ResolvedAccess
}

// Batch resolves access and downloads one bounded batch. Results follow
// request order, regardless of which transport serves an object.
func Batch(ctx context.Context, remote *drs.Connection, options Options, anvil terra.Resolver, requests []Request, preferSingleLookup bool, onStage func(string), onStart func(int, bool) (context.Context, error)) ([]Result, error) {
	plans, err := resolveDownloadBatch(ctx, remote, options, anvil, requests, preferSingleLookup, onStage)
	if err != nil {
		return nil, err
	}
	onStage("Waiting for download")
	results := make([]Result, len(plans))
	var globus []GlobusDownload
	for i, plan := range plans {
		results[i].Object = plan.object
		url := plan.access.AccessURL.Url
		if !isGlobusURL(url) {
			continue
		}
		request := plan.request
		globus = append(globus, GlobusDownload{
			OID: request.OID, CachePath: request.CachePath, Object: plan.object, AccessURL: url, Placeholder: request.Placeholder,
		})
		results[i].Globus = true
		if _, err := onStart(i, true); err != nil {
			return nil, err
		}
	}
	if err := DownloadGlobusBatch(ctx, options, globus); err != nil {
		return nil, fmt.Errorf("Globus batch download failed: %w", err)
	}
	workers := max(1, min(options.HTTPConcurrency, MaxHTTPConcurrency))
	destinations := make(map[string]struct{}, len(plans))
	for _, plan := range plans {
		path := filepath.Clean(plan.request.CachePath)
		if _, duplicate := destinations[path]; duplicate {
			workers = 1
			break
		}
		destinations[path] = struct{}{}
	}
	transferCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	group, groupCtx := errgroup.WithContext(transferCtx)
	slots := semaphore.NewWeighted(int64(workers))
	var startErr error
	for i, plan := range plans {
		if results[i].Globus {
			continue
		}
		request := plan.request
		weight := int64(1)
		if request.Size <= 0 || request.Size > smallHTTPDownloadSize ||
			(plan.object != nil && plan.object.Size > smallHTTPDownloadSize) {
			weight = int64(workers)
		}
		if err := slots.Acquire(groupCtx, weight); err != nil {
			break
		}
		downloadCtx, err := onStart(i, false)
		if err != nil {
			slots.Release(weight)
			startErr = err
			cancel()
			break
		}
		group.Go(func() error {
			defer slots.Release(weight)
			// Preserve the caller's transfer values and cancel sibling
			// requests when any worker fails.
			downloadCtx, cancelDownload := context.WithCancel(downloadCtx)
			defer cancelDownload()
			stop := context.AfterFunc(groupCtx, cancelDownload)
			defer stop()
			if err := groupCtx.Err(); err != nil {
				return err
			}
			if plan.object == nil {
				if err := TerraToCache(downloadCtx, anvil, pointer.NormalizeDRSURI(request.OID), request.CachePath); err != nil {
					return fmt.Errorf("download DRS URI %s to %s: %w", request.OID, request.CachePath, err)
				}
			} else if err := resolvedToCache(downloadCtx, remote, options, request.OID, request.CachePath, plan.object, plan.access); err != nil {
				return fmt.Errorf("download OID %s (DRS record %s) to %s: %w", request.OID, plan.object.Id, request.CachePath, err)
			}
			return nil
		})
	}
	transferErr := group.Wait()
	if startErr != nil {
		return nil, startErr
	}
	if transferErr != nil {
		return nil, transferErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func resolveDownloadBatch(ctx context.Context, remote *drs.Connection, options Options, anvil terra.Resolver, requests []Request, preferSingleLookup bool, onStage func(string)) ([]resolvedDownload, error) {
	if len(requests) == 1 && preferSingleLookup && anvil == nil {
		request := requests[0]
		onStage("Resolving DRS record and download access")
		access, obj, err := resolveObjectAccess(ctx, remote, options, request.OID)
		if err != nil {
			return nil, fmt.Errorf("resolve DRS record and download access for %s: %w", request.OID, err)
		}
		return []resolvedDownload{{request: request, object: obj, access: access}}, nil
	}

	if len(requests) > 0 && anvil == nil && remote == nil {
		return nil, fmt.Errorf("DRS client unavailable")
	}

	plans := make([]resolvedDownload, len(requests))
	checksums := make([]string, 0, len(requests))
	for i, request := range requests {
		plans[i].request = request
		if !pointer.IsDRSURI(request.OID) {
			if anvil != nil {
				return nil, fmt.Errorf("read-only DRS remote can only hydrate DRS URI pointers; %s is a SHA-256 pointer", request.OID)
			}
			checksums = append(checksums, request.OID)
			continue
		}
		if anvil == nil {
			obj, err := getObjectByURI(ctx, remote, pointer.NormalizeDRSURI(request.OID))
			if err != nil {
				return nil, fmt.Errorf("look up DRS record %s: %w", request.OID, err)
			}
			plans[i].object = &obj
		}
	}
	if anvil != nil || len(plans) == 0 {
		return plans, nil
	}
	if len(checksums) > 0 {
		onStage("Looking up DRS records")
		records, err := lookup.ObjectsByHashesForScope(ctx, remote.Client, remote.Organization, remote.ProjectId, checksums)
		if err != nil {
			return nil, fmt.Errorf("look up DRS records by checksum: %w", err)
		}
		for i := range plans {
			if plans[i].object != nil {
				continue
			}
			oid := plans[i].request.OID
			matches := records[oid]
			if len(matches) == 0 {
				return nil, fmt.Errorf("no matching DRS record found for oid %s in the configured scope", oid)
			}
			plans[i].object = &matches[0]
		}
	}

	onStage("Requesting download access")
	objects := make([]drsapi.DrsObject, 0, len(plans))
	for _, plan := range plans {
		objects = append(objects, *plan.object)
	}
	accesses, err := BulkResolvedAccessURLsForObjects(ctx, remote, options, objects)
	if err != nil {
		return nil, fmt.Errorf("resolve download access: %w", err)
	}
	for i := range plans {
		id := plans[i].object.Id
		access, ok := accesses[id]
		if !ok {
			return nil, fmt.Errorf("download access was not resolved for DRS record %s", id)
		}
		plans[i].access = access
	}
	return plans, nil
}
