package drslog

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	syclient "github.com/calypr/syfon/client"
	"golang.org/x/oauth2"
)

func TestDebugHTTPTransportDisabled(t *testing.T) {
	t.Setenv("GIT_DRS_DEBUG_NO_REDACT", "1")
	t.Setenv("GIT_DRS_DEBUG", "")
	if err := os.Unsetenv("GIT_DRS_DEBUG"); err != nil {
		t.Fatal(err)
	}
	if got := DebugHTTPTransport(http.DefaultTransport); got != http.DefaultTransport {
		t.Fatal("unset GIT_DRS_DEBUG must preserve the transport")
	}
	if got := DebugHTTPTransport(nil); got != nil {
		t.Fatal("unset GIT_DRS_DEBUG must preserve a nil transport")
	}
}

func TestDebugHTTPLogsRedactedURLsAndHeadersOnlyToFile(t *testing.T) {
	t.Setenv("GIT_DRS_DEBUG_NO_REDACT", "")
	if err := os.Unsetenv("GIT_DRS_DEBUG_NO_REDACT"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, value string
		http2       bool
	}{
		{name: "empty", value: ""},
		{name: "HTTP1", value: "1"},
		{name: "HTTP2", value: "1", http2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_DRS_DEBUG", tc.value)
			logPath := filepath.Join(t.TempDir(), "git-drs.log")
			if err := os.WriteFile(logPath, nil, 0644); err != nil {
				t.Fatal(err)
			}
			stderrPath := filepath.Join(t.TempDir(), "stderr.log")
			stderr, err := os.Create(stderrPath)
			if err != nil {
				t.Fatal(err)
			}
			originalStderr := os.Stderr
			os.Stderr = stderr
			t.Cleanup(func() {
				os.Stderr = originalStderr
				stderr.Close()
			})
			if _, err := NewLogger(logPath, true); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = Close() })
			info, err := os.Stat(logPath)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("debug log must be private: %v, %v", info, err)
			}

			const requestBody = "request-body-to-log\nsecond-request-line"
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != requestBody {
					t.Errorf("request body on %s = %q, %v", r.URL.Path, body, err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if tc.http2 && r.ProtoMajor != 2 {
					t.Errorf("expected HTTP/2, got %s", r.Proto)
				}
				if r.Header.Get("Authorization") != "Bearer debug-token" {
					t.Errorf("missing authentication: %v", r.Header)
				}
				if r.URL.Path == "/redirect" {
					http.Redirect(w, r, "/data?signature=raw%2Btoken&part=1", http.StatusTemporaryRedirect)
					return
				}
				w.Header().Add("X-Reply", "reply-first")
				w.Header().Add("X-Reply", "reply-second")
				_, _ = io.WriteString(w, "response-body-to-log\nsecond-response-line")
			}))
			server.EnableHTTP2 = tc.http2
			server.StartTLS()
			defer server.Close()
			client := &http.Client{Transport: DebugHTTPTransport(&oauth2.Transport{
				Base:   server.Client().Transport,
				Source: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "debug-token"}),
			})}
			request, err := http.NewRequest(http.MethodPost, server.URL+"/redirect", strings.NewReader(requestBody))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Add("X-Multiple", "request-first")
			request.Header.Add("X-Multiple", "request-second")
			request.Header.Set("Cookie", "debug-cookie=secret")
			traceCalled := false
			request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
				WroteHeaders: func() { traceCalled = true },
			}))
			resp, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || string(body) != "response-body-to-log\nsecond-response-line" {
				t.Fatalf("response body changed: %q, %v", body, err)
			}
			if !traceCalled {
				t.Fatal("existing HTTP trace was not preserved")
			}
			if request.Header.Get("Authorization") != "" {
				t.Fatal("logging mutated the original request")
			}
			if err := Close(); err != nil {
				t.Fatal(err)
			}
			contents, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			log := string(contents)
			if got := strings.Count(log, `msg="HTTP request"`); got != 2 {
				t.Errorf("expected one request line per redirect hop, got %d: %s", got, log)
			}
			if got := strings.Count(log, `msg="HTTP response"`); got != 2 {
				t.Errorf("expected one response line per redirect hop, got %d: %s", got, log)
			}
			if got := len(strings.Split(strings.TrimSpace(log), "\n")); got != 4 {
				t.Errorf("body newlines must stay escaped within four log lines, got %d: %s", got, log)
			}
			if strings.Contains(log, `msg="HTTP request header"`) {
				t.Error("individual header log lines remain")
			}
			for _, line := range strings.Split(log, "\n") {
				if !strings.Contains(line, `msg="HTTP request"`) {
					continue
				}
				for _, want := range []string{
					"authorization:[[REDACTED]]", "cookie:[[REDACTED]]", "request-first", "request-second",
					"content-length:[", "accept-encoding:[gzip]", "user-agent:[",
					`body="request-body-to-log\nsecond-request-line"`, "body_truncated=false",
				} {
					if !strings.Contains(strings.ToLower(line), strings.ToLower(want)) {
						t.Errorf("request line missing %q: %s", want, line)
					}
				}
				if tc.http2 {
					for _, want := range []string{":authority:[", ":method:[POST]", ":path:[", ":scheme:[https]"} {
						if !strings.Contains(line, want) {
							t.Errorf("request line missing HTTP/2 pseudo-header %q: %s", want, line)
						}
					}
				} else if !strings.Contains(line, "Host:[") {
					t.Errorf("request line missing Host: %s", line)
				}
			}
			for _, want := range []string{
				server.URL + "/redirect", server.URL + "/data?signature=[REDACTED]&part=1",
				"request-first", "request-second", "reply-first", "reply-second",
				"status=307", "status=200",
				`body="response-body-to-log\nsecond-response-line"`,
			} {
				if !strings.Contains(log, want) {
					t.Errorf("HTTP log missing %q: %s", want, log)
				}
			}
			for _, secret := range []string{"debug-token", "debug-cookie=secret", "raw%2Btoken"} {
				if strings.Contains(log, secret) {
					t.Errorf("HTTP log leaked %q", secret)
				}
			}
			contents, err = os.ReadFile(stderrPath)
			if err != nil || len(contents) != 0 {
				t.Fatalf("HTTP diagnostics reached stderr: %s, %v", contents, err)
			}
		})
	}
}

