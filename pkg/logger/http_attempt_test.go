package logger

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sycommon "github.com/calypr/syfon/client/common"
)

func TestHTTPAttemptsPersistFailuresWithoutFullTracing(t *testing.T) {
	t.Setenv("GIT_DRS_DEBUG", "")
	if err := os.Unsetenv("GIT_DRS_DEBUG"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "drs.loglevel")
	t.Setenv("GIT_CONFIG_VALUE_0", "error")
	path := filepath.Join(t.TempDir(), "git-drs.log")
	if _, err := NewLogger(path, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close() })

	client := &http.Client{Transport: debugRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/object":
			if req.URL.Query().Get("private-key") != "secret-url-value" {
				t.Fatal("request query changed in transit")
			}
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{
				"X-Amz-Request-Id": {"storage-request"}, "Retry-After": {"5"},
				"Set-Cookie": {"private-cookie"},
			}, Body: io.NopCloser(strings.NewReader("private-response-body")), Request: req}, nil
		case "/timeout":
			httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
			return nil, os.ErrDeadlineExceeded
		default:
			return &http.Response{StatusCode: http.StatusOK, Body: brokenHTTPBody{}, Request: req}, nil
		}
	})}
	ObserveHTTPClient(client)
	ctx := sycommon.WithOid(WithHTTPLogger(t.Context(), RepositoryLogger(nil).With("remote", "test")), "test-oid")
	request, err := http.NewRequestWithContext(ctx, http.MethodPut,
		"https://example.test/object?partNumber=3&private-key=secret-url-value", strings.NewReader("private-request-body"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer private-token")
	response, err := client.Do(request)
	if err != nil || response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("HTTP result changed: %v, %v", response, err)
	}
	_ = response.Body.Close()
	if _, err := client.Get("https://example.test/timeout"); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("timeout changed: %v", err)
	}
	response, err = client.Get("https://example.test/truncated")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(response.Body); err != io.ErrUnexpectedEOF {
		t.Fatalf("body read error changed: %v", err)
	}
	_ = response.Body.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	trace := string(data)
	for _, want := range []string{
		`msg="HTTP attempt failed"`, "http_attempt_id=", "url=https://example.test/object",
		"oid=test-oid", "remote=test", "part_number=3", "status=503", "s3_request_id=storage-request", "retry_after=5",
		`phase="wait for response headers"`, "timeout=true", "level=ERROR",
		`msg="HTTP response body failed"`, "status=200", "unexpected EOF", "elapsed=",
	} {
		if !strings.Contains(trace, want) {
			t.Errorf("missing %q in repository log:\n%s", want, trace)
		}
	}
	for _, secret := range []string{"secret-url-value", "private-token", "private-request-body", "private-response-body", "private-cookie"} {
		if strings.Contains(trace, secret) {
			t.Errorf("repository log contains %q", secret)
		}
	}
}

type brokenHTTPBody struct{}

func (brokenHTTPBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (brokenHTTPBody) Close() error             { return nil }
