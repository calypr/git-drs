package lookup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/calypr/git-drs/internal/drsobject"
	"github.com/calypr/git-drs/internal/remoteruntime"
	"github.com/calypr/git-drs/internal/retry"
	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/calypr/syfon/apigen/errorapi"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	syclient "github.com/calypr/syfon/client"
	syaccess "github.com/calypr/syfon/client/access"
	"github.com/calypr/syfon/client/apierror"
	"github.com/calypr/syfon/client/hash"
)

// ErrBulkMissingSHA256Unsupported indicates that the connected Syfon server
// predates the project-scoped missing-SHA256 endpoint.
var ErrBulkMissingSHA256Unsupported = errors.New("bulk missing sha256 endpoint is not supported")

// GetObject retrieves DRS metadata with the requester's billing project.
func GetObject(ctx context.Context, client *syclient.Client, objectID string) (drsapi.DrsObject, error) {
	resp, err := client.DRSAPI().GetObjectWithResponse(ctx, drsapi.ObjectId(objectID), nil, func(_ context.Context, req *http.Request) error {
		if project := strings.TrimSpace(os.Getenv("GOOGLE_PROJECT")); project != "" {
			req.Header.Set("x-user-project", project)
		}
		return nil
	})
	if err != nil {
		return drsapi.DrsObject{}, err
	}
	if resp.JSON200 == nil {
		return drsapi.DrsObject{}, apierror.FromResponse(resp.HTTPResponse, resp.Body)
	}
	return *resp.JSON200, nil
}

// MissingSHA256ForScope asks Syfon which checksums are not registered in the
// requested project. It returns only missing values and does not hydrate DRS
// records. Older servers return 404; callers can fall back to the legacy
// record lookup in that case.
func MissingSHA256ForScope(ctx context.Context, drsCtx *remoteruntime.GitContext, checksums []string) ([]string, error) {
	if drsCtx == nil || drsCtx.Client == nil {
		return nil, fmt.Errorf("DRS client unavailable")
	}
	if len(checksums) == 0 {
		return []string{}, nil
	}

	return retry.Read(ctx, func() ([]string, error) {
		resp, err := drsCtx.Client.InternalAPI().InternalBulkMissingSHA256WithResponse(ctx, internalapi.BulkMissingSHA256Request{
			Organization: drsCtx.Organization,
			Project:      drsCtx.ProjectId,
			Sha256:       checksums,
		})
		if err != nil {
			return nil, err
		}
		if resp.JSON200 == nil {
			apiErr := apierror.FromResponse(resp.HTTPResponse, resp.Body)
			if errors.Is(apiErr, errorapi.ErrNotFound) {
				return nil, ErrBulkMissingSHA256Unsupported
			}
			return nil, apiErr
		}
		return validateMissingSHA256Response(checksums, resp.JSON200)
	})
}

func validateMissingSHA256Response(requested []string, response *internalapi.BulkMissingSHA256Response) ([]string, error) {
	if response == nil {
		return nil, fmt.Errorf("bulk missing sha256 response is empty")
	}
	if response.MissingSha256 == nil {
		return nil, fmt.Errorf("bulk missing sha256 response omitted missing_sha256")
	}
	requestedSet := make(map[string]struct{}, len(requested))
	for _, checksum := range requested {
		normalized := normalizePresenceChecksum(checksum)
		if normalized == "" {
			return nil, fmt.Errorf("bulk missing sha256 request contains an invalid checksum")
		}
		requestedSet[normalized] = struct{}{}
	}
	if response.Checked != int32(len(requestedSet)) {
		return nil, fmt.Errorf("bulk missing sha256 response checked %d checksum(s), requested %d distinct checksum(s)", response.Checked, len(requestedSet))
	}

	missingSet := make(map[string]struct{}, len(response.MissingSha256))
	missing := make([]string, 0, len(response.MissingSha256))
	for _, checksum := range response.MissingSha256 {
		normalized := normalizePresenceChecksum(checksum)
		if _, requested := requestedSet[normalized]; normalized == "" || !requested {
			return nil, fmt.Errorf("bulk missing sha256 response included unrequested checksum %q", checksum)
		}
		if _, duplicate := missingSet[normalized]; duplicate {
			return nil, fmt.Errorf("bulk missing sha256 response repeated checksum %q", checksum)
		}
		missingSet[normalized] = struct{}{}
		missing = append(missing, normalized)
	}
	return missing, nil
}

