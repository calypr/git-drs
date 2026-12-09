package transfer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/calypr/git-drs/internal/config"
	"github.com/calypr/git-drs/internal/drslog"
	"github.com/calypr/git-drs/internal/globusauth"
	"github.com/calypr/git-drs/internal/remoteruntime"
	drsapi "github.com/calypr/syfon/apigen/drs"
	syclient "github.com/calypr/syfon/client"
)

func TestAccessRequestsBillingProject(t *testing.T) {
	for _, mode := range []string{"single", "bulk", "refresh"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct{ name, value, want string }{
				{"unset", "", ""},
				{"empty", "", ""},
				{"whitespace", " \t\n", ""},
				{"trimmed", " requester-billing-project \n", "requester-billing-project"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv("GOOGLE_PROJECT", "initial-project")
					requests := 0
					client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{Transport: downloadRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						requests++
						if got := req.Header.Get("x-user-project"); got != tc.want {
							t.Errorf("x-user-project = %q, want %q", got, tc.want)
						}
						body := `{"url":"https://signed.example/object"}`
						if mode == "bulk" {
							if req.Method != http.MethodPost || req.URL.Path != "/ga4gh/drs/v1/objects/access" {
								t.Errorf("unexpected bulk request: %s %s", req.Method, req.URL.Path)
							}
							body = `{"resolved_drs_object_access_urls":[{"drs_object_id":"object-1","drs_access_id":"https-access","url":"https://signed.example/object"}]}`
						} else if req.Method != http.MethodGet || req.URL.Path != "/ga4gh/drs/v1/objects/object-1/access/https-access" {
							t.Errorf("unexpected access request: %s %s", req.Method, req.URL.Path)
						}
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
					})}))
					if err != nil {
						t.Fatal(err)
					}
					t.Setenv("GOOGLE_PROJECT", tc.value)
					if tc.name == "unset" {
						if err := os.Unsetenv("GOOGLE_PROJECT"); err != nil {
							t.Fatal(err)
						}
					}
					accessID := "https-access"
					methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeHttps, AccessId: &accessID}}
					obj := drsapi.DrsObject{Id: "object-1", AccessMethods: &methods}
					drsCtx := &remoteruntime.GitContext{Client: client}
					got := ""
					switch mode {
					case "bulk":
						results, resolveErr := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, []drsapi.DrsObject{obj})
						got, err = results[obj.Id].AccessURL.Url, resolveErr
					case "single":
						result, resolveErr := planResolvedAccess(t.Context(), drsCtx, obj)
						got, err = result.AccessURL.Url, resolveErr
					case "refresh":
						src := &resolvedSource{drsClient: client.DRSAPI(), objectID: obj.Id, accessID: accessID, accessURL: "https://signed.example/expired"}
						got, _, err = src.refreshAccessURL(t.Context(), src.accessURL)
					}
					if err != nil || got != "https://signed.example/object" || requests != 1 {
						t.Fatalf("access URL = %q, error = %v, requests = %d", got, err, requests)
					}
				})
			}
		})
	}
}