func TestDebugHTTPLoggingIgnoresConfiguredLogLevel(t *testing.T) {
	t.Setenv("GIT_DRS_DEBUG", "1")
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"init", "-q"}, {"config", "drs.loglevel", "error"}} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	if _, err := NewLogger("", false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close() })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := &http.Client{}
	DebugHTTPClient(client)
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if err := Close(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(".git", "drs", "git-drs.log"))
	if err != nil || !strings.Contains(string(contents), server.URL) {
		t.Fatalf("HTTP debug was suppressed by drs.loglevel: %s, %v", contents, err)
	}
}

func TestDebugHTTPBodyLimitPreservesFullTransfers(t *testing.T) {
	for _, tc := range []struct {
		contentType string
		limit       int
	}{
		{"application/json", 64 << 10},
		{"application/octet-stream", 32},
		{"Application/Octet-Stream; charset=binary", 32},
	} {
		t.Run(tc.contentType, func(t *testing.T) {
			t.Setenv("GIT_DRS_DEBUG", "1")
			logPath := filepath.Join(t.TempDir(), "git-drs.log")
			if _, err := NewLogger(logPath, false); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = Close() })
			requestPrefix := strings.Repeat("a", debugHTTPBodyLimit)
			responsePrefix := strings.Repeat("b", tc.limit)
			requestPayload := requestPrefix + "request-tail-not-logged"
			responsePayload := responsePrefix + "response-tail-not-logged"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != requestPayload {
					t.Errorf("request body changed: read %d bytes, error %v", len(body), err)
				}
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, responsePayload)
			}))
			defer server.Close()
			client := &http.Client{Transport: DebugHTTPTransport(server.Client().Transport)}
			resp, err := client.Post(server.URL, "application/octet-stream", strings.NewReader(requestPayload))
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || string(body) != responsePayload {
				t.Fatalf("response body changed: read %d bytes, error %v", len(body), err)
			}
			contents, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			log := string(contents)
			if strings.Count(log, "body_truncated=true") != 2 || !strings.Contains(log, requestPrefix) || !strings.Contains(log, responsePrefix) {
				t.Fatal("expected the bounded preview and truncation marker for each body")
			}
			if strings.Contains(log, "tail-not-logged") || strings.Count(log, "\n") != 2 {
				t.Fatal("body logging exceeded the size or single-line limit")
			}
		})
	}
}

