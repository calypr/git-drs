package lookup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/calypr/git-drs/internal/drslog"
	"github.com/calypr/git-drs/internal/drsobject"
	"github.com/calypr/git-drs/internal/remoteruntime"
	"github.com/calypr/git-drs/internal/resolver"
	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/calypr/syfon/client/apierror"
)

const syfonProtocol = "syfon-bulk-hashes"

// Only the explicitly versioned provider extension has defined semantics here.
func capability(raw, local string) (string, error) {
	var info struct {
		DRS struct {
			Lookup json.RawMessage `json:"sha256Lookup"`
		} `json:"drs"`
	}
	if raw != "" && json.Unmarshal([]byte(raw), &info) != nil {
		return "", errors.New("invalid DRS service-info response")
	}
	if len(info.DRS.Lookup) > 0 {
		var decl struct {
			Version  int
			Protocol string
		}
		if json.Unmarshal(info.DRS.Lookup, &decl) != nil || decl.Version != 1 || local != "" && local != decl.Protocol {
			return "", nil
		}
		local = decl.Protocol
	}
	switch local {
	case syfonProtocol, "unsupported":
		return local, nil
	}
	return "", nil
}

type Content struct {
	Object drsapi.DrsObject
	Terra  *resolver.ResolvedObject
}

// ResolveContent is only for content reads. Placeholder, write and delete
// callers must never use an installed table to establish server state.
func ResolveContent(ctx context.Context, g *remoteruntime.GitContext, terra resolver.Resolver, values []string) (map[string]Content, error) {
	keys := make(map[string][]string)
	var sums []string
	for _, value := range values {
		d, err := drsobject.NormalizeSHA256(value)
		if err != nil {
			return nil, err
		}
		if len(keys[d]) == 0 {
			sums = append(sums, d)
		}
		keys[d] = append(keys[d], value)
	}
	results := make(map[string]Content)
	if len(sums) == 0 {
		return results, nil
	}
	if g == nil {
		return nil, errors.New("DRS remote unavailable")
	}
	client := http.DefaultClient
	if g.Client != nil {
		client = g.Client.HTTPClient()
	}
	raw, err := ServiceInfo(ctx, client, g.Endpoint)
	if err != nil && !errors.Is(err, ErrNoServiceInfo) {
		return nil, fmt.Errorf("discover SHA-256 lookup: %w", err)
	}
	protocol, err := capability(raw, g.SHA256Lookup)
	if err != nil {
		return nil, err
	}
	if protocol == syfonProtocol && g.Client == nil {
		protocol = ""
	}
	scope := Scope{Remote: g.RemoteName, Endpoint: g.Endpoint, Hub: g.HubEndpoint, Organization: g.Organization, Project: g.ProjectId, Prefix: g.DRSPrefix}
	var local map[string][]string
	var server map[string][]drsapi.DrsObject
	if protocol == syfonProtocol {
		server, err = objectsByHashes(ctx, g, sums, false)
		if err != nil {
			if notFound(err) {
				return nil, errors.New("SHA-256 lookup returned 404; result indeterminate")
			}
			var api *apierror.APIError
			if errors.As(err, &api) {
				return nil, fmt.Errorf("server SHA-256 lookup returned HTTP %d", api.Status)
			}
			return nil, fmt.Errorf("server SHA-256 lookup: %w", err)
		}
	} else {
		local, err = loadTable(ctx, scope)
		if errors.Is(err, os.ErrNotExist) {
			if protocol == "" {
				return nil, errors.New("SHA-256 lookup support unknown; configure the remote protocol or run git drs lookup install")
			}
			return nil, errors.New("server does not support SHA-256 lookup; run git drs lookup install")
		}
		if err != nil {
			return nil, fmt.Errorf("read local SHA-256 table: %w", err)
		}
		ctx = drslog.WithoutHTTPDebug(ctx)
	}
	for _, d := range sums {
		var uri, id string
		if local != nil {
			ids := local[d]
			if len(ids) == 0 {
				if protocol == "" {
					fmt.Fprintln(os.Stderr, "SHA-256 lookup support unknown; using installed local table; missing in local table")
				}
				return nil, errors.New("no mapping in local SHA-256 table")
			}
			if protocol == "" {
				fmt.Fprintln(os.Stderr, "SHA-256 lookup support unknown; using installed local table; found in local table")
			}
			if len(ids) > 1 {
				return nil, errAmbiguous
			}
			uri, id, err = scope.identifier(ids[0])
			if err != nil {
				return nil, err
			}
		} else {
			for _, obj := range server[d] {
				if !MatchesScope(&obj, g.Organization, g.ProjectId) {
					continue
				}
				if strings.TrimSpace(obj.Id) == "" {
					return nil, errors.New("server returned an empty DRS ID")
				}
				if id != "" && id != obj.Id {
					return nil, errAmbiguous
				}
				id = obj.Id
			}
			if id == "" {
				return nil, errors.New("no matching SHA-256 record visible in server scope")
			}
		}
		result, err := verifiedObject(ctx, g, terra, uri, id, d)
		if err != nil {
			if local != nil && notFound(err) {
				return nil, errors.New("mapped DRS object not found; local SHA-256 table may be stale")
			}
			return nil, err
		}
		for _, original := range keys[d] {
			results[original] = result
		}
	}
	return results, nil
}

var errAmbiguous = errors.New("ambiguous SHA-256 lookup; use an explicit DRS identifier")

func notFound(err error) bool {
	var api *apierror.APIError
	return errors.Is(err, resolver.ErrNotFound) || errors.As(err, &api) && api.Status == 404
}

func verifiedObject(ctx context.Context, g *remoteruntime.GitContext, terra resolver.Resolver, uri, id, d string) (Content, error) {
	var result Content
	obj := &result.Object
	if terra != nil {
		resolved, err := terra.GetObject(ctx, uri)
		if err != nil {
			return result, err
		}
		if resolved == nil || resolved.Contents != nil || resolved.InferredID {
			return result, errors.New("expected a DRS blob")
		}
		result.Terra = resolved
		obj.Id = resolved.ID
		obj.SelfUri = uri
		obj.Size = resolved.Size
		if resolved.Name != "" {
			obj.Name = &resolved.Name
		}
		obj.Checksums = resolved.Checksums
	} else {
		if g.Client == nil {
			return result, errors.New("DRS client unavailable")
		}
		record, err := GetObject(ctx, g.Client, id)
		if err != nil {
			var api *apierror.APIError
			if errors.As(err, &api) {
				if api.Status == 404 && uri != "" {
					return result, resolver.ErrNotFound
				}
				return result, fmt.Errorf("DRS object lookup returned HTTP %d", api.Status)
			}
			if uri != "" && ctx.Err() == nil {
				return result, errors.New("mapped DRS metadata request failed")
			}
			return result, err
		}
		if !MatchesScope(&record, g.Organization, g.ProjectId) {
			return result, errors.New("DRS record outside configured scope")
		}
		*obj = record
	}
	if obj.Contents != nil || obj.Id != id {
		return result, errors.New("expected matching DRS blob identifier")
	}
	actual, err := drsobject.ContentSHA256(obj.Checksums)
	if err != nil {
		return result, err
	}
	if actual != d {
		return result, errors.New("DRS object SHA-256 mismatch")
	}
	return result, nil
}