func TestNativeCloudURLsWithoutIDsAreSkippedInSingleAndBulkPlans(t *testing.T) {
	for _, scheme := range []string{"gs", "s3"} {
		for _, mode := range []string{"single", "bulk"} {
			t.Run(scheme+"/"+mode, func(t *testing.T) {
				logPath := filepath.Join(t.TempDir(), "git-drs.log")
				if _, err := drslog.NewLogger(logPath, false); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = drslog.Close() })
				var logs bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&logs, nil))
				httpsID := "https-access"
				methods := []drsapi.AccessMethod{
					{Type: drsapi.AccessMethodType(scheme), AccessUrl: &drsapi.AccessURL{Url: scheme + "://private-bucket/object?token=secret"}},
					{Type: drsapi.AccessMethodTypeHttps, AccessId: &httpsID},
				}
				requests := 0
				httpClient := &http.Client{Transport: downloadRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					requests++
					body := `{"url":"https://signed.example/object"}`
					if mode == "bulk" {
						if req.Method != http.MethodPost || req.URL.Path != "/ga4gh/drs/v1/objects/access" {
							return nil, fmt.Errorf("unexpected bulk path: %s %s", req.Method, req.URL.Path)
						}
						payload, err := io.ReadAll(req.Body)
						if err != nil || strings.Contains(string(payload), "cloud-") || !strings.Contains(string(payload), httpsID) {
							return nil, fmt.Errorf("bulk request included skipped access IDs: %s (%v)", payload, err)
						}
						body = `{"resolved_drs_object_access_urls":[{"drs_object_id":"object-1","drs_access_id":"https-access","url":"https://signed.example/object"}]}`
					} else if req.URL.Path != "/ga4gh/drs/v1/objects/object-1/access/https-access" {
						return nil, fmt.Errorf("native cloud method was resolved: %s", req.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
				})}
				client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
				if err != nil {
					t.Fatal(err)
				}
				drsCtx := &remoteruntime.GitContext{Client: client, Logger: logger, AccessMethodPolicy: "prefer:" + scheme}
				obj := drsapi.DrsObject{Id: "object-1", AccessMethods: &methods}
				var got ResolvedAccess
				if mode == "bulk" {
					results, err := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, []drsapi.DrsObject{obj})
					if err != nil {
						t.Fatal(err)
					}
					got = results[obj.Id]
				} else {
					got, err = planResolvedAccess(t.Context(), drsCtx, obj)
					if err != nil {
						t.Fatal(err)
					}
				}
				if got.AccessID != httpsID || got.AccessURL.Url != "https://signed.example/object" || requests != 1 {
					t.Fatalf("wrong access selection: %+v, requests=%d", got, requests)
				}
				contents, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				fileLogs := string(contents)
				for _, want := range []string{`msg="Skipping unsupported access method"`, "oid=object-1", "url_scheme=" + scheme, "native cloud downloads are not supported"} {
					if !strings.Contains(fileLogs, want) {
						t.Errorf("skip log missing %q: %s", want, fileLogs)
					}
				}
				if strings.Contains(fileLogs, "secret") || strings.Contains(fileLogs, "private-bucket") {
					t.Fatal("skip log leaked an access URL")
				}
				if strings.Contains(logs.String(), "Skipping unsupported access method") {
					t.Fatal("skip message reached the console logger")
				}
				drsCtx.AccessMethodPolicy = "require:" + scheme
				if _, err := planResolvedAccess(t.Context(), drsCtx, obj); err == nil || !strings.Contains(err.Error(), "native cloud downloads are not supported") || requests != 1 {
					t.Fatalf("required native cloud method should fail without a request: %v, requests=%d", err, requests)
				}
			})
		}
	}
}

