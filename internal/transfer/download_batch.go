package transfer

import (
	"context"
	"fmt"

	"github.com/calypr/git-drs/internal/lfs"
	"github.com/calypr/git-drs/internal/lookup"
	"github.com/calypr/git-drs/internal/remoteruntime"
	"github.com/calypr/git-drs/internal/resolver"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

type DownloadRequest struct {
	OID         string
	CachePath   string
	Placeholder bool
}

type DownloadResult struct {
	Object *drsapi.DrsObject
	Globus bool
}

type resolvedDownload struct {
	request DownloadRequest
	object  *drsapi.DrsObject
	access  ResolvedAccess
}

// DownloadBatch resolves access and downloads one bounded batch. Results follow
// request order, regardless of which transport serves an object.
func DownloadBatch(ctx context.Context, remote *remoteruntime.GitContext, anvil resolver.Resolver, requests []DownloadRequest, preferSingleLookup bool, onStage func(string), onStart func(int, bool) (context.Context, error)) ([]DownloadResult, error) {
	plans, err := resolveDownloadBatch(ctx, remote, anvil, requests, preferSingleLookup, onStage)
	if err != nil {
		return nil, err
	}
	onStage("Waiting for download")
	results := make([]DownloadResult, len(plans))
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
			ObjectsRoot: remote.LFSObjectsRoot, RepositoryRoot: remote.RepositoryRoot,
		})
		results[i].Globus = true
		if _, err := onStart(i, true); err != nil {
			return nil, err
		}
	}
	if err := DownloadGlobusBatch(ctx, remote, globus); err != nil {
		return nil, fmt.Errorf("Globus batch download failed: %w", err)
	}
	for i, plan := range plans {
		if results[i].Globus {
			continue
		}
		request := plan.request
		downloadCtx, err := onStart(i, false)
		if err != nil {
			return nil, err
		}
		if plan.object == nil {
			if err := resolver.DownloadToCache(downloadCtx, anvil, lfs.NormalizeDRSURI(request.OID), request.CachePath); err != nil {
				return nil, fmt.Errorf("download DRS URI %s to %s: %w", request.OID, request.CachePath, err)
			}
		} else if err := DownloadResolvedToCachePath(downloadCtx, remote, request.OID, request.CachePath, plan.object, plan.access); err != nil {
			return nil, fmt.Errorf("download OID %s (DRS record %s) to %s: %w", request.OID, plan.object.Id, request.CachePath, err)
		}
	}
	return results, nil
}

func resolveDownloadBatch(ctx context.Context, remote *remoteruntime.GitContext, anvil resolver.Resolver, requests []DownloadRequest, preferSingleLookup bool, onStage func(string)) ([]resolvedDownload, error) {
	if len(requests) == 1 && preferSingleLookup && anvil == nil {
		request := requests[0]
		onStage("Resolving DRS record and download access")
		var access ResolvedAccess
		var obj *drsapi.DrsObject
		var err error
		if lfs.IsDRSURI(request.OID) {
			access, obj, err = ResolvedAccessURLForDRSURI(ctx, remote, request.OID)
		} else {
			access, obj, err = ResolvedAccessURLForHashScope(ctx, remote, request.OID)
		}
		if err != nil {
			return nil, fmt.Errorf("resolve DRS record and download access for %s: %w", request.OID, err)
		}
		return []resolvedDownload{{request: request, object: obj, access: access}}, nil
	}

	plans := make([]resolvedDownload, len(requests))
	checksums := make([]string, 0, len(requests))
	for i, request := range requests {
		plans[i].request = request
		if !lfs.IsDRSURI(request.OID) {
			if anvil != nil {
				return nil, fmt.Errorf("read-only DRS remote can only hydrate DRS URI pointers; %s is a SHA-256 pointer", request.OID)
			}
			checksums = append(checksums, request.OID)
			continue
		}
		if anvil == nil {
			obj, err := GetObjectForDRSURI(ctx, remote, lfs.NormalizeDRSURI(request.OID))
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
		records, err := lookup.ObjectsByHashesForScope(ctx, remote, checksums)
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
	accesses, err := BulkResolvedAccessURLsForObjects(ctx, remote, objects)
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
