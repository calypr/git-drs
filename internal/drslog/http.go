package drslog

import (
	"context"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"os"
	"sync"

	syrequest "github.com/calypr/syfon/client/request"
)

const debugHTTPBodyLimit = 64 << 10

// DebugHTTPTransport logs HTTP diagnostics when GIT_DRS_DEBUG is set.
func DebugHTTPTransport(base http.RoundTripper) http.RoundTripper {
	if _, enabled := os.LookupEnv("GIT_DRS_DEBUG"); !enabled {
		return base
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return &debugHTTPTransport{base: base}
}

// DebugHTTPClient also covers clients that create their own transports.
func DebugHTTPClient(client *http.Client) {
	// Log after Syfon authentication, including its separate token refresh requests.
	if auth, ok := client.Transport.(*syrequest.AuthTransport); ok {
		auth.Base = DebugHTTPTransport(auth.Base)
		return
	}
	client.Transport = DebugHTTPTransport(client.Transport)
}

type debugHTTPTransport struct {
	base http.RoundTripper
}

func (t *debugHTTPTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

type privateRequest struct{}

// WithoutHTTPDebug prevents request and response traces from reconstructing local mappings.
func WithoutHTTPDebug(ctx context.Context) context.Context {
	return context.WithValue(ctx, privateRequest{}, true)
}

func (t *debugHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Context().Value(privateRequest{}) == true {
		return t.base.RoundTrip(req)
	}
	globalLoggerMu.RLock()
	logger := globalFileLogger
	globalLoggerMu.RUnlock()
	if logger == nil {
		return t.base.RoundTrip(req)
	}
	logger = logger.With("method", req.Method, "url", req.URL.String())
	var requestBody *debugHTTPBody
	if req.Body != nil && req.Body != http.NoBody {
		requestBody = &debugHTTPBody{ReadCloser: req.Body, limit: debugHTTPBodyLimit}
	}
	var mu sync.Mutex
	headers := make(http.Header)
	logRequest := sync.OnceFunc(func() {
		mu.Lock()
		defer mu.Unlock()
		requestHeaders := headers
		if len(headers) == 0 {
			requestHeaders = req.Header.Clone()
		}
		attrs := append([]any{"headers", requestHeaders}, requestBody.logAttrs()...)
		logger.Info("HTTP request", attrs...)
	})
	// Capture headers added by authentication and the underlying HTTP transport.
	trace := &httptrace.ClientTrace{
		WroteHeaderField: func(key string, values []string) {
			mu.Lock()
			defer mu.Unlock()
			headers[key] = append(headers[key], values...)
		},
		WroteRequest: func(httptrace.WroteRequestInfo) { logRequest() },
	}
	request := req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	if requestBody != nil {
		request.Body = requestBody
	}
	resp, err := t.base.RoundTrip(request)
	// Failed requests and custom transports may not emit WroteRequest.
	logRequest()
	if resp != nil {
		var responseBody *debugHTTPBody
		logResponse := sync.OnceFunc(func() {
			attrs := append([]any{"status", resp.StatusCode, "headers", resp.Header}, responseBody.logAttrs()...)
			logger.Info("HTTP response", attrs...)
		})
		if resp.Body == nil || resp.Body == http.NoBody {
			logResponse()
		} else {
			limit := debugHTTPBodyLimit
			if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType == "application/octet-stream" {
				limit = 32
			}
			responseBody = &debugHTTPBody{ReadCloser: resp.Body, limit: limit, onDone: logResponse}
			resp.Body = responseBody
		}
	}
	if err != nil {
		logger.Info("HTTP request failed", "err", err)
	}
	return resp, err
}

// Capture a bounded prefix without consuming the stream ahead of its caller.
type debugHTTPBody struct {
	io.ReadCloser
	mu       sync.Mutex
	prefix   []byte
	limit    int
	readSize int64
	complete bool
	readErr  error
	onDone   func()
}

func (b *debugHTTPBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	b.prefix = append(b.prefix, p[:min(n, b.limit-len(b.prefix))]...)
	b.readSize += int64(n)
	if err == io.EOF {
		b.complete = true
	} else if err != nil {
		b.readErr = err
	}
	b.mu.Unlock()
	if err != nil && b.onDone != nil {
		b.onDone()
	}
	return n, err
}

func (b *debugHTTPBody) Close() error {
	err := b.ReadCloser.Close()
	if b.onDone != nil {
		b.onDone()
	}
	return err
}

func (b *debugHTTPBody) logAttrs() []any {
	if b == nil {
		return []any{"body", ""}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	attrs := []any{"body", string(b.prefix), "body_truncated", b.readSize > int64(b.limit), "body_complete", b.complete}
	if b.readErr != nil {
		attrs = append(attrs, "body_read_error", b.readErr)
	}
	return attrs
}
