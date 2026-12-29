package download

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/calypr/git-drs/pkg/drs/terra"
)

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
	r, err := terra.NewTerraHubWithClient(hub.URL, hub.Client(), nil)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "object")
	if err := TerraToCache(context.Background(), r, "drs://drs.anv0:v2_fixture", destination); err != nil {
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
			r, err := terra.NewTerraHubWithClient(server.URL, server.Client(), nil)
			if err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "object")
			err = TerraToCache(context.Background(), r, "drs://drs.anv0:v2_fixture", destination)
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
			access := terra.ResolvedAccess{URL: download.URL + target, Headers: []string{"X-Download-Token: fixture-token"}}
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
					https := terra.AccessMethod{Type: "https", AccessURL: &access}
					if tc.accessID {
						https = terra.AccessMethod{Type: "https", AccessID: "https-access"}
					}
					md5sum := "8d777f385d3dfec8815d20f7496026dc" // MD5 of "data"
					if tc.badDirectChecksum {
						md5sum = strings.Repeat("0", 32)
					}
					_ = json.NewEncoder(w).Encode(terra.ResolvedObject{ID: "v2_fixture", Size: 4, Checksums: []terra.Checksum{{Type: "md5", Checksum: md5sum}}, AccessMethods: []terra.AccessMethod{
						{Type: "gs", AccessID: "gcp-access", AccessURL: &terra.ResolvedAccess{URL: "gs://fixture-bucket/object"}},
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
			client := drs.Client()
			base := client.Transport
			client.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.Header.Set("Authorization", "Bearer fixture-drs-token")
				return base.RoundTrip(req)
			})
			fallback, err := terra.NewAnVILWithClient(drs.URL, client)
			if err != nil {
				t.Fatal(err)
			}
			r, err := terra.NewTerraHubWithClient(hub.URL, hub.Client(), fallback)
			if err != nil {
				t.Fatal(err)
			}
			// Metadata-only resolution must not trigger the download fallback.
			if _, err := r.GetObject(context.Background(), "drs://untrusted.example/v2_fixture"); err != nil || len(requests) != 0 {
				t.Fatalf("metadata resolution contacted fallback DRS: %v, %v", requests, err)
			}
			destination := filepath.Join(t.TempDir(), "object")
			err = TerraToCache(context.Background(), r, "drs://untrusted.example/v2_fixture", destination)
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
			fallback, err := terra.NewAnVILWithClient(drs.URL, drs.Client())
			if err != nil {
				t.Fatal(err)
			}
			r, err := terra.NewTerraHubWithClient(hub.URL, hub.Client(), fallback)
			if err != nil {
				t.Fatal(err)
			}
			err = TerraToCache(context.Background(), r, "drs://drs.anv0:v2_fixture", filepath.Join(t.TempDir(), "object"))
			if err == nil {
				t.Fatal("expected a download resolution failure")
			}
			if tc.hubStatus != http.StatusOK {
				if !errors.Is(err, terra.ErrUnauthorized) || requests != 0 {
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
