package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVerifiedHubDownloadChecksFallbackMetadata(t *testing.T) {
	const data = "verified bytes"
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	for _, tc := range []struct{ name, id, hubSum, directSum, wantErr string }{
		{"matching", "A", sum, sum, ""},
		{"different ID", "B", sum, sum, "identity mismatch"},
		{"inferred ID", "", sum, sum, "identity mismatch"},
		{"missing Hub hash", "A", "", sum, "without SHA-256"},
		{"missing direct hash", "A", sum, "", "without SHA-256"},
		{"changed hash", "A", sum, strings.Repeat("0", 64), "SHA-256 mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.wantErr != "" {
					t.Error("requested bytes despite invalid fallback metadata")
				}
				fmt.Fprint(w, data)
			}))
			defer download.Close()
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/ga4gh/drs/v1/objects/A":
					direct := ResolvedObject{ID: tc.id, Size: int64(len(data)), AccessMethods: []AccessMethod{
						{Type: "https", AccessURL: &ResolvedAccess{URL: download.URL}},
					}}
					if tc.directSum != "" {
						direct.Checksums = []Checksum{{Type: "sha-256", Checksum: tc.directSum}}
					}
					json.NewEncoder(w).Encode(direct)
				default:
					t.Errorf("unexpected request %s", r.URL)
				}
			}))
			defer server.Close()
			hub, err := NewTerraHubWithClient(server.URL, server.Client())
			require.NoError(t, err)
			hub.fallback, err = NewAnVILWithClient(server.URL, server.Client())
			require.NoError(t, err)
			obj := &ResolvedObject{DRSURI: "drs://drs.anv0:A", ID: "A", Size: int64(len(data))}
			if tc.hubSum != "" {
				obj.Checksums = []Checksum{{Type: "sha256", Checksum: tc.hubSum}}
			}
			dest := filepath.Join(t.TempDir(), "object")
			err = DownloadVerifiedToCache(t.Context(), hub, obj, dest)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.NoFileExists(t, dest)
				return
			}
			require.NoError(t, err)
			got, err := os.ReadFile(dest)
			require.NoError(t, err)
			require.Equal(t, data, string(got))
		})
	}
}

func TestTerraHubResolverContract(t *testing.T) {
	t.Setenv("GOOGLE_PROJECT", "requester-billing-project")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v4/drs/resolve" {
			t.Errorf("request = %s %s, want POST /api/v4/drs/resolve", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer hub-test-token" {
			t.Errorf("Authorization = %q, want test bearer", got)
		}
		var request struct {
			URL         string   `json:"url"`
			Fields      []string `json:"fields"`
			UserProject string   `json:"userProject"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if request.URL != "drs://drs.anv0:v2_fixture" {
			t.Errorf("request URL = %q", request.URL)
		}
		if strings.Join(request.Fields, ",") != "size,fileName,hashes,accessUrl,gsUri" {
			t.Errorf("request fields = %v", request.Fields)
		}
		if request.UserProject != "requester-billing-project" {
			t.Errorf("request userProject = %q", request.UserProject)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"size":43,"fileName":"fixture.vcf.gz","hashes":{"md5":"abc","crc32c":"def"},"accessUrl":{"url":"https://storage.example/object","headers":{"X-Fixture":"fixture-token","Accept":"application/octet-stream"}}}`))
	}))
	defer server.Close()

	client := server.Client()
	baseTransport := client.Transport
	client.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		request.Header.Set("Authorization", "Bearer hub-test-token")
		return baseTransport.RoundTrip(request)
	})
	r, err := NewTerraHubWithClient(server.URL, client)
	if err != nil {
		t.Fatal(err)
	}
	object, err := r.GetObject(context.Background(), "drs://drs.anv0:v2_fixture")
	if err != nil {
		t.Fatal(err)
	}
	if object.ID != "v2_fixture" || object.DRSURI != "drs://drs.anv0:v2_fixture" || object.Name != "fixture.vcf.gz" || object.Size != 43 {
		t.Fatalf("object metadata = %+v", object)
	}
	if len(object.Checksums) != 2 || object.Checksums[0] != (Checksum{Type: "crc32c", Checksum: "def"}) || object.Checksums[1] != (Checksum{Type: "md5", Checksum: "abc"}) {
		t.Fatalf("object checksums = %+v", object.Checksums)
	}
	if len(object.AccessMethods) != 1 || object.AccessMethods[0].AccessURL == nil {
		t.Fatalf("access methods = %+v", object.AccessMethods)
	}
	access := object.AccessMethods[0].AccessURL
	if access.URL != "https://storage.example/object" || strings.Join(access.Headers, ",") != "Accept: application/octet-stream,X-Fixture: fixture-token" {
		t.Fatalf("access URL = %+v", access)
	}
}