func TestCloudAccessIDsResolveToHTTPInSingleAndBulkPlans(t *testing.T) {
	for _, scheme := range []string{"gs", "s3"} {
		for _, mode := range []string{"single", "bulk"} {
			for _, inline := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/inline=%t", scheme, mode, inline), func(t *testing.T) {
					accessID := "cloud-access"
					method := drsapi.AccessMethod{Type: drsapi.AccessMethodType(scheme), AccessId: &accessID}
					if inline {
						method.AccessUrl = &drsapi.AccessURL{Url: scheme + "://bucket/object"}
					}
					methods := []drsapi.AccessMethod{method}
					obj := drsapi.DrsObject{Id: "object-1", AccessMethods: &methods}
					requests := 0
					client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{Transport: downloadRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						requests++
						body := `{"url":"https://signed.example/object","headers":["X-Grant: fixture"]}`
						if mode == "bulk" {
							if req.Method != http.MethodPost || req.URL.Path != "/ga4gh/drs/v1/objects/access" {
								t.Errorf("unexpected bulk request: %s %s", req.Method, req.URL.Path)
							}
							payload, err := io.ReadAll(req.Body)
							if err != nil || !strings.Contains(string(payload), accessID) {
								t.Errorf("cloud access ID omitted from bulk request: %s (%v)", payload, err)
							}
							body = `{"resolved_drs_object_access_urls":[{"drs_object_id":"object-1","drs_access_id":"cloud-access","url":"https://signed.example/object","headers":["X-Grant: fixture"]}]}`
						} else if req.URL.Path != "/ga4gh/drs/v1/objects/object-1/access/"+accessID {
							t.Errorf("unexpected access request: %s", req.URL.Path)
						}
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
					})}))
					if err != nil {
						t.Fatal(err)
					}
					drsCtx := &remoteruntime.GitContext{Client: client, AccessMethodPolicy: "require:" + scheme}
					var got ResolvedAccess
					if mode == "bulk" {
						all, resolveErr := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, []drsapi.DrsObject{obj})
						got, err = all[obj.Id], resolveErr
					} else {
						got, err = planResolvedAccess(t.Context(), drsCtx, obj)
					}
					if err != nil || got.AccessID != accessID || got.AccessURL.Url != "https://signed.example/object" || got.AccessURL.Headers == nil || strings.Join(*got.AccessURL.Headers, ",") != "X-Grant: fixture" || requests != 1 {
						t.Fatalf("cloud access resolution = %+v, error=%v, requests=%d", got, err, requests)
					}
				})
			}
		}
	}
}

func TestAccessPlansPreferInlineHTTPWithoutResolution(t *testing.T) {
	for _, mode := range []string{"single", "bulk"} {
		t.Run(mode, func(t *testing.T) {
			accessID := "requires-resolution"
			methods := []drsapi.AccessMethod{
				{Type: drsapi.AccessMethodTypeHttps, AccessId: &accessID},
				{Type: drsapi.AccessMethodTypeS3, AccessUrl: &drsapi.AccessURL{Url: "https://inline.example/object"}},
			}
			client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{Transport: downloadRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("inline HTTP option required an unnecessary resolution: %s", req.URL.Path)
				return nil, fmt.Errorf("unexpected request")
			})}))
			if err != nil {
				t.Fatal(err)
			}
			drsCtx := &remoteruntime.GitContext{Client: client}
			obj := drsapi.DrsObject{Id: "object-1", AccessMethods: &methods}
			var got ResolvedAccess
			if mode == "bulk" {
				all, resolveErr := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, []drsapi.DrsObject{obj})
				got, err = all[obj.Id], resolveErr
			} else {
				got, err = planResolvedAccess(t.Context(), drsCtx, obj)
			}
			if err != nil || got.AccessURL.Url != "https://inline.example/object" {
				t.Fatalf("inline access = %+v, error = %v", got, err)
			}
		})
	}
}

func TestResolvedNativeCloudURLsAreSkippedAndLogged(t *testing.T) {
	for _, mode := range []string{"single", "bulk"} {
		t.Run(mode, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "git-drs.log")
			if _, err := drslog.NewLogger(logPath, false); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = drslog.Close() })
			var logs bytes.Buffer
			nativeID, httpsID := "native-access", "https-access"
			methods := []drsapi.AccessMethod{
				{Type: drsapi.AccessMethodTypeHttps, AccessId: &nativeID},
				{Type: drsapi.AccessMethodTypeHttps, AccessId: &httpsID},
			}
			requests := 0
			client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{Transport: downloadRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				body := `{"url":"https://signed.example/object"}`
				if req.URL.Path == "/ga4gh/drs/v1/objects/access" {
					body = `{"resolved_drs_object_access_urls":[{"drs_object_id":"object-1","drs_access_id":"native-access","url":"s3://private-bucket/object?token=secret"},{"drs_object_id":"object-1","drs_access_id":"https-access","url":"https://signed.example/object"}]}`
				} else if strings.HasSuffix(req.URL.Path, "/access/native-access") {
					body = `{"url":"gs://private-bucket/object?token=secret"}`
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			drsCtx := &remoteruntime.GitContext{Client: client, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
			obj := drsapi.DrsObject{Id: "object-1", AccessMethods: &methods}
			var got ResolvedAccess
			if mode == "bulk" {
				all, err := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, []drsapi.DrsObject{obj})
				if err != nil {
					t.Fatal(err)
				}
				got = all[obj.Id]
			} else {
				got, err = planResolvedAccess(t.Context(), drsCtx, obj)
				if err != nil {
					t.Fatal(err)
				}
			}
			wantRequests := 2
			if mode == "bulk" {
				wantRequests = 1
			}
			contents, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			fileLogs := string(contents)
			if got.AccessID != httpsID || requests != wantRequests || !strings.Contains(fileLogs, "access_id=native-access") {
				t.Fatalf("native resolved URL was not skipped: %+v, requests=%d, logs=%s", got, requests, fileLogs)
			}
			if strings.Contains(fileLogs, "private-bucket") || strings.Contains(fileLogs, "secret") {
				t.Fatal("skip log leaked an access URL")
			}
			if strings.Contains(logs.String(), "Skipping unsupported access method") {
				t.Fatal("skip message reached the console logger")
			}
		})
	}
}

