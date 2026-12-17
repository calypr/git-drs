package lookup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/drs/terra"
	"github.com/calypr/git-drs/pkg/logger"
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
	Local  bool
	Object drsapi.DrsObject
	Terra  *terra.ResolvedObject
}

// ResolveContent is only for content reads. Placeholder, write and delete
// callers must never use an installed table to establish server state.
func ResolveContent(ctx context.Context, g *drs.Connection, resolver terra.Resolver, values []string) (map[string]Content, error) {
	results, itemErrors, err := NewContentResolver(ctx, g, resolver).ResolveEach(ctx, values)
	if err != nil {
		return nil, err
	}
	for _, value := range values {
		if err := itemErrors[value]; err != nil {
			return nil, err
		}
	}
	return results, nil
}

// ContentResolver keeps one discovery result and snapshot for a pull or filter
// invocation. It requests metadata only for the digests in the current batch.
type ContentResolver struct {
	remote  *drs.Connection
	terra   terra.Resolver
	enabled func() bool
	prepare func() (contentSource, error)
}

type contentSource struct {
	protocol string
	scope    Scope
	local    map[string][]string
}

func NewContentResolver(ctx context.Context, remote *drs.Connection, resolver terra.Resolver) *ContentResolver {
	return &ContentResolver{
		remote: remote,
		terra:  resolver,
		enabled: sync.OnceValue(func() bool {
			return resolver != nil || remote != nil && (remote.SHA256Lookup != "" || hasInstalledTable(ctx, remote.RemoteName))
		}),
		prepare: sync.OnceValues(func() (contentSource, error) {
			return prepareContentSource(ctx, remote)
		}),
	}
}

// Enabled reports whether the download should use verified content lookup.
func (r *ContentResolver) Enabled() bool { return r.enabled() }

// ResolveEach reports lookup failures separately for each digest.
func (r *ContentResolver) ResolveEach(ctx context.Context, values []string) (map[string]Content, map[string]error, error) {
	itemErrors := make(map[string]error)
	keys := make(map[string][]string)
	var sums []string
	for _, value := range values {
		d, err := record.NormalizeSHA256(value)
		if err != nil {
			itemErrors[value] = err
			continue
		}
		if len(keys[d]) == 0 {
			sums = append(sums, d)
		}
		keys[d] = append(keys[d], value)
	}
	results := make(map[string]Content)
	if len(sums) == 0 {
		return results, itemErrors, nil
	}
	source, err := r.prepare()
	if err != nil {
		return nil, nil, err
	}
	var server map[string][]drsapi.DrsObject
	if source.protocol == syfonProtocol {
		server, err = objectsByHashes(ctx, r.remote.Client, sums, false)
		if err != nil {
			if notFound(err) {
				return nil, nil, errors.New("SHA-256 lookup returned 404; result indeterminate")
			}
			var api *apierror.APIError
			if errors.As(err, &api) {
				return nil, nil, fmt.Errorf("server SHA-256 lookup returned HTTP %d", api.Status)
			}
			return nil, nil, fmt.Errorf("server SHA-256 lookup: %w", err)
		}
	} else {
		ctx = logger.WithoutHTTPDebug(ctx)
	}
	for _, d := range sums {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		result, err := resolveDigest(ctx, r.remote, r.terra, source, server, d)
		for _, original := range keys[d] {
			if err != nil {
				itemErrors[original] = err
			} else {
				results[original] = result
			}
		}
	}
	return results, itemErrors, nil
}

func prepareContentSource(ctx context.Context, g *drs.Connection) (contentSource, error) {
	if g == nil {
		return contentSource{}, errors.New("DRS remote unavailable")
	}
	client := http.DefaultClient
	if g.Client != nil {
		client = g.Client.HTTPClient()
	}
	raw, err := ServiceInfo(ctx, client, g.Endpoint)
	if err != nil && !errors.Is(err, ErrNoServiceInfo) {
		return contentSource{}, fmt.Errorf("discover SHA-256 lookup: %w", err)
	}
	protocol, err := capability(raw, g.SHA256Lookup)
	if err != nil {
		return contentSource{}, err
	}
	if protocol == syfonProtocol && g.Client == nil {
		protocol = ""
	}
	scope := Scope{Remote: g.RemoteName, Endpoint: g.Endpoint, Hub: g.HubEndpoint, Organization: g.Organization, Project: g.ProjectId, Prefix: g.DRSPrefix}
	source := contentSource{protocol: protocol, scope: scope}
	if protocol != syfonProtocol {
		source.local, err = loadTable(ctx, scope)
		if errors.Is(err, os.ErrNotExist) {
			if protocol == "" {
				return contentSource{}, errors.New("SHA-256 lookup support unknown; configure the remote protocol or run git drs lookup install")
			}
			return contentSource{}, errors.New("server does not support SHA-256 lookup; run git drs lookup install")
		}
		if err != nil {
			return contentSource{}, fmt.Errorf("read local SHA-256 table: %w", err)
		}
	}
	return source, nil
}

func resolveDigest(ctx context.Context, g *drs.Connection, resolver terra.Resolver, source contentSource, server map[string][]drsapi.DrsObject, d string) (Content, error) {
	var uri, id string
	var err error
	if source.local != nil {
		ids := source.local[d]
		if len(ids) == 0 {
			if source.protocol == "" {
				fmt.Fprintln(os.Stderr, "SHA-256 lookup support unknown; using installed local table; missing in local table")
			}
			return Content{}, errors.New("no mapping in local SHA-256 table")
		}
		if source.protocol == "" {
			fmt.Fprintln(os.Stderr, "SHA-256 lookup support unknown; using installed local table; found in local table")
		}
		if len(ids) > 1 {
			return Content{}, errAmbiguous
		}
		uri, id, err = source.scope.identifier(ids[0])
		if err != nil {
			return Content{}, err
		}
	} else {
		for _, obj := range server[d] {
			if !MatchesScope(&obj, g.Organization, g.ProjectId) {
				continue
			}
			if strings.TrimSpace(obj.Id) == "" {
				return Content{}, errors.New("server returned an empty DRS ID")
			}
			if id != "" && id != obj.Id {
				return Content{}, errAmbiguous
			}
			id = obj.Id
		}
		if id == "" {
			return Content{}, errors.New("no matching SHA-256 record visible in server scope")
		}
	}
	result, err := verifiedObject(ctx, g, resolver, uri, id, d)
	if err != nil {
		if source.local != nil && notFound(err) {
			return Content{}, errors.New("mapped DRS object not found; local SHA-256 table may be stale")
		}
		return Content{}, err
	}
	result.Local = source.local != nil
	return result, nil
}

var errAmbiguous = errors.New("ambiguous SHA-256 lookup; use an explicit DRS identifier")

func notFound(err error) bool {
	var api *apierror.APIError
	return errors.Is(err, terra.ErrNotFound) || errors.As(err, &api) && api.Status == 404
}

func verifiedObject(ctx context.Context, g *drs.Connection, resolver terra.Resolver, uri, id, d string) (Content, error) {
	var result Content
	obj := &result.Object
	if resolver != nil {
		resolved, err := resolver.GetObject(ctx, uri)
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
					return result, terra.ErrNotFound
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
	actual, err := record.ContentSHA256(obj.Checksums)
	if err != nil {
		return result, err
	}
	if actual != d {
		return result, errors.New("DRS object SHA-256 mismatch")
	}
	return result, nil
}
