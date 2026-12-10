package resolver

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/calypr/git-drs/internal/drslog"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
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

func TestDownloadToCacheUsesAccessURLHeaders(t *testing.T) {
	t.Setenv("GOOGLE_PROJECT", "requester-billing-project")
	const body = "data"
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-user-project"); got != "" {
			t.Errorf("billing header leaked to download: %q", got)
		}
		if got := r.Header.Values("X-Provider-Token"); len(got) != 2 || got[0] != "first" || got[1] != "second:part" {
			t.Errorf("unexpected provider headers: %q", got)
			http.Error(w, "missing headers", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer download.Close()

	resolverServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ga4gh/drs/v1/objects/object-1":
			_, _ = w.Write([]byte(`{"id":"object-1","size":4,"access_methods":[{"type":"https","access_id":"a1"}]}`))
		case "/ga4gh/drs/v1/objects/object-1/access/a1":
			_, _ = fmt.Fprintf(w, `{"url":%q,"headers":["X-Provider-Token: first","X-Provider-Token: second:part"]}`, download.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	defer resolverServer.Close()

	r, err := NewAnVILWithClient(resolverServer.URL, resolverServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "cache", "object-1")
	if err := DownloadToCache(context.Background(), r, "drs://example.org/object-1", destination); err != nil {
		t.Fatalf("DownloadToCache returned error: %v", err)
	}
}

func TestDownloadToCacheUsesInlineAccessURL(t *testing.T) {
	const body = "data"
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Inline-Token"); got != "inline-secret" {
			t.Errorf("unexpected inline access header: %q", got)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer download.Close()

	resolverServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ga4gh/drs/v1/objects/object-1" {
			t.Errorf("inline access URL should not require an access endpoint request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":"object-1","size":4,"access_methods":[{"type":"s3","access_id":"requires-resolution","access_url":{"url":"s3://bucket/object"}},{"type":"https","access_url":{"url":%q,"headers":["X-Inline-Token: inline-secret"]}}]}`, download.URL)
	}))
	defer resolverServer.Close()

	r, err := NewAnVILWithClient(resolverServer.URL, resolverServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "cache", "object-1")
	if err := DownloadToCache(context.Background(), r, "drs://example.org/object-1", destination); err != nil {
		t.Fatalf("DownloadToCache returned error: %v", err)
	}
}

func TestDownloadToCacheSelectsUsableAccessMethodAfterFirst(t *testing.T) {
	const body = "data"
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer download.Close()

	resolverServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ga4gh/drs/v1/objects/object-1":
			_, _ = w.Write([]byte(`{"id":"object-1","size":4,"access_methods":[{"type":"gs","access_url":{"url":"gs://anvil-bucket/object-1"}},{"type":"https","access_id":"a2"}]}`))
		case "/ga4gh/drs/v1/objects/object-1/access/a2":
			_, _ = fmt.Fprintf(w, `{"url":%q}`, download.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	defer resolverServer.Close()

	r, err := NewAnVILWithClient(resolverServer.URL, resolverServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "cache", "object-1")
	if err := DownloadToCache(context.Background(), r, "drs://example.org/object-1", destination); err != nil {
		t.Fatalf("DownloadToCache returned error: %v", err)
	}
}

func TestDownloadToCacheRejectsNonHTTPAccessURLFromHTTPSMethod(t *testing.T) {
	r := &staticResolver{object: &ResolvedObject{
		Size: 4,
		AccessMethods: []AccessMethod{{
			Type:      "https",
			AccessURL: &ResolvedAccess{URL: "gs://anvil-bucket/object-1"},
		}},
	}}
	err := DownloadToCache(context.Background(), r, "drs://example.org/object-1", filepath.Join(t.TempDir(), "cache", "object-1"))
	if err == nil || !strings.Contains(err.Error(), "no supported HTTP(S) access method") {
		t.Fatalf("expected unsupported access method error, got %v", err)
	}
	if !strings.Contains(err.Error(), `access_methods=[{type="https" access_id="" url_scheme="gs"}]`) {
		t.Fatalf("expected advertised type and actual URL scheme, got %v", err)
	}
}

func TestDownloadToCacheReportsAllMethodsAndAccessFailures(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/access/") {
			http.Error(w, "private upstream error body", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"id":"object-1","size":4,"access_methods":[{"type":"gs","access_id":"gcp-region","access_url":{"url":"gs://private-bucket/object?token=secret","headers":["Authorization: Bearer secret"]}},{"type":"https","access_id":"https-access"}]}`))
	}))
	defer server.Close()
	r, err := NewAnVILWithClient(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	err = DownloadToCache(context.Background(), r, "drs://example.org/object-1", filepath.Join(t.TempDir(), "object"))
	if err == nil {
		t.Fatal("expected an error when all access methods fail")
	}
	for _, want := range []string{
		`{type="gs" access_id="gcp-region" url_scheme="gs"}`,
		`{type="https" access_id="https-access" url_scheme=""}`,
		`access_id="https-access": AnVIL resolver returned HTTP 400`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q: %v", want, err)
		}
	}
	for _, secret := range []string{"secret", "private-bucket", "private upstream"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error leaked %q: %v", secret, err)
		}
	}
}

