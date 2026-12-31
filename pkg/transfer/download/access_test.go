package download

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

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/calypr/git-drs/pkg/transfer/globus"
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
					drsCtx := &drs.Connection{Client: client}
					got := ""
					switch mode {
					case "bulk":
						results, resolveErr := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, Options{}, []drsapi.DrsObject{obj})
						got, err = results[obj.Id].AccessURL.Url, resolveErr
					case "single":
						result, resolveErr := planResolvedAccess(t.Context(), drsCtx, Options{}, obj)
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

func TestRefreshAccessURLSigningFailureKeepsExpiredURL(t *testing.T) {
	requests := 0
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{Transport: downloadRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"message":"signing temporarily unavailable"}`)),
			Request:    req,
		}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	source := &resolvedSource{
		drsClient: client.DRSAPI(),
		objectID:  "object-1",
		accessID:  "https-access",
		accessURL: "https://signed.example/expired",
	}
	if _, _, err := source.refreshAccessURL(t.Context(), source.accessURL); err == nil {
		t.Fatal("expected DRS signing failure")
	}
	if source.accessURL != "https://signed.example/expired" || requests != 1 {
		t.Fatalf("failed refresh changed cached URL or request count: URL=%q requests=%d", source.accessURL, requests)
	}
}

func TestNativeCloudURLsWithoutIDsAreSkippedInSingleAndBulkPlans(t *testing.T) {
	for _, scheme := range []string{"gs", "s3"} {
		for _, mode := range []string{"single", "bulk"} {
			t.Run(scheme+"/"+mode, func(t *testing.T) {
				logPath := filepath.Join(t.TempDir(), "git-drs.log")
				if _, err := logger.NewLogger(logPath, false); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = logger.Close() })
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
				drsCtx := &drs.Connection{Client: client, Logger: logger}
				options := Options{AccessMethodPolicy: "prefer:" + scheme}
				obj := drsapi.DrsObject{Id: "object-1", AccessMethods: &methods}
				var got ResolvedAccess
				if mode == "bulk" {
					results, err := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, options, []drsapi.DrsObject{obj})
					if err != nil {
						t.Fatal(err)
					}
					got = results[obj.Id]
				} else {
					got, err = planResolvedAccess(t.Context(), drsCtx, options, obj)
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
				options.AccessMethodPolicy = "require:" + scheme
				if _, err := planResolvedAccess(t.Context(), drsCtx, options, obj); err == nil || !strings.Contains(err.Error(), "native cloud downloads are not supported") || requests != 1 {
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
					drsCtx := &drs.Connection{Client: client}
					options := Options{AccessMethodPolicy: "require:" + scheme}
					var got ResolvedAccess
					if mode == "bulk" {
						all, resolveErr := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, options, []drsapi.DrsObject{obj})
						got, err = all[obj.Id], resolveErr
					} else {
						got, err = planResolvedAccess(t.Context(), drsCtx, options, obj)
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
			drsCtx := &drs.Connection{Client: client}
			obj := drsapi.DrsObject{Id: "object-1", AccessMethods: &methods}
			var got ResolvedAccess
			if mode == "bulk" {
				all, resolveErr := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, Options{}, []drsapi.DrsObject{obj})
				got, err = all[obj.Id], resolveErr
			} else {
				got, err = planResolvedAccess(t.Context(), drsCtx, Options{}, obj)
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
			if _, err := logger.NewLogger(logPath, false); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = logger.Close() })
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
			drsCtx := &drs.Connection{Client: client, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
			obj := drsapi.DrsObject{Id: "object-1", AccessMethods: &methods}
			var got ResolvedAccess
			if mode == "bulk" {
				all, err := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, Options{}, []drsapi.DrsObject{obj})
				if err != nil {
					t.Fatal(err)
				}
				got = all[obj.Id]
			} else {
				got, err = planResolvedAccess(t.Context(), drsCtx, Options{}, obj)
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
	t.Setenv(globus.TransferTokenEnv, "token")
	t.Setenv(globusDestCollectionEnv, "")
	drsCtx := &drs.Connection{Client: raw}
	options := Options{AccessMethodPolicy: "prefer:globus"}

	got, err := planResolvedAccess(t.Context(), drsCtx, options, drsapi.DrsObject{Id: "object-1", AccessMethods: &methods})
	if err != nil || got.AccessURL.Url != httpsURL.Url {
		t.Fatalf("planned URL = %+v, %v; want HTTPS fallback", got, err)
	}
	options.AccessMethodPolicy = "require:globus"
	if _, err := planResolvedAccess(t.Context(), drsCtx, options, drsapi.DrsObject{Id: "object-1", AccessMethods: &methods}); err == nil || !strings.Contains(err.Error(), "destination_collection_unmapped") {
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
		got, err := planResolvedAccess(t.Context(), &drs.Connection{Client: raw}, Options{}, drsapi.DrsObject{Id: "object-1", AccessMethods: &methods})
		if err != nil || got.AccessURL.Url != "https://signed.example/object" || requestPath != "/ga4gh/drs/v1/objects/object-1/access/signed" {
			t.Fatalf("planned URL = %+v, path = %q, error = %v", got, requestPath, err)
		}
	})

	t.Run("try next method", func(t *testing.T) {
		methods := []drsapi.AccessMethod{
			{Type: drsapi.AccessMethodTypeHttps, AccessUrl: &drsapi.AccessURL{Url: "https:///object"}},
			{Type: drsapi.AccessMethodTypeHttps, AccessUrl: &drsapi.AccessURL{Url: "https://public.example/object"}},
		}
		got, err := planResolvedAccess(t.Context(), &drs.Connection{}, Options{}, drsapi.DrsObject{Id: "object-1", AccessMethods: &methods})
		if err != nil || got.AccessURL.Url != "https://public.example/object" {
			t.Fatalf("planned URL = %+v, error = %v", got, err)
		}
	})
}

func TestResolvedAccessReadinessAllowsFilesystemOnlyForLocalRemote(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	local := &drs.Connection{RemoteType: drs.LocalServerType}
	if state, _ := resolvedAccessReadiness(local, Options{}, path); state != globus.Ready {
		t.Fatalf("local filesystem readiness = %s, want ready", state)
	}
	remote := &drs.Connection{RemoteType: drs.Gen3ServerType}
	if state, _ := resolvedAccessReadiness(remote, Options{}, path); state != globus.Disabled {
		t.Fatalf("remote filesystem readiness = %s, want disabled", state)
	}
}

func TestAccessPolicyPrecedence(t *testing.T) {
	ctx := Options{AccessMethodPolicy: "prefer:https", CommandAccessMethod: "globus"}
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
	t.Setenv(globus.TransferTokenEnv, "token")
	t.Setenv(globusDestCollectionEnv, "")
	drsCtx := &drs.Connection{Client: &syclient.Client{}}
	options := Options{AccessMethodPolicy: "require:globus"}
	_, err := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, options, objects)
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
		var err error
		bulkBody, err = io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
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
	t.Setenv(globus.TransferTokenEnv, "token")
	t.Setenv(globusDestCollectionEnv, "destination-collection")
	drsCtx := &drs.Connection{Client: raw}
	options := Options{AccessMethodPolicy: "prefer:globus"}
	got, err := BulkResolvedAccessURLsForObjects(t.Context(), drsCtx, options, []drsapi.DrsObject{{Id: "obj-1", AccessMethods: &methods}})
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
	access, err := BulkResolvedAccessURLsForObjects(t.Context(), &drs.Connection{Client: client}, Options{}, objects)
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
	got, err := BulkResolvedAccessURLsForObjects(t.Context(), &drs.Connection{Client: client}, Options{}, []drsapi.DrsObject{{Id: "obj-1", AccessMethods: &methods}})
	if err != nil {
		t.Fatal(err)
	}
	if individualRequests != 1 || got["obj-1"].AccessURL.Url != "https://stable.example/object" {
		t.Fatalf("duplicate bulk result did not fall back deterministically: requests=%d result=%+v", individualRequests, got["obj-1"])
	}
}

func TestBulkResolvedAccessSkipsDuplicateMethodResultsAndPreservesPolicyOrder(t *testing.T) {
	preferredID, secondaryID := "preferred", "secondary"
	methods := []drsapi.AccessMethod{
		{Type: drsapi.AccessMethodTypeHttps, AccessId: &preferredID},
		{Type: drsapi.AccessMethodTypeHttps, AccessId: &secondaryID},
	}
	individualRequests := 0
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := ""
		switch r.URL.Path {
		case "/ga4gh/drs/v1/objects/access":
			body = `{"resolved_drs_object_access_urls":[` +
				`{"drs_object_id":"obj-1","drs_access_id":"secondary","url":"https://secondary-one.example/object"},` +
				`{"drs_object_id":"obj-1","drs_access_id":"secondary","url":"https://secondary-two.example/object"},` +
				`{"drs_object_id":"obj-1","drs_access_id":"preferred","url":"https://preferred.example/object"}` +
				`]}`
		default:
			return nil, fmt.Errorf("unexpected request path %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	got, err := BulkResolvedAccessURLsForObjects(t.Context(), &drs.Connection{Client: client}, Options{}, []drsapi.DrsObject{{Id: "obj-1", AccessMethods: &methods}})
	if err != nil {
		t.Fatal(err)
	}
	if individualRequests != 0 || got["obj-1"].AccessID != preferredID || got["obj-1"].AccessURL.Url != "https://preferred.example/object" {
		t.Fatalf("duplicate lower-ranked result changed preferred selection: requests=%d result=%+v", individualRequests, got["obj-1"])
	}
}

func TestBulkResolvedAccessRetriesTransientReadErrors(t *testing.T) {
	accessID := "https-id"
	methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeHttps, AccessId: &accessID}}
	requests := 0
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Path != "/ga4gh/drs/v1/objects/access" {
			return nil, fmt.Errorf("unexpected request path %s", r.URL.Path)
		}
		if requests == 1 {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"message":"temporary failure"}`)), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"resolved_drs_object_access_urls":[{"drs_object_id":"obj-1","drs_access_id":"https-id","url":"https://signed.example/object"}]}`)), Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	got, err := BulkResolvedAccessURLsForObjects(t.Context(), &drs.Connection{Client: client}, Options{}, []drsapi.DrsObject{{Id: "obj-1", AccessMethods: &methods}})
	if err != nil {
		t.Fatal(err)
	}
	if requests != 2 || got["obj-1"].AccessURL.Url != "https://signed.example/object" {
		t.Fatalf("bulk retry used %d requests and resolved %+v", requests, got["obj-1"])
	}
}

func TestBulkResolvedAccessSurfacesAuthorizationAndPermanentErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			accessID := "https-id"
			methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeHttps, AccessId: &accessID}}
			requests := 0
			httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if r.URL.Path != "/ga4gh/drs/v1/objects/access" {
					return nil, fmt.Errorf("bulk failure fell back to individual request %s", r.URL.Path)
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"message":"fixture failure"}`)), Request: r}, nil
			})}
			client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
			if err != nil {
				t.Fatal(err)
			}
			_, err = BulkResolvedAccessURLsForObjects(t.Context(), &drs.Connection{Client: client}, Options{}, []drsapi.DrsObject{{Id: "obj-1", AccessMethods: &methods}})
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("status %d", status)) || requests != 1 {
				t.Fatalf("bulk status %d produced error %v after %d requests", status, err, requests)
			}
		})
	}
}

