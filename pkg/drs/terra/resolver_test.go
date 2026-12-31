package terra

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestAnVILTrustedEndpointRequiresHTTPS(t *testing.T) {
	if _, err := trustedEndpoint("http://resolver.example"); err == nil {
		t.Fatal("HTTP resolver accepted for ADC bearer token requests")
	}
	if _, err := trustedEndpoint("https://resolver.example"); err != nil {
		t.Fatalf("HTTPS resolver rejected: %v", err)
	}
}

func TestAnVILResolverContract(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ga4gh/drs/v1/objects/object-1":
			_, _ = w.Write([]byte(`{"id":"object-1","size":4,"checksums":[{"type":"sha256","checksum":"abcd"}],"access_methods":[{"type":"https","access_id":"a1"}]}`))
		case "/ga4gh/drs/v1/objects/object-1/access/a1":
			_, _ = w.Write([]byte(`{"url":"https://storage.example/signed"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	r, err := NewAnVILWithClient(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := r.GetObject(context.Background(), "DRS://AUTHORITY.EXAMPLE/object-1")
	if err != nil {
		t.Fatal(err)
	}
	if obj.DRSURI != "drs://authority.example/object-1" || obj.Size != 4 || obj.AccessMethods[0].AccessID != "a1" {
		t.Fatalf("unexpected object: %+v", obj)
	}
	access, err := r.GetAccess(context.Background(), obj.DRSURI, "a1")
	if err != nil || access.URL != "https://storage.example/signed" {
		t.Fatalf("unexpected access result: %+v, %v", access, err)
	}
}

func TestAnVILObjectAndAccessBillingProject(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"unset", "", ""},
		{"empty", "", ""},
		{"whitespace", " \t\n", ""},
		{"trimmed", " requester-billing-project \n", "requester-billing-project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_PROJECT", "initial-project")
			requests := 0
			client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				body := `{"id":"object-1"}`
				if strings.HasSuffix(req.URL.Path, "/access/a1") {
					body = `{"url":"https://storage.example/signed"}`
				}
				if got := req.Header.Get("x-user-project"); got != tc.want {
					t.Errorf("%s x-user-project = %q, want %q", req.URL.Path, got, tc.want)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}, nil
			})}
			r, err := NewAnVILWithClient("https://resolver.example", client)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("GOOGLE_PROJECT", tc.value)
			if tc.name == "unset" {
				if err := os.Unsetenv("GOOGLE_PROJECT"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.GetObject(t.Context(), "drs://example.org/object-1"); err != nil {
				t.Fatal(err)
			}
			if _, err := r.GetAccess(t.Context(), "drs://example.org/object-1", "a1"); err != nil {
				t.Fatal(err)
			}
			if requests != 2 {
				t.Errorf("requests = %d, want 2", requests)
			}
		})
	}
}

func TestAnVILResolverAcceptsCompactDRSURI(t *testing.T) {
	const compactURI = "drs://drs.anv0:v2_e68887be-c583-375a-a773-48771192c8fa"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ga4gh/drs/v1/objects/v2_e68887be-c583-375a-a773-48771192c8fa" {
			t.Fatalf("unexpected resolver path: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"id":"v2_e68887be-c583-375a-a773-48771192c8fa","size":42}`))
	}))
	defer server.Close()

	r, err := NewAnVILWithClient(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := r.GetObject(context.Background(), compactURI)
	if err != nil {
		t.Fatalf("compact DRS URI should be valid: %v", err)
	}
	if obj.DRSURI != compactURI || obj.ID != "v2_e68887be-c583-375a-a773-48771192c8fa" {
		t.Fatalf("unexpected object: %+v", obj)
	}
}

func TestAnVILResolverRedactsErrorBodiesAndClassifiesAuthorization(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Bearer secret signed=https://secret", http.StatusForbidden)
	}))
	defer server.Close()
	r, err := NewAnVILWithClient(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.GetObject(context.Background(), "drs://example.org/object")
	if !errors.Is(err, ErrUnauthorized) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected redacted authorization error, got %v", err)
	}
}

func TestTerraHubRedirectPolicy(t *testing.T) {
	hub, err := NewTerraHubWithClient("https://hub.example", &http.Client{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		target  string
		allowed bool
	}{
		{"https://hub.example/next", true}, {"https://HUB.example:443/next", true},
		{"http://hub.example/next", false}, {"https://hub.example:444/next", false}, {"https://storage.example/next", false},
	} {
		req, err := http.NewRequest(http.MethodGet, tc.target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := hub.client.CheckRedirect(req, nil); (err == nil) != tc.allowed {
			t.Errorf("redirect to %s: err=%v, allowed=%t", tc.target, err, tc.allowed)
		}
	}
}