func TestPlanAccessURLFallsBackAfterGlobusAccessResolution(t *testing.T) {
	globusID := "globus-access"
	httpsURL := &drsapi.AccessURL{Url: "https://public.example/object"}
	methods := []drsapi.AccessMethod{
		{Type: drsapi.AccessMethodTypeGlobus, AccessId: &globusID},
		{Type: drsapi.AccessMethodTypeHttps, AccessUrl: httpsURL},
	}
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"url":"globus://source-a/object"}`)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	})}
	raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(globusauth.TransferTokenEnv, "token")
	t.Setenv(globusDestCollectionEnv, "")
	drsCtx := &remoteruntime.GitContext{Client: raw, AccessMethodPolicy: "prefer:globus"}

	got, err := planAccessURL(t.Context(), drsCtx, drsapi.DrsObject{Id: "object-1", AccessMethods: &methods})
	if err != nil || got.Url != httpsURL.Url {
		t.Fatalf("planned URL = %+v, %v; want HTTPS fallback", got, err)
	}
	drsCtx.AccessMethodPolicy = "require:globus"
	if _, err := planAccessURL(t.Context(), drsCtx, drsapi.DrsObject{Id: "object-1", AccessMethods: &methods}); err == nil || !strings.Contains(err.Error(), "destination_collection_unmapped") {
		t.Fatalf("required Globus error = %v", err)
	}
}

func TestPlanAccessURLRejectsHostlessHTTP(t *testing.T) {
	t.Run("resolve access ID", func(t *testing.T) {
		accessID := "signed"
		methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeHttps, AccessId: &accessID, AccessUrl: &drsapi.AccessURL{Url: "https:///object"}}}
		var requestPath string
		httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			requestPath = r.URL.Path
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"url":"https://signed.example/object"}`)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Request:    r,
			}, nil
		})}
		raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
		if err != nil {
			t.Fatal(err)
		}
		got, err := planAccessURL(t.Context(), &remoteruntime.GitContext{Client: raw}, drsapi.DrsObject{Id: "object-1", AccessMethods: &methods})
		if err != nil || got.Url != "https://signed.example/object" || requestPath != "/ga4gh/drs/v1/objects/object-1/access/signed" {
			t.Fatalf("planned URL = %+v, path = %q, error = %v", got, requestPath, err)
		}
	})

	t.Run("try next method", func(t *testing.T) {
		methods := []drsapi.AccessMethod{
			{Type: drsapi.AccessMethodTypeHttps, AccessUrl: &drsapi.AccessURL{Url: "https:///object"}},
			{Type: drsapi.AccessMethodTypeHttps, AccessUrl: &drsapi.AccessURL{Url: "https://public.example/object"}},
		}
		got, err := planAccessURL(t.Context(), &remoteruntime.GitContext{}, drsapi.DrsObject{Id: "object-1", AccessMethods: &methods})
		if err != nil || got.Url != "https://public.example/object" {
			t.Fatalf("planned URL = %+v, error = %v", got, err)
		}
	})
}