func TestBulkResolvedAccessFallsBackWhenEndpointIsUnsupported(t *testing.T) {
	accessID := "https-id"
	methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeHttps, AccessId: &accessID}}
	requests := 0
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Path == "/ga4gh/drs/v1/objects/access" {
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"message":"unknown endpoint"}`)), Request: r}, nil
		}
		if r.URL.Path != "/ga4gh/drs/v1/objects/obj-1/access/https-id" {
			return nil, fmt.Errorf("unexpected request path %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"url":"https://signed.example/object"}`)), Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	got, err := BulkResolvedAccessURLsForObjects(t.Context(), &drs.Connection{Client: client}, Options{}, []drsapi.DrsObject{{Id: "obj-1", AccessMethods: &methods}})
	if err != nil {
		t.Fatal(err)
	}
	if requests != 2 || got["obj-1"].AccessURL.Url != "https://signed.example/object" {
		t.Fatalf("unsupported endpoint fallback used %d requests and resolved %+v", requests, got["obj-1"])
	}
}

func TestBulkResolvedAccessSplits413ByAccessID(t *testing.T) {
	methods := make([]drsapi.AccessMethod, 6)
	for i := range methods {
		accessID := fmt.Sprintf("https-%d", i)
		methods[i] = drsapi.AccessMethod{Type: drsapi.AccessMethodTypeHttps, AccessId: &accessID}
	}
	requests := 0
	var completedAccessIDs []string
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Path != "/ga4gh/drs/v1/objects/access" {
			return nil, fmt.Errorf("unexpected individual request %s", r.URL.Path)
		}
		var request drsapi.BulkObjectAccessId
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		if request.BulkObjectAccessIds == nil {
			return nil, fmt.Errorf("bulk request omitted object rows")
		}
		accessCount := 0
		for _, item := range *request.BulkObjectAccessIds {
			if item.BulkAccessIds != nil {
				accessCount += len(*item.BulkAccessIds)
			}
		}
		if accessCount > 2 {
			return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"message":"too many access IDs"}`)), Request: r}, nil
		}
		var results []string
		for _, item := range *request.BulkObjectAccessIds {
			if item.BulkObjectId == nil || item.BulkAccessIds == nil {
				return nil, fmt.Errorf("bulk request row omitted object or access IDs: %+v", item)
			}
			for _, id := range *item.BulkAccessIds {
				completedAccessIDs = append(completedAccessIDs, id)
				results = append(results, fmt.Sprintf(`{"drs_object_id":%q,"drs_access_id":%q,"url":%q}`, *item.BulkObjectId, id, "https://signed.example/"+id))
			}
		}
		body := `{"resolved_drs_object_access_urls":[` + strings.Join(results, ",") + `]}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	got, err := BulkResolvedAccessURLsForObjects(t.Context(), &drs.Connection{Client: client}, Options{}, []drsapi.DrsObject{{Id: "obj-1", AccessMethods: &methods}})
	if err != nil {
		t.Fatal(err)
	}
	if requests < 3 || len(completedAccessIDs) != len(methods) || got["obj-1"].AccessID != "https-0" {
		t.Fatalf("413 split used %d requests, completed IDs %v, resolved %+v", requests, completedAccessIDs, got["obj-1"])
	}
	seen := make(map[string]bool, len(completedAccessIDs))
	for _, id := range completedAccessIDs {
		if seen[id] {
			t.Fatalf("access ID %q appeared in multiple accepted chunks", id)
		}
		seen[id] = true
	}
}