func TestDownloadToCacheAcceptsHTTPAccessWithOmittedMethodType(t *testing.T) {
	const body = "data"
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer download.Close()

	r := &staticResolver{
		object: &ResolvedObject{
			Size:          int64(len(body)),
			AccessMethods: []AccessMethod{{AccessID: "access-1"}},
		},
		access: &ResolvedAccess{URL: download.URL},
	}
	destination := filepath.Join(t.TempDir(), "cache", "object-1")
	if err := DownloadToCache(context.Background(), r, "drs://example.org/object-1", destination); err != nil {
		t.Fatalf("DownloadToCache returned error: %v", err)
	}
}

func TestDownloadToCacheSkipsNativeCloudMethodsAndLogs(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "drs.loglevel")
	t.Setenv("GIT_CONFIG_VALUE_0", "info")
	logPath := filepath.Join(t.TempDir(), "git-drs.log")
	if _, err := drslog.NewLogger(logPath, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drslog.Close() })
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("data"))
	}))
	defer download.Close()
	for _, tc := range []struct{ name, methodType, rawURL, scheme string }{
		{"gs URL", "gs", "gs://private-bucket/object?token=secret", "gs"},
		{"s3 URL", "s3", "s3://private-bucket/object?token=secret", "s3"},
		{"actual scheme overrides type", "https", "S3://private-bucket/object", "s3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := AccessMethod{Type: tc.methodType}
			if tc.rawURL != "" {
				cloud.AccessURL = &ResolvedAccess{URL: tc.rawURL}
			}
			r := &staticResolver{object: &ResolvedObject{Size: 4, AccessMethods: []AccessMethod{
				cloud,
				{Type: "https", AccessID: "http-access"},
			}}, access: &ResolvedAccess{URL: download.URL}}
			destination := filepath.Join(t.TempDir(), "object")
			if err := DownloadToCache(context.Background(), r, "drs://example.org/object-1", destination); err != nil {
				t.Fatal(err)
			}
			if r.accessCalls != 1 {
				t.Fatalf("HTTP fallback access calls = %d, want 1", r.accessCalls)
			}
			if got, err := os.ReadFile(destination); err != nil || string(got) != "data" {
				t.Fatalf("HTTPS download changed: %q, %v", got, err)
			}
			contents, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{`msg="Skipping unsupported access method"`, "oid=drs://example.org/object-1", "url_scheme=" + tc.scheme, "native cloud downloads are not supported"} {
				if !strings.Contains(string(contents), want) {
					t.Errorf("skip log missing %q", want)
				}
			}
			if strings.Contains(string(contents), "secret") || strings.Contains(string(contents), "private-bucket") {
				t.Fatal("skip log leaked an access URL")
			}
		})
	}
}

type staticResolver struct {
	object      *ResolvedObject
	access      *ResolvedAccess
	accessCalls int
}

func TestDownloadToCacheResolvesCloudAccessIDsToHTTP(t *testing.T) {
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Grant") != "fixture" {
			t.Error("resolved download header was lost")
		}
		_, _ = w.Write([]byte("data"))
	}))
	defer download.Close()
	for _, scheme := range []string{"gs", "s3"} {
		for _, inline := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/inline=%t", scheme, inline), func(t *testing.T) {
				method := AccessMethod{Type: scheme, AccessID: "cloud-access"}
				if inline {
					method.AccessURL = &ResolvedAccess{URL: scheme + "://bucket/object"}
				}
				r := &staticResolver{
					object: &ResolvedObject{Size: 4, AccessMethods: []AccessMethod{method}},
					access: &ResolvedAccess{URL: download.URL, Headers: []string{"X-Grant: fixture"}},
				}
				destination := filepath.Join(t.TempDir(), "object")
				if err := DownloadToCache(t.Context(), r, "drs://example.org/object-1", destination); err != nil {
					t.Fatal(err)
				}
				if got, err := os.ReadFile(destination); err != nil || string(got) != "data" || r.accessCalls != 1 {
					t.Fatalf("cloud download = %q, error=%v, access calls=%d", got, err, r.accessCalls)
				}
			})
		}
	}
}