func TestDebugHTTPBodyPreservesStreamingAndErrors(t *testing.T) {
	for _, readAll := range []bool{false, true} {
		t.Run(map[bool]string{false: "early close", true: "read error"}[readAll], func(t *testing.T) {
			t.Setenv("GIT_DRS_DEBUG", "1")
			logPath := filepath.Join(t.TempDir(), "git-drs.log")
			if _, err := NewLogger(logPath, false); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = Close() })
			readErr := errors.New("body read failed")
			closeErr := errors.New("body close failed")
			payload := "response\x00\xff\nremaining-data"
			body := &debugTestBody{Reader: strings.NewReader(payload), readErr: readErr, closeErr: closeErr}
			transport := DebugHTTPTransport(debugRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}, nil
			}))
			req, err := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := transport.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			if body.readBytes != 0 {
				t.Fatal("debug logging read the response before its caller")
			}
			wantBody := payload[:3]
			if readAll {
				wantBody = payload
				got, err := io.ReadAll(resp.Body)
				if string(got) != payload || err != readErr {
					t.Fatalf("body data/error changed: %q, %v", got, err)
				}
			} else {
				got := make([]byte, 3)
				if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != wantBody {
					t.Fatalf("partial read changed: %q, %v", got, err)
				}
			}
			if err := resp.Body.Close(); err != closeErr || !body.closed {
				t.Fatalf("body close behavior changed: %v", err)
			}
			if body.readBytes != len(wantBody) {
				t.Fatal("debug logging drained unread response bytes")
			}
			contents, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			log := string(contents)
			if strings.Count(log, `msg="HTTP response"`) != 1 || !strings.Contains(log, "body_complete=false") || strings.Count(log, "\n") != 2 {
				t.Fatalf("expected one incomplete response entry: %s", log)
			}
			if readAll {
				if !strings.Contains(log, `body_read_error="body read failed"`) || !strings.Contains(log, `\x00\xff\n`) {
					t.Fatalf("missing read error or escaped binary body: %s", log)
				}
			} else if !strings.Contains(log, "body=res") || strings.Contains(log, "remaining-data") {
				t.Fatalf("early close captured the wrong body: %s", log)
			}
		})
	}
}

type debugRoundTripFunc func(*http.Request) (*http.Response, error)

func (f debugRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type debugTestBody struct {
	io.Reader
	readBytes int
	readErr   error
	closeErr  error
	closed    bool
}

func (b *debugTestBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.readBytes += n
	if err == io.EOF {
		err = b.readErr
	}
	return n, err
}

func (b *debugTestBody) Close() error {
	b.closed = true
	return b.closeErr
}

func TestDebugHTTPClientLogsSyfonAuthentication(t *testing.T) {
	t.Setenv("GIT_DRS_DEBUG_NO_REDACT", "")
	if err := os.Unsetenv("GIT_DRS_DEBUG_NO_REDACT"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DRS_DEBUG", "1")
	logPath := filepath.Join(t.TempDir(), "git-drs.log")
	if _, err := NewLogger(logPath, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close() })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer syfon-debug-token" {
			t.Errorf("unexpected authorization: %v", r.Header)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client, err := syclient.New(server.URL, syclient.WithBearerToken("syfon-debug-token"))
	if err != nil {
		t.Fatal(err)
	}
	DebugHTTPClient(client.HTTPClient())
	resp, err := client.HTTPClient().Get(server.URL + "/object?signature=exact%2Bvalue")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if err := Close(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), "Authorization:[[REDACTED]]") || !strings.Contains(string(contents), server.URL+"/object?signature=[REDACTED]") {
		t.Fatalf("Syfon HTTP diagnostics missing: %s", contents)
	}
	if strings.Contains(string(contents), "syfon-debug-token") || strings.Contains(string(contents), "exact%2Bvalue") {
		t.Fatal("Syfon HTTP diagnostics leaked credentials")
	}
}

func TestDebugHTTPTransportPreservesErrorsAndCleanup(t *testing.T) {
	t.Setenv("GIT_DRS_DEBUG", "1")
	logPath := filepath.Join(t.TempDir(), "git-drs.log")
	if _, err := NewLogger(logPath, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close() })
	want := errors.New("transport failure")
	request, err := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Add("X-Multiple", "first")
	request.Header.Add("X-Multiple", "second")
	base := &failingDebugTransport{err: want}
	transport := DebugHTTPTransport(base)
	_, err = transport.RoundTrip(request)
	if err != want {
		t.Fatalf("transport error changed: got %v, want %v", err, want)
	}
	(&http.Client{Transport: transport}).CloseIdleConnections()
	if !base.closed {
		t.Fatal("underlying transport cleanup was not called")
	}
	if err := Close(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(contents), `msg="HTTP request"`) != 1 || !strings.Contains(string(contents), "X-Multiple:[first second]") {
		t.Fatalf("failed request must log its headers exactly once: %s", contents)
	}
}

type failingDebugTransport struct {
	err    error
	closed bool
}

func (t failingDebugTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, t.err
}

func (t *failingDebugTransport) CloseIdleConnections() { t.closed = true }