func normalizePresenceChecksum(checksum string) string {
	checksum = strings.ToLower(strings.TrimSpace(checksum))
	checksum = strings.TrimPrefix(checksum, "sha256:")
	return strings.TrimSpace(checksum)
}

func ObjectsByHash(ctx context.Context, drsCtx *remoteruntime.GitContext, checksum string) ([]drsapi.DrsObject, error) {
	if drsCtx == nil || drsCtx.Client == nil {
		return nil, fmt.Errorf("DRS client unavailable")
	}
	checksum = hash.NormalizeChecksum(checksum)
	if checksum == "" {
		return nil, nil
	}
	objects, err := ObjectsByHashes(ctx, drsCtx, []string{checksum})
	if err != nil {
		return nil, err
	}
	return objects[checksum], nil
}

func ObjectsByHashes(ctx context.Context, drsCtx *remoteruntime.GitContext, checksums []string) (map[string][]drsapi.DrsObject, error) {
	if drsCtx == nil || drsCtx.Client == nil {
		return nil, fmt.Errorf("DRS client unavailable")
	}
	normalizedToOriginal := make(map[string]string, len(checksums))
	queryChecksums := make([]string, 0, len(checksums))
	for _, checksum := range checksums {
		normalized := hash.NormalizeChecksum(checksum)
		if normalized == "" {
			continue
		}
		if _, exists := normalizedToOriginal[normalized]; exists {
			continue
		}
		normalizedToOriginal[normalized] = checksum
		queryChecksums = append(queryChecksums, normalized)
	}
	if len(queryChecksums) == 0 {
		return map[string][]drsapi.DrsObject{}, nil
	}

	resp, err := bulkHashLookup(ctx, drsCtx, queryChecksums)
	if err != nil {
		return nil, fmt.Errorf("batch objects by checksum: %w", err)
	}

	// A synthetic placeholder OID looks like SHA-256 to Syfon, so retry missing
	// values under the non-SHA-shaped placeholder checksum key.
	placeholderQueries := make(map[string]string)
	for _, normalized := range queryChecksums {
		if len(resp.JSON200.Results[normalized]) != 0 {
			continue
		}
		if query := drsobject.PlaceholderChecksumValue(normalized); query != "" {
			placeholderQueries[query] = normalized
		}
	}
	if len(placeholderQueries) > 0 {
		queries := make([]string, 0, len(placeholderQueries))
		for _, normalized := range queryChecksums {
			if query := drsobject.PlaceholderChecksumValue(normalized); query != "" && placeholderQueries[query] != "" {
				queries = append(queries, query)
			}
		}
		fallback, err := bulkHashLookup(ctx, drsCtx, queries)
		if err != nil {
			return nil, fmt.Errorf("batch placeholder objects by checksum: %w", err)
		}
		if resp.JSON200.Results == nil {
			resp.JSON200.Results = make(map[string][]internalapi.InternalRecord)
		}
		for query, normalized := range placeholderQueries {
			resp.JSON200.Results[normalized] = append(resp.JSON200.Results[normalized], fallback.JSON200.Results[query]...)
		}
	}

	results := make(map[string][]drsapi.DrsObject, len(normalizedToOriginal))
	for normalized, original := range normalizedToOriginal {
		objects := make([]drsapi.DrsObject, 0, len(resp.JSON200.Results[normalized]))
		for _, record := range resp.JSON200.Results[normalized] {
			objects = append(objects, internalRecordToDRSObject(record))
		}
		results[original] = objects
		if original != normalized {
			results[normalized] = objects
		}
	}

	return results, nil
}