func TestTerraDRSResolvesSignedURLAndDownloadsBytes(t *testing.T) {
	if os.Getenv("GIT_DRS_TERRA_DOWNLOAD_INTEGRATION") == "" {
		t.Skip("set GIT_DRS_TERRA_DOWNLOAD_INTEGRATION=1 to download the real Terra object")
	}
	const drsURI = "drs://data.terra.bio/v2_0000dfbe-1084-3747-bcd1-ce5aab9dac45"
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	creds, err := google.FindDefaultCredentials(ctx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: stdoutDRSTransport{base: &oauth2.Transport{Base: http.DefaultTransport, Source: creds.TokenSource}}}
	r, err := NewAnVILWithClient("https://data.terra.bio", client)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := r.GetObject(ctx, drsURI)
	if err != nil {
		t.Fatalf("get Terra DRS object: %v", err)
	}
	if obj.ID != "v2_0000dfbe-1084-3747-bcd1-ce5aab9dac45" || obj.Size != 1370729 || len(obj.AccessMethods) == 0 {
		t.Fatalf("unexpected Terra object: id=%q size=%d access methods=%d", obj.ID, obj.Size, len(obj.AccessMethods))
	}
	var signedAccess *ResolvedAccess
	for _, method := range obj.AccessMethods {
		if method.Type != "gs" || method.AccessID == "" {
			continue
		}
		access, resolveErr := r.GetAccess(ctx, drsURI, method.AccessID)
		if resolveErr == nil && isHTTPAccessURL(access.URL) {
			signedAccess = access
			break
		}
	}
	if signedAccess == nil {
		t.Fatal("Terra returned no signed HTTP(S) URL for its gs access method")
	}
	loggedURL := signedAccess.URL
	loggedHeaders := signedAccess.Headers
	if _, raw := os.LookupEnv("GIT_DRS_DEBUG_NO_REDACT"); !raw {
		loggedURL = redactTestURL(loggedURL)
		loggedHeaders = redactTestHeaderLines(loggedHeaders)
	}
	fmt.Fprintf(os.Stdout, "Terra signed URL: %s headers=%v\n", loggedURL, loggedHeaders)
	destination := filepath.Join(t.TempDir(), "NA18497.final.cram.crai")
	storageClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err == nil && resp.StatusCode == http.StatusForbidden {
			// The downloader closes the 403 body without reading it.
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
			if len(data) > 0 {
				_, raw := os.LookupEnv("GIT_DRS_DEBUG_NO_REDACT")
				t.Logf("Storage HTTP 403 response: %q", terraStorageErrorText(data, raw))
			}
			if readErr != nil {
				t.Log("Error reading the storage response body")
			}
		}
		return resp, err
	})}
	if err := downloadResolvedToCache(ctx, storageClient, obj, signedAccess, destination); err != nil {
		t.Fatalf("download through Terra signed URL: %v", err)
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(got)) != obj.Size {
		t.Fatalf("download size = %d, want %d", len(got), obj.Size)
	}
	for _, checksum := range obj.Checksums {
		switch strings.ToLower(checksum.Type) {
		case "md5":
			sum := md5.Sum(got)
			if hex.EncodeToString(sum[:]) != strings.ToLower(checksum.Checksum) {
				t.Fatalf("MD5 mismatch")
			}
		case "crc32c":
			sum := crc32.Checksum(got, crc32.MakeTable(crc32.Castagnoli))
			if fmt.Sprintf("%08x", sum) != strings.ToLower(checksum.Checksum) {
				t.Fatalf("CRC32C mismatch")
			}
		}
	}
}

type stdoutDRSTransport struct{ base http.RoundTripper }

