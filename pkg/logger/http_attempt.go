package logger

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	sycommon "github.com/calypr/syfon/client/common"
	syrequest "github.com/calypr/syfon/client/request"
	"github.com/calypr/syfon/client/signedurl"
)

type httpLoggerKey struct{}

// WithHTTPLogger gives HTTP attempt entries the fields of the current operation.
func WithHTTPLogger(ctx context.Context, logger *slog.Logger) context.Context {
	return context.WithValue(ctx, httpLoggerKey{}, logger)
}

// WithHTTPLogAttrs adds fields alongside the existing operation context.
func WithHTTPLogAttrs(ctx context.Context, attrs ...any) context.Context {
	if log := httpLogger(ctx); log != nil {
		return WithHTTPLogger(ctx, log.With(attrs...))
	}
	return ctx
}

func httpLogger(ctx context.Context) *slog.Logger {
	if log, _ := ctx.Value(httpLoggerKey{}).(*slog.Logger); log != nil {
		return log
	}
	return RepositoryLogger(nil)
}

// ObserveHTTPClient adds repository diagnostics below authentication and retries.
// Full HTTP tracing continues to depend on GIT_DRS_DEBUG.
func ObserveHTTPClient(client *http.Client) {
	if auth, ok := client.Transport.(*syrequest.AuthTransport); ok {
		auth.Base = ObserveHTTPTransport(auth.Base)
		return
	}
	client.Transport = ObserveHTTPTransport(client.Transport)
}

// ObserveHTTPTransport also covers credential refreshes made before client setup.
func ObserveHTTPTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if _, ok := base.(*httpAttemptTransport); ok {
		return base
	}
	if _, ok := base.(*debugHTTPTransport); !ok {
		base = DebugHTTPTransport(base)
	}
	return &httpAttemptTransport{base: base}
}

var httpAttemptID atomic.Uint64

type httpAttemptTransport struct {
	base http.RoundTripper
}

func (t *httpAttemptTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (t *httpAttemptTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	log := httpLogger(ctx)
	if log == nil || !log.Enabled(ctx, slog.LevelError) {
		return t.base.RoundTrip(req)
	}

	rawURL := req.URL.String()
	log = log.With("http_attempt_id", httpAttemptID.Add(1), "method", req.Method,
		"url", signedurl.Redact(rawURL), "request_bytes", req.ContentLength)
	if oid := sycommon.GetOid(ctx); oid != "" {
		log = log.With("oid", oid)
	}
	if part, err := strconv.Atoi(req.URL.Query().Get("partNumber")); err == nil && part > 0 {
		log = log.With("part_number", part)
	}
	if requestID := req.Header.Get("X-Request-ID"); requestID != "" {
		log = log.With("client_request_id", requestID)
	}

	start := time.Now()
	if deadline, ok := ctx.Deadline(); ok {
		log = log.With("deadline_in", deadline.Sub(start))
	}
	var phase atomic.Value
	phase.Store("prepare connection")
	var reused atomic.Bool
	trace := &httptrace.ClientTrace{
		DNSStart:          func(httptrace.DNSStartInfo) { phase.Store("DNS") },
		ConnectStart:      func(_, _ string) { phase.Store("connect") },
		TLSHandshakeStart: func() { phase.Store("TLS handshake") },
		GotConn: func(info httptrace.GotConnInfo) {
			reused.Store(info.Reused)
			phase.Store("write request")
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				phase.Store("wait for response headers")
			}
		},
		GotFirstResponseByte: func() { phase.Store("read response headers") },
	}
	log.DebugContext(ctx, "HTTP attempt started")
	resp, err := t.base.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	fields := []any{"elapsed", time.Since(start), "connection_reused", reused.Load()}
	if resp != nil {
		log = responseAttemptLogger(log, resp)
	}
	if err != nil {
		var networkError net.Error
		fields = append(fields, "phase", phase.Load(), "error", signedurl.RedactError(err, rawURL),
			"timeout", errors.As(err, &networkError) && networkError.Timeout(), "canceled", errors.Is(err, context.Canceled))
		log.ErrorContext(ctx, "HTTP attempt failed", fields...)
		return resp, err
	}
	if resp != nil {
		if resp.StatusCode >= http.StatusBadRequest {
			log.ErrorContext(ctx, "HTTP attempt failed", fields...)
		} else {
			log.DebugContext(ctx, "HTTP attempt finished", fields...)
		}
		if resp.Body != nil && resp.Body != http.NoBody && resp.StatusCode != http.StatusSwitchingProtocols {
			resp.Body = &attemptResponseBody{ReadCloser: resp.Body, report: func(readErr error, bytesRead int64) {
				log.ErrorContext(ctx, "HTTP response body failed", "elapsed", time.Since(start),
					"bytes_read", bytesRead, "error", signedurl.RedactError(readErr, rawURL))
			}}
		}
	}
	return resp, err
}

func responseAttemptLogger(log *slog.Logger, resp *http.Response) *slog.Logger {
	log = log.With("status", resp.StatusCode, "protocol", resp.Proto, "response_bytes", resp.ContentLength)
	for _, field := range []struct{ header, key string }{
		{"X-Request-ID", "server_request_id"},
		{"X-Amz-Request-ID", "s3_request_id"},
		{"X-Amz-ID-2", "s3_host_id"},
		{"X-Goog-Request-ID", "gcs_request_id"},
		{"X-Ms-Request-ID", "azure_request_id"},
		{"Retry-After", "retry_after"},
	} {
		if value := resp.Header.Get(field.header); value != "" {
			log = log.With(field.key, value)
		}
	}
	return log
}

type attemptResponseBody struct {
	io.ReadCloser
	bytes    atomic.Int64
	failOnce sync.Once
	report   func(error, int64)
}

func (b *attemptResponseBody) fail(err error) {
	b.failOnce.Do(func() {
		b.report(err, b.bytes.Load())
	})
}

func (b *attemptResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytes.Add(int64(n))
	if err != nil && err != io.EOF {
		b.fail(err)
	}
	return n, err
}

func (b *attemptResponseBody) Close() error {
	err := b.ReadCloser.Close()
	if err != nil {
		b.fail(err)
	}
	return err
}
