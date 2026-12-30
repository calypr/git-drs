package terra

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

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
	r, err := NewTerraHubWithClient(server.URL, client, nil)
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
			r, err := NewTerraHubWithClient(server.URL, server.Client(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.GetObject(context.Background(), "drs://drs.anv0:v2_fixture"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTerraHubHTTPClientAllowsOnlyLoopbackHTTP(t *testing.T) {
	client := &http.Client{}
	for _, endpoint := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		if _, err := NewTerraHubWithClient(endpoint, client, nil); err != nil {
			t.Errorf("NewTerraHubWithClient(%q): %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{"http://hub.example", "https://hub.example/path?token=x", "https://user:pass@hub.example"} {
		if _, err := NewTerraHubWithClient(endpoint, client, nil); err == nil {
			t.Errorf("NewTerraHubWithClient(%q) unexpectedly succeeded", endpoint)
		}
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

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
			fallback, err := NewAnVILWithClient(server.URL, server.Client())
			require.NoError(t, err)
			hub, err := NewTerraHubWithClient(server.URL, server.Client(), fallback)
			require.NoError(t, err)
			obj := &ResolvedObject{DRSURI: "drs://drs.anv0:A", ID: "A", Size: int64(len(data))}
			if tc.hubSum != "" {
				obj.Checksums = []Checksum{{Type: "sha256", Checksum: tc.hubSum}}
			}
			err = hub.AddVerifiedFallbackAccess(t.Context(), obj.DRSURI, obj)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, obj.AccessMethods)
				return
			}
			require.NoError(t, err)
			require.Len(t, obj.AccessMethods, 1)
			require.Equal(t, download.URL, obj.AccessMethods[0].AccessURL.URL)
		})
	}
}