func (t stdoutDRSTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	_, noRedact := os.LookupEnv("GIT_DRS_DEBUG_NO_REDACT")
	var requestBody []byte
	if req.Body != nil {
		requestBody, _ = io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(requestBody))
	}
	requestURL, requestHeaders := req.URL.String(), req.Header
	if !noRedact {
		requestURL = redactTestURL(requestURL)
		requestHeaders = redactTestHeaders(requestHeaders)
	}
	fmt.Fprintf(os.Stdout, "HTTP request: %s %s headers=%v", req.Method, requestURL, requestHeaders)
	if isDRSAPIURL(req.URL) && strings.Contains(strings.ToLower(req.Header.Get("Content-Type")), "json") {
		if noRedact {
			fmt.Fprintf(os.Stdout, " body=%s", requestBody)
		} else {
			fmt.Fprintf(os.Stdout, " body=%s", redactTestJSON(requestBody))
		}
	}
	fmt.Fprintln(os.Stdout)
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		fmt.Fprintf(os.Stdout, "HTTP request error: %v\n", err)
		return nil, err
	}
	responseHeaders := resp.Header
	if !noRedact {
		responseHeaders = redactTestHeaders(responseHeaders)
	}
	fmt.Fprintf(os.Stdout, "HTTP response: %s status=%s headers=%v", requestURL, resp.Status, responseHeaders)
	if isDRSAPIURL(req.URL) {
		if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType == "application/json" {
			data, readErr := io.ReadAll(resp.Body)
			if readErr == nil {
				if noRedact {
					fmt.Fprintf(os.Stdout, " body=%s", data)
				} else {
					fmt.Fprintf(os.Stdout, " body=%s", redactTestJSON(data))
				}
				resp.Body = io.NopCloser(bytes.NewReader(data))
			}
		}
	}
	fmt.Fprintln(os.Stdout)
	return resp, nil
}

func terraStorageErrorText(data []byte, raw bool) string {
	message := strings.TrimSpace(string(data))
	if raw {
		return message
	}
	if strings.HasPrefix(message, "<") {
		// GCS can also echo the canonical signed request in separate XML fields.
		var failure struct{ Code, Message, Details string }
		if err := xml.Unmarshal(data, &failure); err != nil {
			return "[unparsed XML error body]"
		}
		message = strings.TrimSpace(strings.Join([]string{failure.Code, failure.Message, failure.Details}, " "))
	} else if json.Valid(data) {
		message = redactTestJSON(data)
	}
	return drslog.RedactText(message)
}

func TestTerraStorageErrorText(t *testing.T) {
	for _, body := range []string{
		`<Error><Code>AccessDenied</Code><Message>Permission denied</Message><Details>Missing storage.objects.get</Details><CanonicalRequest>fixture-secret</CanonicalRequest></Error>`,
		`{"error":{"message":"Permission denied: Bearer fixture-secret"}}`,
		"Permission denied: X-Goog-Signature=fixture-secret",
	} {
		got := terraStorageErrorText([]byte(body), false)
		if !strings.Contains(got, "Permission denied") || strings.Contains(got, "fixture-secret") {
			t.Errorf("unexpected diagnostic: %s", got)
		}
		if strings.HasPrefix(body, "<") && !strings.Contains(got, "Missing storage.objects.get") {
			t.Errorf("missing GCS error details: %s", got)
		}
	}
}

func redactTestURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[REDACTED URL]"
	}
	if u.RawQuery != "" {
		u.RawQuery = "[REDACTED]"
	}
	return u.String()
}

func redactTestHeaders(headers http.Header) http.Header {
	copy := headers.Clone()
	for key := range copy {
		if strings.Contains(strings.ToLower(key), "authorization") || strings.Contains(strings.ToLower(key), "cookie") || strings.Contains(strings.ToLower(key), "token") {
			copy[key] = []string{"[REDACTED]"}
		}
	}
	return copy
}

func redactTestHeaderLines(headers []string) []string {
	redacted := append([]string(nil), headers...)
	for i, header := range redacted {
		redacted[i] = redactTestHeaderLine(header)
	}
	return redacted
}

func redactTestHeaderLine(header string) string {
	key, _, _ := strings.Cut(header, ":")
	if strings.Contains(strings.ToLower(key), "authorization") || strings.Contains(strings.ToLower(key), "token") || strings.Contains(strings.ToLower(key), "cookie") || strings.Contains(strings.ToLower(key), "secret") {
		return key + ": [REDACTED]"
	}
	return header
}

func redactTestJSON(data []byte) string {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return "[non-JSON body omitted]"
	}
	redactTestJSONValue(value)
	clean, err := json.Marshal(value)
	if err != nil {
		return "[JSON body omitted]"
	}
	return string(clean)
}

