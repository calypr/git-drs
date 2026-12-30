package download

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/calypr/git-drs/pkg/transfer/globus"

	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/calypr/syfon/client/apierror"
)

var ErrAccessMethodSelection = errors.New("access method selection failed")

// ResolvedAccess keeps the URL, request headers, and the access method that
// produced them together. The access ID is required for refreshing an expired
// URL; it must never be inferred from the object's method ordering.
type ResolvedAccess struct {
	AccessURL drsapi.AccessURL
	AccessID  string
}

// BulkResolvedAccessURLsForObjects plans each object before any transfer begins. DRS
// /access resolution is planning because it may reveal the Globus source used
// for destination routing.
func BulkResolvedAccessURLsForObjects(ctx context.Context, drsCtx *drs.Connection, options Options, objects []drsapi.DrsObject) (map[string]ResolvedAccess, error) {
	if drsCtx == nil || drsCtx.Client == nil {
		return nil, fmt.Errorf("DRS client unavailable")
	}
	out := make(map[string]ResolvedAccess, len(objects))
	var diagnostics []error
	bulkPlans, ok := bulkAccessRequest(drsCtx, options, objects)
	if ok {
		if api := drsCtx.Client.DRSAPI(); api != nil {
			resolvedURLs, err := getBulkAccessURLs(ctx, api, bulkPlans.request)
			if err != nil && !bulkAccessUnsupported(err) {
				return nil, fmt.Errorf("bulk DRS access URL request failed: %w", batchRemoteError(err))
			}
			if err == nil {
				candidates := make(map[string]map[string][]ResolvedAccess)
				for _, resolved := range resolvedURLs {
					if resolved.DrsObjectId == nil || resolved.DrsAccessId == nil || strings.TrimSpace(*resolved.DrsObjectId) == "" || strings.TrimSpace(*resolved.DrsAccessId) == "" || strings.TrimSpace(resolved.Url) == "" {
						continue
					}
					objectID := strings.TrimSpace(*resolved.DrsObjectId)
					accessID := strings.TrimSpace(*resolved.DrsAccessId)
					_, requested := bulkPlans.byObject[objectID][accessID]
					if !requested {
						continue
					}
					accessURL := drsapi.AccessURL{Headers: cloneAccessHeaders(resolved.Headers), Url: strings.TrimSpace(resolved.Url)}
					if skipUnsupportedAccessMethod(objectID, drsapi.AccessMethod{AccessId: resolved.DrsAccessId, AccessUrl: &accessURL}) {
						continue
					}
					if state, _ := resolvedAccessReadiness(drsCtx, options, accessURL.Url); state != globus.Ready {
						continue
					}
					if candidates[objectID] == nil {
						candidates[objectID] = make(map[string][]ResolvedAccess)
					}
					candidates[objectID][accessID] = append(candidates[objectID][accessID], ResolvedAccess{AccessURL: accessURL, AccessID: accessID})
				}
				for objectID, byAccessID := range candidates {
					for accessID, matches := range byAccessID {
						// Ignore duplicate results for one method. The ordinary planner
						// resolves the object if no unique bulk result remains.
						if len(matches) != 1 {
							continue
						}
						rank := bulkPlans.byObject[objectID][accessID]
						if _, exists := out[objectID]; !exists || rank < bulkPlans.rank[objectID] {
							out[objectID] = matches[0]
							bulkPlans.rank[objectID] = rank
						}
					}
				}
			}
		}
	}
	for _, obj := range objects {
		if _, ok := out[strings.TrimSpace(obj.Id)]; ok {
			continue
		}
		resolvedAccess, err := planResolvedAccess(ctx, drsCtx, options, obj)
		if err != nil {
			diagnostics = append(diagnostics, err)
			continue
		}
		out[strings.TrimSpace(obj.Id)] = resolvedAccess
	}
	return out, errors.Join(diagnostics...)
}