func bulkHashLookup(ctx context.Context, drsCtx *remoteruntime.GitContext, hashes []string) (*internalapi.InternalBulkHashesResp, error) {
	return retry.Read(ctx, func() (*internalapi.InternalBulkHashesResp, error) {
		resp, err := drsCtx.Client.InternalAPI().InternalBulkHashesWithResponse(ctx, internalapi.BulkHashesRequest{Hashes: hashes})
		if err != nil {
			return nil, err
		}
		if resp.JSON200 == nil {
			return nil, apierror.FromResponse(resp.HTTPResponse, resp.Body)
		}
		return resp, nil
	})
}

func internalRecordToDRSObject(record internalapi.InternalRecord) drsapi.DrsObject {
	obj := drsapi.DrsObject{Id: record.Did, SelfUri: "drs://" + record.Did}
	if record.Size != nil {
		obj.Size = *record.Size
	}
	// Prefer a provided name.
	name := record.Name
	if name != nil {
		base := path.Base(strings.TrimSpace(*name))
		if base == "." || base == "/" || base == "" {
			base = strings.TrimSpace(*name)
		}
		obj.Name = &base
	}
	if record.Hashes != nil {
		obj.Checksums = make([]drsapi.Checksum, 0, len(*record.Hashes))
		for typ, checksum := range *record.Hashes {
			obj.Checksums = append(obj.Checksums, drsapi.Checksum{Type: typ, Checksum: checksum})
		}
	}
	if record.ControlledAccess != nil {
		controlled := syaccess.NormalizeAccessResources(*record.ControlledAccess)
		obj.ControlledAccess = &controlled
	}
	if record.AccessMethods != nil {
		methods := append([]drsapi.AccessMethod(nil), (*record.AccessMethods)...)
		obj.AccessMethods = &methods
	}
	// Preserve representable metadata fields from the internal record.
	if record.Description != nil {
		obj.Description = record.Description
	}
	if record.Version != nil {
		obj.Version = record.Version
	}
	if record.CreatedTime != nil {
		if t, err := time.Parse(time.RFC3339, *record.CreatedTime); err == nil {
			obj.CreatedTime = t
		}
	}
	if record.UpdatedTime != nil {
		if t, err := time.Parse(time.RFC3339, *record.UpdatedTime); err == nil {
			obj.UpdatedTime = &t
		}
	}
	return obj
}

func ObjectsByHashForScope(ctx context.Context, drsCtx *remoteruntime.GitContext, checksum string) ([]drsapi.DrsObject, error) {
	objects, err := ObjectsByHash(ctx, drsCtx, checksum)
	if err != nil {
		return nil, err
	}
	result := make([]drsapi.DrsObject, 0, len(objects))
	for _, obj := range objects {
		if MatchesScope(&obj, drsCtx.Organization, drsCtx.ProjectId) {
			result = append(result, obj)
		}
	}
	return result, nil
}

func ObjectsByHashesForScope(ctx context.Context, drsCtx *remoteruntime.GitContext, checksums []string) (map[string][]drsapi.DrsObject, error) {
	objectsByChecksum, err := ObjectsByHashes(ctx, drsCtx, checksums)
	if err != nil {
		return nil, err
	}
	results := make(map[string][]drsapi.DrsObject, len(objectsByChecksum))
	for checksum, objects := range objectsByChecksum {
		filtered := make([]drsapi.DrsObject, 0, len(objects))
		for _, obj := range objects {
			if MatchesScope(&obj, drsCtx.Organization, drsCtx.ProjectId) {
				filtered = append(filtered, obj)
			}
		}
		results[checksum] = filtered
	}
	return results, nil
}