func redactTestJSONValue(value any) {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			lower := strings.ToLower(key)
			if lines, ok := child.([]any); ok && lower == "headers" {
				for i, entry := range lines {
					if line, ok := entry.(string); ok {
						lines[i] = redactTestHeaderLine(line)
					}
				}
			}
			if strings.Contains(lower, "authorization") || strings.Contains(lower, "token") || strings.Contains(lower, "secret") || strings.Contains(lower, "signature") || lower == "url" && strings.Contains(fmt.Sprint(child), "?") {
				if lower == "url" {
					value[key] = redactTestURL(fmt.Sprint(child))
				} else {
					value[key] = "[REDACTED]"
				}
			} else {
				redactTestJSONValue(child)
			}
		}
	case []any:
		for _, child := range value {
			redactTestJSONValue(child)
		}
	}
}

func isDRSAPIURL(u *url.URL) bool { return u.Host == "data.terra.bio" }

func formatTestHeaders(headers http.Header) string {
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var result strings.Builder
	result.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			result.WriteString(", ")
		}
		fmt.Fprintf(&result, "%s:%q", key, headers.Values(key))
	}
	result.WriteByte('}')
	return result.String()
}

func (r *staticResolver) GetObject(context.Context, string) (*ResolvedObject, error) {
	return r.object, nil
}

func (r *staticResolver) GetAccess(context.Context, string, string) (*ResolvedAccess, error) {
	r.accessCalls++
	if r.access != nil {
		return r.access, nil
	}
	return nil, errors.New("unexpected GetAccess call")
}

func TestDownloadToCacheValidatesSHA256BeforePromotion(t *testing.T) {
	const body = "data"
	correctSum := sha256.Sum256([]byte(body))
	incorrectSum := sha256.Sum256([]byte("oops")) // Same length as body.

	for _, test := range []struct {
		name        string
		checksum    string
		wantErr     bool
		wantContent string
	}{
		{name: "matching", checksum: hex.EncodeToString(correctSum[:]), wantContent: body},
		{name: "mismatching same-size payload", checksum: hex.EncodeToString(incorrectSum[:]), wantErr: true, wantContent: "previous"},
	} {
		t.Run(test.name, func(t *testing.T) {
			download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer download.Close()

			resolverServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/ga4gh/drs/v1/objects/object-1" {
					http.NotFound(w, r)
					return
				}
				_, _ = fmt.Fprintf(w, `{"id":"object-1","size":4,"checksums":[{"type":"sha256","checksum":%q}],"access_methods":[{"type":"https","access_url":{"url":%q}}]}`, test.checksum, download.URL)
			}))
			defer resolverServer.Close()

			r, err := NewAnVILWithClient(resolverServer.URL, resolverServer.Client())
			if err != nil {
				t.Fatal(err)
			}
			cacheDir := filepath.Join(t.TempDir(), "cache")
			if err := os.MkdirAll(cacheDir, 0o755); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(cacheDir, "object-1")
			if err := os.WriteFile(destination, []byte("previous"), 0o644); err != nil {
				t.Fatal(err)
			}

			err = DownloadToCache(context.Background(), r, "drs://example.org/object-1", destination)
			if test.wantErr && (err == nil || !strings.Contains(err.Error(), "checksum mismatch")) {
				t.Fatalf("expected checksum mismatch, got %v", err)
			}
			if !test.wantErr && err != nil {
				t.Fatalf("DownloadToCache returned error: %v", err)
			}
			content, readErr := os.ReadFile(destination)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(content) != test.wantContent {
				t.Fatalf("cached content = %q, want %q", content, test.wantContent)
			}
			if temporary, globErr := filepath.Glob(filepath.Join(cacheDir, ".git-drs-download-*")); globErr != nil || len(temporary) != 0 {
				t.Fatalf("temporary downloads remain after validation: %v (glob error: %v)", temporary, globErr)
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
	r, _ := NewAnVILWithClient(server.URL, server.Client())
	_, err := r.GetObject(context.Background(), "drs://example.org/object")
	if !errors.Is(err, ErrUnauthorized) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected redacted authorization error, got %v", err)
	}
}

func TestRedactTerraAccessHeaderLines(t *testing.T) {
	got := redactTestJSON([]byte(`{"access_url":{"headers":["Authorization: Bearer fixture-private","x-provider-token: fixture-token","Accept: application/octet-stream"]}}`))
	if strings.Contains(got, "fixture-") || !strings.Contains(got, "Authorization: [REDACTED]") || !strings.Contains(got, "Accept: application/octet-stream") {
		t.Errorf("unexpected redacted header array: %s", got)
	}
}

func TestTerraHubRedirectPolicy(t *testing.T) {
	hub, err := NewTerraHubWithClient("https://hub.example", &http.Client{})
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