// getBulkAccessURLs retries transient bulk reads and recursively divides
// oversized requests. Some servers count access IDs, rather than object rows,
// when enforcing their request limit, so a single object's IDs can be split.
func getBulkAccessURLs(ctx context.Context, api *drsapi.ClientWithResponses, query drsapi.BulkObjectAccessId) ([]drsapi.BulkAccessURL, error) {
	resolved, err := drs.RetryRead(ctx, func() ([]drsapi.BulkAccessURL, error) {
		resp, err := api.GetBulkAccessURLWithResponse(ctx, query, setUserProjectHeader)
		if err != nil {
			return nil, err
		}
		if resp == nil {
			return nil, fmt.Errorf("DRS bulk access URL query returned no response")
		}
		if resp.JSON200 == nil {
			return nil, apierror.FromResponse(resp.HTTPResponse, resp.Body)
		}
		if resp.JSON200.ResolvedDrsObjectAccessUrls == nil {
			return nil, nil
		}
		return *resp.JSON200.ResolvedDrsObjectAccessUrls, nil
	})
	if err == nil {
		return resolved, nil
	}
	var apiErr *apierror.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusRequestEntityTooLarge {
		return nil, err
	}

	left, right, ok := splitBulkAccessRequest(query)
	if !ok {
		return nil, err
	}
	leftURLs, err := getBulkAccessURLs(ctx, api, left)
	if err != nil {
		return nil, err
	}
	rightURLs, err := getBulkAccessURLs(ctx, api, right)
	if err != nil {
		return nil, err
	}
	return append(leftURLs, rightURLs...), nil
}