func TestTerraHubResolverBillingProject(t *testing.T) {
	for _, tc := range []struct {
		name, value, want string
	}{
		{"empty", "", ""},
		{"whitespace", " \t\n", ""},
		{"trimmed", " requester-billing-project \n", "requester-billing-project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_PROJECT", tc.value)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("x-user-project"); got != "" {
					t.Errorf("Hub resolve must not send x-user-project header, got %q", got)
				}
				var request map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode request: %v", err)
				}
				if _, ok := request["googleProject"]; ok {
					t.Error("resolve request must use userProject, not googleProject")
				}
				project, present := request["userProject"]
				if tc.want == "" {
					if present {
						t.Errorf("empty billing project must be omitted, got %s", project)
					}
				} else if string(project) != `"`+tc.want+`"` {
					t.Errorf("userProject = %s, want %q", project, tc.want)
				}
				_, _ = w.Write([]byte(`{"size":0}`))
			}))
			defer server.Close()
			r, err := NewTerraHubWithClient(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.GetObject(context.Background(), "drs://drs.anv0:v2_fixture"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTerraHubDownloadPreservesBillingURL(t *testing.T) {
	t.Setenv("GOOGLE_PROJECT", "requester-billing-project")
	const target = "/object?userProject=requester-billing-project&X-Goog-Signature=fixture%2Bsignature"
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-user-project"); got != "" {
			t.Errorf("billing header leaked to download: %q", got)
		}
		if r.RequestURI != target {
			t.Errorf("download URL = %q, want %q", r.RequestURI, target)
		}
		if r.Header.Get("X-Fixture") != "download-token" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected download headers: %v", r.Header)
		}
		_, _ = w.Write([]byte("data"))
	}))
	defer download.Close()
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["userProject"] != "requester-billing-project" {
			t.Errorf("billing request = %v, error %v", request, err)
			http.Error(w, "billing project required", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"size":      4,
			"gsUri":     "gs://fixture-bucket/object",
			"accessUrl": map[string]any{"url": download.URL + target, "headers": map[string]string{"X-Fixture": "download-token"}},
		})
	}))
	defer hub.Close()
	r, err := NewTerraHubWithClient(hub.URL, hub.Client())
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "object")
	if err := DownloadToCache(context.Background(), r, "drs://drs.anv0:v2_fixture", destination); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(destination); err != nil || string(got) != "data" {
		t.Fatalf("downloaded content = %q, error %v", got, err)
	}
}