func TestResolvedAccessReadinessAllowsFilesystemOnlyForLocalRemote(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	local := &remoteruntime.GitContext{RemoteType: config.LocalServerType}
	if state, _ := resolvedAccessReadiness(local, path); state != globusauth.Ready {
		t.Fatalf("local filesystem readiness = %s, want ready", state)
	}
	remote := &remoteruntime.GitContext{RemoteType: config.Gen3ServerType}
	if state, _ := resolvedAccessReadiness(remote, path); state != globusauth.Disabled {
		t.Fatalf("remote filesystem readiness = %s, want disabled", state)
	}
}

func TestAccessPolicyPrecedence(t *testing.T) {
	ctx := &remoteruntime.GitContext{AccessMethodPolicy: "prefer:https", CommandAccessMethod: "globus"}
	t.Setenv("GIT_DRS_ACCESS_METHOD", "prefer:s3")
	if got := accessPolicyFor(ctx); got != "require:globus" {
		t.Fatalf("command policy = %q", got)
	}
	ctx.CommandAccessMethod = ""
	if got := accessPolicyFor(ctx); got != "prefer:s3" {
		t.Fatalf("environment policy = %q", got)
	}
	t.Setenv("GIT_DRS_ACCESS_METHOD", "")
	if got := accessPolicyFor(ctx); got != "prefer:https" {
		t.Fatalf("remote policy = %q", got)
	}
}

func TestBulkAccessRequestAggregatesSelectionDiagnostics(t *testing.T) {
	globusURL := func(source string) *drsapi.AccessURL {
		return &drsapi.AccessURL{Url: "globus://" + source + "/object"}
	}
	objects := []drsapi.DrsObject{
		{Id: "one", AccessMethods: &[]drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeGlobus, AccessUrl: globusURL("source-one")}}},
		{Id: "two", AccessMethods: &[]drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeGlobus, AccessUrl: globusURL("source-two")}}},
	}
	t.Setenv(globusauth.TransferTokenEnv, "token")
	t.Setenv(globusDestCollectionEnv, "")
	drsCtx := &remoteruntime.GitContext{Client: &syclient.Client{}, AccessMethodPolicy: "require:globus"}
	_, err := BulkAccessURLsForObjects(t.Context(), drsCtx, objects)
	if err == nil || !strings.Contains(err.Error(), "object one") || !strings.Contains(err.Error(), "object two") {
		t.Fatalf("error=%v", err)
	}
}

func TestBulkResolvedAccessSelectsPolicyOrderNotResponseOrder(t *testing.T) {
	globusID := "globus-id"
	httpsID := "https-id"
	methods := []drsapi.AccessMethod{
		{Type: drsapi.AccessMethodTypeHttps, AccessId: &httpsID},
		{Type: drsapi.AccessMethodTypeGlobus, AccessId: &globusID},
	}
	var bulkBody []byte
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/ga4gh/drs/v1/objects/access" {
			return nil, fmt.Errorf("unexpected request path %s", r.URL.Path)
		}
		bulkBody, _ = io.ReadAll(r.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(`{"resolved_drs_object_access_urls":[` +
				`{"drs_object_id":"obj-1","drs_access_id":"https-id","url":"https://fallback.example/object","headers":["X-Access: fallback"]},` +
				`{"drs_object_id":"obj-1","drs_access_id":"globus-id","url":"globus://source.example/object","headers":["X-Access: preferred"]}` +
				`]}`)),
			Header:  http.Header{"Content-Type": []string{"application/json"}},
			Request: r,
		}, nil
	})}
	raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(globusauth.TransferTokenEnv, "token")
	t.Setenv(globusDestCollectionEnv, "destination-collection")
	drsCtx := &remoteruntime.GitContext{Client: raw, AccessMethodPolicy: "prefer:globus"}
	got, err := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, []drsapi.DrsObject{{Id: "obj-1", AccessMethods: &methods}})
	if err != nil {
		t.Fatalf("BulkResolvedAccessURLsForObjects returned error: %v", err)
	}
	resolved, ok := got["obj-1"]
	if !ok || resolved.AccessID != globusID || resolved.AccessURL.Url != "globus://source.example/object" {
		t.Fatalf("resolved access = %+v, want preferred Globus result", resolved)
	}
	if resolved.AccessURL.Headers == nil || (*resolved.AccessURL.Headers)[0] != "X-Access: preferred" {
		t.Fatalf("resolved headers = %+v, want preferred headers", resolved.AccessURL.Headers)
	}
	if !strings.Contains(string(bulkBody), `"https-id"`) || !strings.Contains(string(bulkBody), `"globus-id"`) {
		t.Fatalf("bulk request omitted an ordered access ID: %s", bulkBody)
	}
}