func bulkAccessUnsupported(err error) bool {
	var apiErr *apierror.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Status {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func splitBulkAccessRequest(request drsapi.BulkObjectAccessId) (drsapi.BulkObjectAccessId, drsapi.BulkObjectAccessId, bool) {
	type requestItem = struct {
		BulkAccessIds *[]string `json:"bulk_access_ids,omitempty"`
		BulkObjectId  *string   `json:"bulk_object_id,omitempty"`
	}
	if request.BulkObjectAccessIds == nil {
		return drsapi.BulkObjectAccessId{}, drsapi.BulkObjectAccessId{}, false
	}
	items := *request.BulkObjectAccessIds
	if len(items) > 1 {
		middle := len(items) / 2
		leftItems := items[:middle]
		rightItems := items[middle:]
		return drsapi.BulkObjectAccessId{BulkObjectAccessIds: &leftItems, Passports: request.Passports},
			drsapi.BulkObjectAccessId{BulkObjectAccessIds: &rightItems, Passports: request.Passports}, true
	}
	if len(items) != 1 || items[0].BulkObjectId == nil || items[0].BulkAccessIds == nil || len(*items[0].BulkAccessIds) < 2 {
		return drsapi.BulkObjectAccessId{}, drsapi.BulkObjectAccessId{}, false
	}
	accessIDs := *items[0].BulkAccessIds
	middle := len(accessIDs) / 2
	leftIDs := accessIDs[:middle]
	rightIDs := accessIDs[middle:]
	leftItems := []requestItem{{BulkObjectId: items[0].BulkObjectId, BulkAccessIds: &leftIDs}}
	rightItems := []requestItem{{BulkObjectId: items[0].BulkObjectId, BulkAccessIds: &rightIDs}}
	return drsapi.BulkObjectAccessId{BulkObjectAccessIds: &leftItems, Passports: request.Passports},
		drsapi.BulkObjectAccessId{BulkObjectAccessIds: &rightItems, Passports: request.Passports}, true
}

type bulkAccessPlan struct {
	request  drsapi.BulkObjectAccessId
	byObject map[string]map[string]int
	rank     map[string]int
}

func bulkAccessRequest(drsCtx *drs.Connection, options Options, objects []drsapi.DrsObject) (bulkAccessPlan, bool) {
	plan := bulkAccessPlan{byObject: make(map[string]map[string]int), rank: make(map[string]int)}
	items := make([]struct {
		BulkAccessIds *[]string `json:"bulk_access_ids,omitempty"`
		BulkObjectId  *string   `json:"bulk_object_id,omitempty"`
	}, 0, len(objects))
	for _, obj := range objects {
		objectID := strings.TrimSpace(obj.Id)
		if objectID == "" {
			continue
		}
		methods, policy, err := orderedAccessMethods(obj, accessPolicyFor(options))
		if err != nil {
			continue
		}
		accessIDs := make([]string, 0, len(methods))
		byAccessID := make(map[string]int)
		for methodIndex, method := range methods {
			methodType := strings.ToLower(string(method.Type))
			if policy.mode == "require" && methodType != policy.method {
				continue
			}
			if method.Available != nil && !*method.Available {
				continue
			}
			if (method.AccessId == nil || strings.TrimSpace(*method.AccessId) == "") && skipUnsupportedAccessMethod(objectID, method) {
				continue
			}
			if methodType == "globus" {
				state, _ := globus.CredentialReadiness()
				if state != globus.Ready {
					continue
				}
			}
			accessID := ""
			if method.AccessId != nil {
				accessID = strings.TrimSpace(*method.AccessId)
			}
			if method.AccessUrl != nil && strings.TrimSpace(method.AccessUrl.Url) != "" {
				raw := strings.TrimSpace(method.AccessUrl.Url)
				if isHTTPURL(raw) || isGlobusURL(raw) || accessID == "" {
					if state, _ := resolvedAccessReadiness(drsCtx, options, raw); state == globus.Ready {
						// The ordinary planner would choose this embedded URL before
						// any later access ID, so this object cannot use bulk planning.
						accessIDs = nil
						break
					}
					continue
				}
			}
			if method.AccessId == nil {
				continue
			}
			if accessID == "" {
				continue
			}
			if _, duplicate := byAccessID[accessID]; duplicate {
				continue
			}
			byAccessID[accessID] = methodIndex
			accessIDs = append(accessIDs, accessID)
		}
		if len(accessIDs) == 0 {
			continue
		}
		items = append(items, struct {
			BulkAccessIds *[]string `json:"bulk_access_ids,omitempty"`
			BulkObjectId  *string   `json:"bulk_object_id,omitempty"`
		}{BulkAccessIds: &accessIDs, BulkObjectId: &objectID})
		plan.byObject[objectID] = byAccessID
		plan.rank[objectID] = len(methods) + 1
	}
	if len(items) == 0 {
		return plan, false
	}
	plan.request.BulkObjectAccessIds = &items
	return plan, true
}

// unsupportedAccessScheme identifies native cloud URLs the client cannot download.
func unsupportedAccessScheme(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "gs" || scheme == "s3" {
		return scheme
	}
	return ""
}

func skipUnsupportedAccessMethod(objectID string, method drsapi.AccessMethod) bool {
	rawURL, accessID := "", ""
	if method.AccessUrl != nil {
		rawURL = method.AccessUrl.Url
	}
	if method.AccessId != nil {
		accessID = *method.AccessId
	}
	scheme := unsupportedAccessScheme(rawURL)
	if scheme == "" {
		return false
	}
	logger.InfoFile("Skipping unsupported access method", "oid", objectID, "method_type", method.Type,
		"url_scheme", scheme, "access_id", accessID, "reason", "native cloud downloads are not supported")
	return true
}

type accessPolicy struct {
	mode, method string
}

func parseAccessPolicy(raw string) (accessPolicy, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" || raw == "auto" {
		return accessPolicy{mode: "auto"}, nil
	}
	mode, method, found := strings.Cut(raw, ":")
	if !found {
		return accessPolicy{mode: "prefer", method: raw}, nil
	}
	if (mode != "prefer" && mode != "require") || strings.TrimSpace(method) == "" {
		return accessPolicy{}, fmt.Errorf("invalid access-method policy %q; use auto, prefer:<type>, or require:<type>", raw)
	}
	return accessPolicy{mode: mode, method: strings.TrimSpace(method)}, nil
}

func environmentAccessPolicy() string {
	if value := strings.TrimSpace(os.Getenv("GIT_DRS_ACCESS_METHOD")); value != "" {
		return value
	}
	return strings.TrimSpace(os.Getenv("GIT_DRS_TRANSFER_PROVIDER"))
}

func accessPolicyFor(options Options) string {
	if method := strings.TrimSpace(options.CommandAccessMethod); method != "" {
		return "require:" + method
	}
	if value := environmentAccessPolicy(); value != "" {
		return value
	}
	if options.AccessMethodPolicy != "" {
		return options.AccessMethodPolicy
	}
	return "auto"
}

func orderedAccessMethods(obj drsapi.DrsObject, rawPolicy string) ([]drsapi.AccessMethod, accessPolicy, error) {
	if obj.AccessMethods == nil {
		return nil, accessPolicy{}, fmt.Errorf("%w: object %s: no access methods advertised", ErrAccessMethodSelection, obj.Id)
	}
	policy, err := parseAccessPolicy(rawPolicy)
	if err != nil {
		return nil, policy, fmt.Errorf("%w: %v", ErrAccessMethodSelection, err)
	}
	methods := append([]drsapi.AccessMethod(nil), (*obj.AccessMethods)...)
	sort.SliceStable(methods, func(i, j int) bool {
		left, right := strings.ToLower(string(methods[i].Type)), strings.ToLower(string(methods[j].Type))
		if policy.method != "" {
			leftPreferred, rightPreferred := left == policy.method, right == policy.method
			if leftPreferred != rightPreferred {
				return leftPreferred
			}
		}
		leftHTTP := methods[i].AccessUrl != nil && isHTTPURL(methods[i].AccessUrl.Url)
		rightHTTP := methods[j].AccessUrl != nil && isHTTPURL(methods[j].AccessUrl.Url)
		if leftHTTP != rightHTTP {
			return leftHTTP
		}
		leftRank, rightRank := accessMethodRank(left), accessMethodRank(right)
		if leftRank != rightRank {
			return leftRank < rightRank
		}
		return left < right
	})
	return methods, policy, nil
}

func planResolvedAccess(ctx context.Context, drsCtx *drs.Connection, options Options, obj drsapi.DrsObject) (ResolvedAccess, error) {
	methods, policy, err := orderedAccessMethods(obj, accessPolicyFor(options))
	if err != nil {
		return ResolvedAccess{}, err
	}
	diagnostics := make([]string, 0, len(methods))
	for i := range methods {
		method := &methods[i]
		methodType := strings.ToLower(string(method.Type))
		if policy.mode == "require" && methodType != policy.method {
			continue
		}
		if method.Available != nil && !*method.Available {
			diagnostics = append(diagnostics, methodType+"=disabled (marked unavailable by server)")
			continue
		}
		if (method.AccessId == nil || strings.TrimSpace(*method.AccessId) == "") && skipUnsupportedAccessMethod(obj.Id, *method) {
			diagnostics = append(diagnostics, methodType+"=disabled (native cloud downloads are not supported)")
			continue
		}
		if methodType == "globus" {
			state, reason := globus.CredentialReadiness()
			if state != globus.Ready {
				diagnostics = append(diagnostics, fmt.Sprintf("globus=%s (%s)", state, reason))
				continue
			}
		}
		resolved, err := accessURLForMethod(ctx, drsCtx, obj.Id, method)
		if err != nil {
			diagnostics = append(diagnostics, fmt.Sprintf("%s=broken (%v)", methodType, err))
			continue
		}
		resolvedMethod := *method
		resolvedMethod.AccessUrl = &resolved.AccessURL
		if skipUnsupportedAccessMethod(obj.Id, resolvedMethod) {
			diagnostics = append(diagnostics, methodType+"=disabled (native cloud downloads are not supported)")
			continue
		}
		state, reason := resolvedAccessReadiness(drsCtx, options, resolved.AccessURL.Url)
		if state == globus.Ready {
			return resolved, nil
		}
		diagnostics = append(diagnostics, fmt.Sprintf("%s=%s (%s)", methodType, state, reason))
	}
	if policy.mode == "require" && len(diagnostics) == 0 {
		diagnostics = append(diagnostics, fmt.Sprintf("%s=disabled (not advertised)", policy.method))
	}
	return ResolvedAccess{}, fmt.Errorf("%w: object %s: no usable access method for %s: %s", ErrAccessMethodSelection, obj.Id, policy.mode, strings.Join(diagnostics, "; "))
}

func accessURLForMethod(ctx context.Context, drsCtx *drs.Connection, objectID string, method *drsapi.AccessMethod) (ResolvedAccess, error) {
	accessID := ""
	if method.AccessId != nil {
		accessID = strings.TrimSpace(*method.AccessId)
	}
	if method.AccessUrl != nil && strings.TrimSpace(method.AccessUrl.Url) != "" {
		raw := strings.TrimSpace(method.AccessUrl.Url)
		if isHTTPURL(raw) || isGlobusURL(raw) || method.AccessId == nil || strings.TrimSpace(*method.AccessId) == "" {
			return ResolvedAccess{AccessURL: cloneAccessURL(*method.AccessUrl, raw), AccessID: accessID}, nil
		}
	}
	if method.AccessId == nil || strings.TrimSpace(*method.AccessId) == "" {
		return ResolvedAccess{}, fmt.Errorf("no access URL or access ID")
	}
	accessURL, err := getAccessURL(ctx, drsCtx.Client.DRSAPI(), objectID, strings.TrimSpace(*method.AccessId))
	if err != nil {
		return ResolvedAccess{}, fmt.Errorf("DRS /access resolution failed: %w", err)
	}
	return ResolvedAccess{AccessURL: cloneAccessURL(accessURL, strings.TrimSpace(accessURL.Url)), AccessID: accessID}, nil
}

func setUserProjectHeader(_ context.Context, req *http.Request) error {
	if project := strings.TrimSpace(os.Getenv("GOOGLE_PROJECT")); project != "" {
		req.Header.Set("x-user-project", project)
	}
	return nil
}

func getAccessURL(ctx context.Context, client *drsapi.ClientWithResponses, objectID, accessID string) (drsapi.AccessURL, error) {
	if client == nil {
		return drsapi.AccessURL{}, fmt.Errorf("DRS client unavailable")
	}
	resp, err := client.GetAccessURLWithResponse(ctx, drsapi.ObjectId(objectID), drsapi.AccessId(accessID), setUserProjectHeader)
	if err != nil {
		return drsapi.AccessURL{}, err
	}
	if resp.JSON200 == nil {
		return drsapi.AccessURL{}, apierror.FromResponse(resp.HTTPResponse, resp.Body)
	}
	return *resp.JSON200, nil
}

func cloneAccessHeaders(headers *[]string) *[]string {
	if headers == nil {
		return nil
	}
	copyHeaders := append([]string(nil), (*headers)...)
	return &copyHeaders
}

func cloneAccessURL(accessURL drsapi.AccessURL, resolvedURL string) drsapi.AccessURL {
	accessURL.Url = resolvedURL
	accessURL.Headers = cloneAccessHeaders(accessURL.Headers)
	return accessURL
}

func resolvedAccessReadiness(drsCtx *drs.Connection, options Options, rawURL string) (globus.Readiness, string) {
	if isHTTPURL(rawURL) {
		return globus.Ready, "HTTP handler available"
	}
	if isGlobusURL(rawURL) {
		if options.LFSObjectsRoot != "" && options.RepositoryRoot != "" {
			if err := globusStorageRepresentationError(options.LFSObjectsRoot, options.RepositoryRoot); err != nil {
				return globus.Disabled, err.Error()
			}
		}
		source, err := parseGlobusURL(rawURL)
		if err != nil {
			return globus.Broken, err.Error()
		}
		if _, _, err := resolveGlobusDestination(options, source.Collection); err != nil {
			return globus.Disabled, err.Error()
		}
		return globus.CredentialReadiness()
	}
	if isLocalFileURL(rawURL) {
		if drsCtx != nil && drsCtx.RemoteType == drs.LocalServerType {
			return globus.Ready, "local file handler available"
		}
		return globus.Disabled, "filesystem access is allowed only for local remotes"
	}
	return globus.Disabled, fmt.Sprintf("no handler for resolved URL %q", rawURL)
}

func accessMethodRank(method string) int {
	for rank, known := range []string{"https", "s3", "gs", "globus"} {
		if method == known {
			return rank
		}
	}
	return 4
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && u.Host != "" && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https"))
}

func isLocalFileURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	return err == nil && filepath.IsAbs(u.Path) && (u.Scheme == "" || strings.EqualFold(u.Scheme, "file"))
}
