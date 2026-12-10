package drslog

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedactText(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`authorization:[Bearer ya29.secret] accept:[json]`, `authorization:[[REDACTED]] accept:[json]`},
		{`{"access_token":"oauth-secret","expires_in":3600}`, `{"access_token":"[REDACTED]","expires_in":3600}`},
		{`{"accessToken":"partial-secret`, `{"accessToken":"[REDACTED]"`},
		{`{"access_key":"bucket-access","secret_key":"bucket-secret"}`, `{"access_key":"[REDACTED]","secret_key":"[REDACTED]"}`},
		{`{"private_key":"first\nsecond\"third","name":"fixture"}`, `{"private_key":"[REDACTED]","name":"fixture"}`},
		{`refresh_token=refresh-secret&client_secret=client-secret&userProject=billing`, `refresh_token=[REDACTED]&client_secret=[REDACTED]&userProject=billing`},
		{`https://user:password@host/object?X-Goog-Signature=signature-secret&X-Goog-Credential=account%2Fscope&part=1`, `https://[REDACTED]@host/object?X-Goog-Signature=[REDACTED]&X-Goog-Credential=[REDACTED]&part=1`},
		{`/object?X-Amz-Security-Token=aws-secret&X-Amz-Signature=aws-signature`, `/object?X-Amz-Security-Token=[REDACTED]&X-Amz-Signature=[REDACTED]`},
		{`failed with Bearer unkeyed-secret or Basic dXNlcjpwYXNz`, `failed with Bearer [REDACTED] or Basic [REDACTED]`},
		{`map[api_key:[first second] x-user-project:[billing]]`, `map[api_key:[[REDACTED]] x-user-project:[billing]]`},
		{`Access-Control-Allow-Headers:[Authorization,Content-Type]`, `Access-Control-Allow-Headers:[Authorization,Content-Type]`},
	} {
		if got := RedactText(tc.input); got != tc.want {
			t.Errorf("RedactText(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestLoggersRedactMessagesAttributesAndErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "git-drs.log")
	logger, err := NewLogger(path, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close() })
	logger.Info("authorization:[Bearer message-secret]", "api_key", "attribute-secret", "err", errors.New("refresh_token=error-secret"))
	InfoFile("file diagnostic", "client_secret", "file-secret", "x-user-project", "billing")
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"message-secret", "attribute-secret", "error-secret", "file-secret"} {
		if strings.Contains(string(contents), secret) {
			t.Errorf("log leaked %q", secret)
		}
	}
	if strings.Count(string(contents), redacted) != 4 || !strings.Contains(string(contents), "x-user-project=billing") {
		t.Fatalf("missing redaction markers or diagnostic fields: %s", contents)
	}
}

func TestHTTPRedactionPreservesCredentialsOnWire(t *testing.T) {
	t.Setenv("GIT_DRS_DEBUG_NO_REDACT", "")
	if err := os.Unsetenv("GIT_DRS_DEBUG_NO_REDACT"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DRS_DEBUG", "1")
	path := filepath.Join(t.TempDir(), "git-drs.log")
	if _, err := NewLogger(path, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close() })
	const requestBody = "refresh_token=request-refresh-secret&client_secret=request-client-secret&grant_type=refresh_token"
	const responseBody = `{"access_token":"response-oauth-secret","access_methods":[{"access_url":{"url":"https://storage.example/object?X-Goog-Signature=download-signature-secret&userProject=billing","headers":["Authorization: Bearer download-access-secret"]}}]}`
	headers := http.Header{"Content-Type": {"application/json"}, "Set-Cookie": {"session=response-cookie-secret"}, "X-Goog-Api-Key": {"response-api-secret"}}
	transport := DebugHTTPTransport(debugRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "Bearer request-access-secret" || req.Header.Get("Cookie") != "session=request-cookie-secret" || req.URL.Query().Get("api_key") != "request-query-secret" {
			t.Error("request credentials were changed")
		}
		body, err := io.ReadAll(req.Body)
		if err != nil || string(body) != requestBody {
			t.Errorf("request body changed: %q, %v", body, err)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader(responseBody)), Request: req}, nil
	}))
	req, err := http.NewRequest(http.MethodPost, "https://example.invalid/token?api_key=request-query-secret&userProject=billing", strings.NewReader(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer request-access-secret")
	req.Header.Set("Cookie", "session=request-cookie-secret")
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != responseBody || resp.Header.Get("Set-Cookie") != "session=response-cookie-secret" || req.Header.Get("Authorization") != "Bearer request-access-secret" {
		t.Fatal("logging changed request/response credentials")
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"request-query-secret", "request-access-secret", "request-cookie-secret", "request-refresh-secret", "request-client-secret", "response-oauth-secret", "download-signature-secret", "download-access-secret", "response-cookie-secret", "response-api-secret"} {
		if strings.Contains(string(contents), secret) {
			t.Errorf("HTTP log leaked %q", secret)
		}
	}
	if !strings.Contains(string(contents), "userProject=billing") || !strings.Contains(string(contents), redacted) {
		t.Fatalf("missing billing diagnostic or redaction marker: %s", contents)
	}
}

func TestHTTPHeaderRedactionOverride(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		unredacted  bool
	}{
		{"unset", "", false},
		{"empty", "", true},
		{"one", "1", true},
		{"zero", "0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_DRS_DEBUG", "1")
			t.Setenv("GIT_DRS_DEBUG_NO_REDACT", tc.value)
			if tc.name == "unset" {
				if err := os.Unsetenv("GIT_DRS_DEBUG_NO_REDACT"); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "git-drs.log")
			logger, err := NewLogger(path, false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = Close() })
			requestHeaders := http.Header{
				"authorization":  {"Bearer request-secret", "Basic second-secret"},
				":path":          {"/object?signature=header-signature-secret"},
				"X-User-Project": {"billing"},
			}
			responseHeaders := http.Header{"Set-Cookie": {"session=response-secret"}, "X-Api-Key": {"api-secret"}}
			logger.Info("request", "headers", requestHeaders, "body", `{"access_token":"body-secret"}`, "url", "https://example.test?signature=url-secret")
			InfoFile("response", "headers", responseHeaders)
			contents, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"request-secret", "second-secret", "header-signature-secret", "response-secret", "api-secret"} {
				if got := strings.Contains(string(contents), secret); got != tc.unredacted {
					t.Errorf("header %q unredacted = %v, want %v", secret, got, tc.unredacted)
				}
			}
			if strings.Contains(string(contents), "body-secret") || strings.Contains(string(contents), "url-secret") || !strings.Contains(string(contents), "billing") {
				t.Fatalf("override affected non-header diagnostics: %s", contents)
			}
			if requestHeaders["authorization"][0] != "Bearer request-secret" || requestHeaders["authorization"][1] != "Basic second-secret" || responseHeaders.Get("Set-Cookie") != "session=response-secret" {
				t.Fatal("logging changed the original headers")
			}
		})
	}
}