func TestBulkResolvedAccessSignsGroupInOneRequest(t *testing.T) {
	objects := make([]drsapi.DrsObject, 3)
	for i := range objects {
		id := fmt.Sprintf("object-%d", i)
		accessID := "https-" + id
		methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeHttps, AccessId: &accessID}}
		objects[i] = drsapi.DrsObject{Id: id, AccessMethods: &methods}
	}
	requests := 0
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Path != "/ga4gh/drs/v1/objects/access" {
			return nil, fmt.Errorf("unexpected individual signing request: %s", r.URL.Path)
		}
		var request drsapi.BulkObjectAccessId
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		if request.BulkObjectAccessIds == nil || len(*request.BulkObjectAccessIds) != len(objects) {
			return nil, fmt.Errorf("bulk request omitted group members: %+v", request)
		}
		var results []string
		for _, item := range *request.BulkObjectAccessIds {
			if item.BulkObjectId == nil || item.BulkAccessIds == nil || len(*item.BulkAccessIds) != 1 {
				return nil, fmt.Errorf("missing object or access ID: %+v", item)
			}
			results = append(results, fmt.Sprintf(`{"drs_object_id":%q,"drs_access_id":%q,"url":%q}`, *item.BulkObjectId, (*item.BulkAccessIds)[0], "https://signed.example/"+*item.BulkObjectId))
		}
		body := `{"resolved_drs_object_access_urls":[` + strings.Join(results, ",") + `]}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}, Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	access, err := BulkResolvedAccessURLsForObjects(t.Context(), &remoteruntime.GitContext{Client: client}, objects)
	if err != nil {
		t.Fatal(err)
	}
	if requests != 1 || len(access) != len(objects) {
		t.Fatalf("signing used %d requests and resolved %d/%d objects", requests, len(access), len(objects))
	}
}

func TestBulkResolvedAccessFallsBackOnDuplicateMethodResults(t *testing.T) {
	accessID := "https-id"
	methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeHttps, AccessId: &accessID}}
	var individualRequests int
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := ""
		switch r.URL.Path {
		case "/ga4gh/drs/v1/objects/access":
			body = `{"resolved_drs_object_access_urls":[` +
				`{"drs_object_id":"obj-1","drs_access_id":"https-id","url":"https://one.example/object"},` +
				`{"drs_object_id":"obj-1","drs_access_id":"https-id","url":"https://two.example/object"}` +
				`]}`
		case "/ga4gh/drs/v1/objects/obj-1/access/https-id":
			individualRequests++
			body = `{"url":"https://stable.example/object"}`
		default:
			return nil, fmt.Errorf("unexpected request path %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}, Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	got, err := BulkResolvedAccessURLsForObjects(t.Context(), &remoteruntime.GitContext{Client: client}, []drsapi.DrsObject{{Id: "obj-1", AccessMethods: &methods}})
	if err != nil {
		t.Fatal(err)
	}
	if individualRequests != 1 || got["obj-1"].AccessURL.Url != "https://stable.example/object" {
		t.Fatalf("duplicate bulk result did not fall back deterministically: requests=%d result=%+v", individualRequests, got["obj-1"])
	}
}