func TestTerraHubDownloadReportsMissingAccessURLAndAvailableMethods(t *testing.T) {
	t.Setenv("GOOGLE_PROJECT", "fixture-billing-project")
	for _, tc := range []struct {
		name, body, methods string
	}{
		{"gs only", `{"size":4,"accessUrl":null,"gsUri":"gs://fixture-bucket/object?token=secret"}`, `access_methods=[{type="gs" access_id="" url_scheme="gs"}]`},
		{"no methods", `{"size":4,"accessUrl":null}`, `access_methods=[]`},
		{"empty URL", `{"size":4,"accessUrl":{"url":"","headers":{"Authorization":"Bearer secret"}}}`, `access_methods=[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			r, err := NewTerraHubWithClient(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "object")
			err = DownloadToCache(context.Background(), r, "drs://drs.anv0:v2_fixture", destination)
			if err == nil {
				t.Fatal("expected an error for Hub metadata without a download URL")
			}
			for _, want := range []string{tc.methods, "Terra DRS Hub returned no usable HTTP(S) accessUrl", `GOOGLE_PROJECT="fixture-billing-project"`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error missing %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "fixture-bucket") {
				t.Errorf("error leaked access URL or headers: %v", err)
			}
			if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
				t.Errorf("unavailable download created an object: %v", statErr)
			}
		})
	}
}

func TestTerraHubDownloadFallsBackToConfiguredDRSMethods(t *testing.T) {
	t.Setenv("GOOGLE_PROJECT", "requester-project")
	for _, tc := range []struct {
		name, hubScheme   string
		accessID          bool
		badChecksum       bool
		badDirectChecksum bool
		goodHubChecksum   bool
	}{
		{name: "gs URL", hubScheme: "gs"},
		{name: "missing URL"},
		{name: "resolve gs access ID to HTTP", hubScheme: "gs", accessID: true},
		{name: "Hub HTTPS needs no fallback", hubScheme: "https"},
		{name: "direct checksum without Hub hashes", badDirectChecksum: true},
		{name: "conflicting direct and Hub hashes", badDirectChecksum: true, goodHubChecksum: true},
		{name: "preserve Hub checksum validation", hubScheme: "gs", badChecksum: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const target = "/payload?userProject=provider-project&signature=raw%2Bvalue"
			download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI != target || r.Header.Get("X-Download-Token") != "fixture-token" || r.Header.Get("Authorization") != "" {
					t.Errorf("download changed URL/headers: %s %v", r.RequestURI, r.Header)
				}
				_, _ = w.Write([]byte("data"))
			}))
			defer download.Close()
			access := ResolvedAccess{URL: download.URL + target, Headers: []string{"X-Download-Token: fixture-token"}}
			var requests []string
			drs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.URL.Path)
				if got := r.Header.Get("x-user-project"); got != "requester-project" {
					t.Errorf("fallback x-user-project = %q, want requester-project", got)
				}
				if r.Header.Get("Authorization") != "Bearer fixture-drs-token" {
					t.Errorf("fallback missing DRS authentication: %v", r.Header)
				}
				switch r.URL.Path {
				case "/ga4gh/drs/v1/objects/v2_fixture":
					https := AccessMethod{Type: "https", AccessURL: &access}
					if tc.accessID {
						https = AccessMethod{Type: "https", AccessID: "https-access"}
					}
					md5sum := "8d777f385d3dfec8815d20f7496026dc" // MD5 of "data"
					if tc.badDirectChecksum {
						md5sum = strings.Repeat("0", 32)
					}
					_ = json.NewEncoder(w).Encode(ResolvedObject{ID: "v2_fixture", Size: 4, Checksums: []Checksum{{Type: "md5", Checksum: md5sum}}, AccessMethods: []AccessMethod{
						{Type: "gs", AccessID: "gcp-access", AccessURL: &ResolvedAccess{URL: "gs://fixture-bucket/object"}},
						https,
					}})
				case "/ga4gh/drs/v1/objects/v2_fixture/access/gcp-access":
					if !tc.accessID {
						t.Error("inline HTTP option should not require access-ID resolution")
					}
					_ = json.NewEncoder(w).Encode(access)
				case "/ga4gh/drs/v1/objects/v2_fixture/access/https-access":
					_ = json.NewEncoder(w).Encode(access)
				default:
					http.NotFound(w, r)
				}
			}))
			defer drs.Close()
			hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				metadata := map[string]any{"size": 4, "accessUrl": nil, "gsUri": "gs://fixture-bucket/object"}
				switch tc.hubScheme {
				case "gs":
					metadata["accessUrl"] = map[string]any{"url": "gs://fixture-bucket/object"}
				case "https":
					metadata["accessUrl"] = map[string]any{"url": access.URL, "headers": map[string]string{"X-Download-Token": "fixture-token"}}
				}
				if tc.goodHubChecksum {
					metadata["hashes"] = map[string]string{"md5": "8d777f385d3dfec8815d20f7496026dc"}
				}
				if tc.badChecksum {
					metadata["hashes"] = map[string]string{"md5": strings.Repeat("0", 32)}
				}
				_ = json.NewEncoder(w).Encode(metadata)
			}))
			defer hub.Close()
			r, err := NewTerraHubWithClient(hub.URL, hub.Client())
			if err != nil {
				t.Fatal(err)
			}
			client := drs.Client()
			base := client.Transport
			client.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.Header.Set("Authorization", "Bearer fixture-drs-token")
				return base.RoundTrip(req)
			})
			r.fallback, err = NewAnVILWithClient(drs.URL, client)
			if err != nil {
				t.Fatal(err)
			}
			// Metadata-only resolution must not trigger the download fallback.
			if _, err := r.GetObject(context.Background(), "drs://untrusted.example/v2_fixture"); err != nil || len(requests) != 0 {
				t.Fatalf("metadata resolution contacted fallback DRS: %v, %v", requests, err)
			}
			destination := filepath.Join(t.TempDir(), "object")
			err = DownloadToCache(context.Background(), r, "drs://untrusted.example/v2_fixture", destination)
			if tc.badChecksum || tc.badDirectChecksum {
				if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
					t.Fatalf("Hub checksum validation lost: %v", err)
				}
				if _, err := os.Stat(destination); !os.IsNotExist(err) {
					t.Fatalf("invalid bytes promoted: %v", err)
				}
			} else if body, readErr := os.ReadFile(destination); err != nil || readErr != nil || string(body) != "data" {
				t.Fatalf("fallback download failed: %v, %v, %q", err, readErr, body)
			}
			wantRequests := 1
			if tc.accessID {
				wantRequests++
			} else if tc.hubScheme == "https" {
				wantRequests = 0
			}
			if len(requests) != wantRequests {
				t.Fatalf("DRS requests = %v, want %d", requests, wantRequests)
			}
		})
	}
}

func TestTerraHubFallbackPreservesFailuresAndMethodDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		hubStatus, drsStatus int
	}{
		{"Hub unauthorized", http.StatusUnauthorized, http.StatusOK},
		{"Hub forbidden", http.StatusForbidden, http.StatusOK},
		{"DRS unauthorized", http.StatusOK, http.StatusUnauthorized},
		{"DRS has no usable method", http.StatusOK, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			drs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.WriteHeader(tc.drsStatus)
				_, _ = w.Write([]byte(`{"size":4,"access_methods":[{"type":"s3","access_id":"aws-access","access_url":{"url":"s3://private-bucket/object?signature=secret"}}]}`))
			}))
			defer drs.Close()
			hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.hubStatus)
				_, _ = w.Write([]byte(`{"size":4,"accessUrl":null,"gsUri":"gs://private-bucket/object?signature=secret"}`))
			}))
			defer hub.Close()
			r, err := NewTerraHubWithClient(hub.URL, hub.Client())
			if err != nil {
				t.Fatal(err)
			}
			r.fallback, err = NewAnVILWithClient(drs.URL, drs.Client())
			if err != nil {
				t.Fatal(err)
			}
			err = DownloadToCache(context.Background(), r, "drs://drs.anv0:v2_fixture", filepath.Join(t.TempDir(), "object"))
			if err == nil {
				t.Fatal("expected a download resolution failure")
			}
			if tc.hubStatus != http.StatusOK {
				if !errors.Is(err, ErrUnauthorized) || requests != 0 {
					t.Fatalf("Hub authorization failure was bypassed: %v, DRS requests %d", err, requests)
				}
				return
			}
			if !strings.Contains(err.Error(), `type="gs"`) {
				t.Fatalf("Hub access method missing: %v", err)
			}
			if tc.drsStatus == http.StatusUnauthorized {
				if !strings.Contains(err.Error(), "fetch fallback DRS object: not authorized") {
					t.Fatalf("fallback DRS error missing: %v", err)
				}
			} else if !strings.Contains(err.Error(), `type="s3" access_id="aws-access" url_scheme="s3"`) {
				t.Fatalf("fallback access method missing: %v", err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private-bucket") {
				t.Fatalf("access URL leaked: %v", err)
			}
		})
	}
}

func TestTerraHubHTTPClientAllowsOnlyLoopbackHTTP(t *testing.T) {
	client := &http.Client{}
	for _, endpoint := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		if _, err := NewTerraHubWithClient(endpoint, client); err != nil {
			t.Errorf("NewTerraHubWithClient(%q): %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{"http://hub.example", "https://hub.example/path?token=x", "https://user:pass@hub.example"} {
		if _, err := NewTerraHubWithClient(endpoint, client); err == nil {
			t.Errorf("NewTerraHubWithClient(%q) unexpectedly succeeded", endpoint)
		}
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}