func TestBulkResolvedAccessFallsBackOnPartialResponse(t *testing.T) {
	objects := make([]drsapi.DrsObject, 2)
	for i := range objects {
		id := fmt.Sprintf("object-%d", i)
		accessID := "https-" + id
		methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeHttps, AccessId: &accessID}}
		objects[i] = drsapi.DrsObject{Id: id, AccessMethods: &methods}
	}
	individualRequests := 0
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"resolved_drs_object_access_urls":[{"drs_object_id":"object-0","drs_access_id":"https-object-0","url":"https://signed.example/object-0"}]}`
		if r.URL.Path != "/ga4gh/drs/v1/objects/access" {
			individualRequests++
			if r.URL.Path != "/ga4gh/drs/v1/objects/object-1/access/https-object-1" {
				return nil, fmt.Errorf("unexpected fallback path %s", r.URL.Path)
			}
			body = `{"url":"https://signed.example/object-1"}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	got, err := BulkResolvedAccessURLsForObjects(t.Context(), &drs.Connection{Client: client}, Options{}, objects)
	if err != nil {
		t.Fatal(err)
	}
	if individualRequests != 1 || len(got) != len(objects) || got["object-1"].AccessURL.Url != "https://signed.example/object-1" {
		t.Fatalf("partial bulk response fallback used %d requests and resolved %+v", individualRequests, got)
	}
}

func TestUnsupportedAccessScheme(t *testing.T) {
	for _, tc := range []struct{ rawURL, want string }{
		{"gs://bucket/object", "gs"},
		{" S3://bucket/object?token=secret ", "s3"},
		{"https://storage.example/object", ""},
		{"http://storage.example/object", ""},
		{"file:///tmp/object", ""},
		{"/tmp/object", ""},
		{"", ""},
	} {
		if got := unsupportedAccessScheme(tc.rawURL); got != tc.want {
			t.Errorf("UnsupportedAccessScheme(%q) = %q, want %q", tc.rawURL, got, tc.want)
		}
	}
}
