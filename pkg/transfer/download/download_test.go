package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/calypr/git-drs/pkg/lfs/cache"

	"github.com/calypr/git-drs/pkg/drs"
	drsapi "github.com/calypr/syfon/apigen/drs"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	syclient "github.com/calypr/syfon/client"
	sycommon "github.com/calypr/syfon/client/common"
	sytransfer "github.com/calypr/syfon/client/transfer"
	sydownload "github.com/calypr/syfon/client/transfer/download"
)

type downloadRoundTripFunc func(*http.Request) (*http.Response, error)

func (f downloadRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type immediateDownloadRetry struct{}

func (immediateDownloadRetry) WaitTime(int) time.Duration { return 0 }

type interruptedDownloadReader struct{}

func (interruptedDownloadReader) Read([]byte) (int, error) { return 0, context.Canceled }

type deadlineDownloadReader struct{}

func (deadlineDownloadReader) Read([]byte) (int, error) { return 0, context.DeadlineExceeded }

func TestResumableDownloadPreservesPartialAndUsesRangeOnRetry(t *testing.T) {
	payload := strings.Repeat("a", 2<<20)
	digest := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(digest[:])
	var fullRequests, rangeRequests int
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body io.ReadCloser
		status := http.StatusOK
		switch r.Header.Get("Range") {
		case "":
			fullRequests++
			body = io.NopCloser(io.MultiReader(strings.NewReader(payload[:4]), interruptedDownloadReader{}))
		case fmt.Sprintf("bytes=4-%d", len(payload)-1):
			rangeRequests++
			status = http.StatusPartialContent
			body = io.NopCloser(strings.NewReader(payload[4:]))
		default:
			return nil, fmt.Errorf("unexpected range %q", r.Header.Get("Range"))
		}
		return &http.Response{StatusCode: status, Body: body, Header: make(http.Header), Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "object")
	object := &drsapi.DrsObject{Id: "object", Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}}
	access := ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "https://signed.example/object"}}
	opts := sydownload.DownloadOptions{MultipartThreshold: 1, Concurrency: 2, RetryStrategy: immediateDownloadRetry{}}
	ctx := WithResumableDownload(context.Background())
	err = ResolvedToPath(ctx, &drs.Connection{Client: client}, Options{}, oid, path, object, access, opts)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted download error = %v, want context.Canceled", err)
	}
	partial, err := os.ReadFile(path)
	if err != nil || string(partial) != payload[:4] || !cache.IncompleteDownloadCheckpoint(path, int64(len(payload))) {
		t.Fatalf("partial download was not preserved: data=%q, err=%v", partial, err)
	}
	expected := cache.Object{OID: oid, Size: int64(len(payload)), SHA256: oid}
	if err := expected.PrepareDownload(path); err != nil {
		t.Fatalf("migrate older pull: %v", err)
	}
	stage := cache.StagePath(path)
	var progress []int64
	ctx = sycommon.WithProgress(ctx, func(event sycommon.ProgressEvent) error {
		if event.Event == "progress" {
			progress = append(progress, event.BytesSoFar)
		}
		return nil
	})
	if err := ResolvedToPath(ctx, &drs.Connection{Client: client}, Options{}, oid, stage, object, access, opts); err != nil {
		t.Fatalf("resumed download: %v", err)
	}
	checkpointData, err := os.ReadFile(stage + ".syfon-download.json")
	if err != nil || !strings.Contains(string(checkpointData), `"identity":"git-drs:sha256:`+oid+`"`) {
		t.Fatalf("pull checkpoint was not migrated to progress-aware verification: %s, %v", checkpointData, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("transfer exposed unverified canonical payload: %v", err)
	}
	if err := expected.Publish(ctx, path, nil); err != nil {
		t.Fatalf("publish resumed object: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != payload || fullRequests != 1 || rangeRequests != 1 {
		t.Fatalf("resume result: bytes=%d full=%d range=%d err=%v", len(got), fullRequests, rangeRequests, err)
	}
	if len(progress) == 0 || progress[0] != 4 || progress[len(progress)-1] != int64(len(payload)) {
		t.Fatalf("resume progress = %v, want initial 4 and final %d", progress, len(payload))
	}
}

func TestStagedDownloadReusesCompletedLegacyCheckpoint(t *testing.T) {
	const oid = "drs://example.test/object"
	const payload = "right"
	checksum := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	object := &drsapi.DrsObject{Id: "object", Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: checksum}}}
	for _, tc := range []struct {
		name     string
		staged   string
		requests int
	}{
		{name: "verified", staged: payload},
		{name: "corrupt", staged: "wrong", requests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload)), Request: r}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "object")
			stage := cache.StagePath(path)
			if err := os.WriteFile(stage, []byte(tc.staged), 0o600); err != nil {
				t.Fatal(err)
			}
			checkpoint := fmt.Sprintf(`{"identity":"sha256:%s","size":%d,"complete":true}`, checksum, len(payload))
			if err := os.WriteFile(stage+".syfon-download.json", []byte(checkpoint), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := WithResumableDownload(t.Context())
			err = ResolvedToPath(ctx, &drs.Connection{Client: client}, Options{}, oid, stage, object,
				ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "https://signed.example/object"}}, sydownload.DownloadOptions{RetryStrategy: immediateDownloadRetry{}})
			if err != nil || requests != tc.requests {
				t.Fatalf("requests = %d, error = %v; want %d requests and success", requests, err, tc.requests)
			}
			// The pointer carries a size but no checksum of its own.
			if err := (cache.Object{OID: oid, Size: object.Size}).Publish(ctx, path, nil); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != payload {
				t.Fatalf("published data = %q, %v; want %q", got, err, payload)
			}
		})
	}
}

func TestStagedDownloadChecksProviderSHAWithoutPointerChecksum(t *testing.T) {
	const oid = "drs://example.test/object"
	sum := sha256.Sum256([]byte("right"))
	object := &drsapi.DrsObject{Id: "object", Size: 5, Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: fmt.Sprintf("%x", sum)}}}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("wrong")), Request: r}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	stage := cache.StagePath(filepath.Join(t.TempDir(), "object"))
	err = ResolvedToPath(WithResumableDownload(t.Context()), &drs.Connection{Client: client}, Options{}, oid, stage, object,
		ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "https://signed.example/object"}}, sydownload.DownloadOptions{RetryStrategy: immediateDownloadRetry{}})
	if err == nil || !strings.Contains(err.Error(), "download checksum does not match") {
		t.Fatalf("staged download accepted corrupt bytes: %v", err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("corrupt staged bytes remained after rejection: %v", err)
	}
}

func TestResumableDownloadRetriesMidStreamFailureAtSavedOffset(t *testing.T) {
	const payloadSize = 8 << 20
	const interruptedAt = 4 << 20
	payload := bytes.Repeat([]byte("a"), payloadSize)
	digest := sha256.Sum256(payload)
	oid := hex.EncodeToString(digest[:])
	var fullRequests, rangeRequests int
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body io.ReadCloser
		status := http.StatusOK
		switch r.Header.Get("Range") {
		case "":
			fullRequests++
			// A clean EOF before the advertised object size must be treated as a
			// retryable interrupted response, then resumed from the saved offset.
			body = io.NopCloser(io.MultiReader(bytes.NewReader(payload[:interruptedAt]), strings.NewReader("")))
		case fmt.Sprintf("bytes=%d-%d", interruptedAt, payloadSize-1):
			rangeRequests++
			status = http.StatusPartialContent
			body = io.NopCloser(bytes.NewReader(payload[interruptedAt:]))
		default:
			return nil, fmt.Errorf("unexpected range %q", r.Header.Get("Range"))
		}
		return &http.Response{StatusCode: status, Body: body, Header: make(http.Header), Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "object")
	object := &drsapi.DrsObject{Id: "object", Size: payloadSize, Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}}
	access := ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "https://signed.example/object"}}
	var progress []int64
	ctx := sycommon.WithProgress(WithResumableDownload(context.Background()), func(event sycommon.ProgressEvent) error {
		if event.Event == "progress" {
			progress = append(progress, event.BytesSoFar)
		}
		return nil
	})
	err = ResolvedToPath(ctx, &drs.Connection{Client: client}, Options{}, oid, path, object, access,
		sydownload.DownloadOptions{MultipartThreshold: 1, Concurrency: 2, RetryStrategy: immediateDownloadRetry{}})
	if err != nil {
		t.Fatalf("download with in-command resume: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("resumed payload mismatch: bytes=%d err=%v", len(got), err)
	}
	if fullRequests != 1 || rangeRequests != 1 {
		t.Fatalf("requests: full=%d range=%d; want one full and one range request", fullRequests, rangeRequests)
	}
	reachedInterruptedOffset := false
	for i, value := range progress {
		if value == interruptedAt {
			reachedInterruptedOffset = true
		}
		if i > 0 && value < progress[i-1] {
			t.Fatalf("resume progress moved backwards: %v", progress)
		}
	}
	if !reachedInterruptedOffset || len(progress) == 0 || progress[len(progress)-1] != payloadSize {
		t.Fatalf("resume progress = %v, want interrupted offset %d and final %d", progress, interruptedAt, payloadSize)
	}
	checkpointData, err := os.ReadFile(path + ".syfon-download.json")
	if err != nil || !strings.Contains(string(checkpointData), `"complete":true`) {
		t.Fatalf("completed checkpoint missing: %s, %v", checkpointData, err)
	}
}

func TestResumableDownloadRetriesRequestTimeoutWhileCallerIsLive(t *testing.T) {
	const payloadSize = 8 << 20
	const interruptedAt = 4 << 20
	payload := bytes.Repeat([]byte("a"), payloadSize)
	digest := sha256.Sum256(payload)
	oid := hex.EncodeToString(digest[:])
	var fullRequests, rangeRequests int
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body io.ReadCloser
		status := http.StatusOK
		switch r.Header.Get("Range") {
		case "":
			fullRequests++
			body = io.NopCloser(io.MultiReader(bytes.NewReader(payload[:interruptedAt]), deadlineDownloadReader{}))
		case fmt.Sprintf("bytes=%d-%d", interruptedAt, payloadSize-1):
			rangeRequests++
			status = http.StatusPartialContent
			body = io.NopCloser(bytes.NewReader(payload[interruptedAt:]))
		default:
			return nil, fmt.Errorf("unexpected range %q", r.Header.Get("Range"))
		}
		return &http.Response{StatusCode: status, Body: body, Header: make(http.Header), Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "object")
	object := &drsapi.DrsObject{Id: "object", Size: payloadSize, Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}}
	access := ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "https://signed.example/object"}}
	err = ResolvedToPath(WithResumableDownload(context.Background()), &drs.Connection{Client: client}, Options{}, oid, path, object, access,
		sydownload.DownloadOptions{MultipartThreshold: 1, Concurrency: 1, RetryStrategy: immediateDownloadRetry{}})
	if err != nil {
		t.Fatalf("download with live-caller request timeout: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("resumed payload mismatch: bytes=%d err=%v", len(got), err)
	}
	if fullRequests != 1 || rangeRequests != 1 {
		t.Fatalf("requests: full=%d range=%d; want one full and one resumed range request", fullRequests, rangeRequests)
	}
}

func TestDownloadHTTPErrorRedactsSignedURLInBody(t *testing.T) {
	const signedURL = "https://signed.example/object?X-Amz-Signature=secret-value&X-Amz-Credential=credential-value"
	const payload = "object"
	digest := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(digest[:])
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Body:       io.NopCloser(strings.NewReader("request failed for " + signedURL)),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	object := &drsapi.DrsObject{Id: "object", Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}}
	err = ResolvedToPath(context.Background(), &drs.Connection{Client: client}, Options{}, oid, filepath.Join(t.TempDir(), "object"), object,
		ResolvedAccess{AccessURL: drsapi.AccessURL{Url: signedURL}}, sydownload.DownloadOptions{})
	if err == nil {
		t.Fatal("expected HTTP failure")
	}
	if strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "credential-value") || strings.Contains(err.Error(), signedURL) {
		t.Fatalf("HTTP error leaked signed URL: %v", err)
	}
	if !strings.Contains(err.Error(), "status 403") {
		t.Fatalf("HTTP status missing from error: %v", err)
	}
}

func TestResumableDownloadRestartsPreallocatedIncompleteFile(t *testing.T) {
	const payload = "abcdefghij"
	digest := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(digest[:])
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path, make([]byte, len(payload)), 0o644); err != nil {
		t.Fatal(err)
	}
	checkpoint := fmt.Sprintf(`{"identity":"sha256:%s","size":%d,"complete":false}`, oid, len(payload))
	if err := os.WriteFile(path+".syfon-download.json", []byte(checkpoint), 0o600); err != nil {
		t.Fatal(err)
	}
	var requestRange string
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requestRange = r.Header.Get("Range")
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header), Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	object := &drsapi.DrsObject{Id: "object", Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}}
	access := ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "https://signed.example/object"}}
	ctx := WithResumableDownload(context.Background())
	if err := ResolvedToPath(ctx, &drs.Connection{Client: client}, Options{}, oid, path, object, access, sydownload.DownloadOptions{MultipartThreshold: 1}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != payload || requestRange != "" {
		t.Fatalf("old preallocated file was not safely restarted: data=%q range=%q err=%v", got, requestRange, err)
	}
}

func TestResumableDownloadResetsProgressWhenServerIgnoresRange(t *testing.T) {
	const payload = "abcdefghij"
	digest := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(digest[:])
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path, []byte(payload[:4]), 0o644); err != nil {
		t.Fatal(err)
	}
	checkpoint := fmt.Sprintf(`{"identity":"sha256:%s","size":%d,"complete":false}`, oid, len(payload))
	if err := os.WriteFile(path+".syfon-download.json", []byte(checkpoint), 0o600); err != nil {
		t.Fatal(err)
	}
	var requestedRanges []string
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requestedRanges = append(requestedRanges, r.Header.Get("Range"))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header), Request: r}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	var events []sycommon.ProgressEvent
	ctx := sycommon.WithProgress(WithResumableDownload(context.Background()), func(event sycommon.ProgressEvent) error {
		events = append(events, event)
		return nil
	})
	object := &drsapi.DrsObject{Id: "object", Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}}
	access := ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "https://signed.example/object"}}
	if err := ResolvedToPath(ctx, &drs.Connection{Client: client}, Options{}, oid, path, object, access, sydownload.DownloadOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != payload || len(requestedRanges) != 2 || requestedRanges[0] != "bytes=4-9" || requestedRanges[1] != "" {
		t.Fatalf("range fallback: data=%q ranges=%v err=%v", got, requestedRanges, err)
	}
	var restarted bool
	for _, event := range events {
		if event.Event == "transfer-restart" {
			restarted = true
		}
	}
	if !restarted {
		t.Fatalf("range fallback did not report progress reset: %+v", events)
	}
}

func TestDownloadToCachePathDispatchesDRSOIDToURIResolver(t *testing.T) {
	t.Parallel()

	for _, oid := range []string{"drs://example.test/object-1", "//example.test/object-1"} {
		oid := oid
		t.Run(oid, func(t *testing.T) {
			t.Parallel()

			var requestPath string
			httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				requestPath = r.URL.Path
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("object not found")),
					Request:    r,
				}, nil
			})}
			raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
			if err != nil {
				t.Fatalf("syclient.New: %v", err)
			}

			err = ToCache(context.Background(), &drs.Connection{Client: raw}, Options{}, oid, filepath.Join(t.TempDir(), "object"))
			if err == nil {
				t.Fatal("ToCache unexpectedly succeeded")
			}
			if strings.Contains(requestPath, "/checksum/") {
				t.Fatalf("DRS OID was sent to checksum lookup: %s", requestPath)
			}
			if !strings.Contains(requestPath, "/objects/drs://example.test/object-1") {
				t.Fatalf("DRS OID was not sent to URI lookup: %s", requestPath)
			}
		})
	}
}

func TestBulkResolvedAccessURLsForObjects(t *testing.T) {
	accessID := "s3"
	methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeS3, AccessId: &accessID}}
	var gotMethod, gotPath string
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"url":"https://signed.example/obj-1"}`)),
			Header:     header,
			Request:    r,
		}, nil
	})}

	raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("syclient.New: %v", err)
	}
	client := raw

	got, err := BulkResolvedAccessURLsForObjects(context.Background(), &drs.Connection{Client: client}, Options{}, []drsapi.DrsObject{
		{Id: "obj-1", AccessMethods: &methods},
	})
	if err != nil {
		t.Fatalf("BulkResolvedAccessURLsForObjects returned error: %v", err)
	}
	if gotMethod != http.MethodGet {
		t.Fatalf("expected GET, got %s", gotMethod)
	}
	if gotPath != "/ga4gh/drs/v1/objects/obj-1/access/s3" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
	if got["obj-1"].AccessURL.Url != "https://signed.example/obj-1" {
		t.Fatalf("unexpected resolved URL: %+v", got)
	}
}

func TestVerifyGlobusDownloadRejectsWrongContent(t *testing.T) {
	payload := []byte("expected")
	want := sha256.Sum256(payload)
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path, []byte("incorrect"), 0o644); err != nil {
		t.Fatal(err)
	}
	obj := &drsapi.DrsObject{
		Size:      int64(len("incorrect")),
		Checksums: []drsapi.Checksum{{Type: "sha-256", Checksum: hex.EncodeToString(want[:])}},
	}
	if err := verifyGlobusDownload(t.Context(), path, "drs://example.org/object", obj, false); err == nil {
		t.Fatal("expected checksum mismatch")
	}
	if err := verifyGlobusDownload(t.Context(), path, strings.Repeat("a", 64), obj, true); err == nil {
		t.Fatal("expected placeholder download to use the published checksum")
	}
	malformed := &drsapi.DrsObject{Size: int64(len("incorrect")), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: "not-a-sha256"}}}
	if err := verifyGlobusDownload(t.Context(), path, "drs://example.org/object", malformed, false); err == nil {
		t.Fatal("expected malformed advertised sha256 to fail verification")
	}
}

func TestVerifyGlobusDownloadDetectsPlaceholderChecksum(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	oid := strings.Repeat("a", 64)
	obj := &drsapi.DrsObject{Size: int64(len("payload")), Checksums: []drsapi.Checksum{{Type: "git-drs-placeholder", Checksum: oid}}}
	if err := verifyGlobusDownload(t.Context(), path, oid, obj, false); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadGlobusResolvedPreservesExistingDestinationOnFailure(t *testing.T) {
	dstPath := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(dstPath, []byte("previous cache"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := downloadGlobusResolved(context.Background(), Options{}, "invalid", dstPath, "oid", &drsapi.DrsObject{}); err == nil {
		t.Fatal("expected transfer failure")
	}
	got, err := os.ReadFile(dstPath)
	if err != nil || string(got) != "previous cache" {
		t.Fatalf("existing destination changed: %q, %v", got, err)
	}
}

func TestAccessURLForHashScopeFiltersByScope(t *testing.T) {
	t.Parallel()

	projectAccessID := "s3-project"
	orgAccessID := "s3-org"
	projectMethods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeS3, AccessId: &projectAccessID, AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/object"}}}
	orgMethods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeS3, AccessId: &orgAccessID}}
	projectControlled := []string{"/organization/org1/project/proj1"}
	orgControlled := []string{"/organization/org1"}
	abcHashes := internalapi.HashInfo{"sha256": "abc"}
	checksumResponse := struct {
		Results map[string][]internalapi.InternalRecord `json:"results"`
	}{Results: map[string][]internalapi.InternalRecord{"abc": {
		{Did: "obj-project", ControlledAccess: &projectControlled, Hashes: &abcHashes, AccessMethods: &projectMethods},
		{Did: "obj-org", ControlledAccess: &orgControlled, Hashes: &abcHashes, AccessMethods: &orgMethods},
	}}}
	checksumBody, err := json.Marshal(checksumResponse)
	if err != nil {
		t.Fatalf("marshal checksum response: %v", err)
	}

	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/index/bulk/hashes":
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(string(checksumBody))),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Request:    r,
			}, nil
		case r.Method == http.MethodGet && r.URL.Path == "/ga4gh/drs/v1/objects/obj-project/access/s3-project":
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"url":"https://signed.example/project"}`)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Request:    r,
			}, nil
		default:
			return nil, io.EOF
		}
	})}

	raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("syclient.New: %v", err)
	}
	client := raw
	ctx := &drs.Connection{Client: client, Organization: "org1", ProjectId: "proj1"}

	accessURL, obj, err := resolveAccessByHash(context.Background(), ctx, Options{}, "sha256:abc")
	if err != nil {
		t.Fatalf("AccessURLForHashScope returned error: %v", err)
	}
	if obj == nil || obj.Id != "obj-project" {
		t.Fatalf("expected project-scoped record to win, got %+v", obj)
	}
	if accessURL.AccessURL.Url != "https://signed.example/project" {
		t.Fatalf("unexpected access URL: %+v", accessURL)
	}
}

func TestDownloadResolvedToPathRangeIgnoredRestartsDownload(t *testing.T) {
	t.Parallel()

	payload := []byte("abcdefghijklmnopqrstuvwxyz")
	var rangeRequests int
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/download/object.bin" {
			return nil, io.EOF
		}
		if r.Header.Get("X-Provider-Token") != "secret" {
			t.Fatalf("missing access URL header: %v", r.Header)
		}
		if r.Header.Get("Range") != "" {
			rangeRequests++
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(string(payload))),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})}

	raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("syclient.New: %v", err)
	}
	client := raw
	drsCtx := &drs.Connection{Client: client}

	tmpDir := t.TempDir()
	dstPath := filepath.Join(tmpDir, "cache", "object.bin")
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(dstPath, payload[:10], 0o644); err != nil {
		t.Fatalf("seed partial download: %v", err)
	}
	checkpoint, err := json.Marshal(struct {
		Identity string `json:"identity"`
		Size     int64  `json:"size"`
	}{Identity: "obj-1", Size: int64(len(payload))})
	if err != nil {
		t.Fatalf("marshal download checkpoint: %v", err)
	}
	if err := os.WriteFile(dstPath+".syfon-download.json", checkpoint, 0o644); err != nil {
		t.Fatalf("seed download checkpoint: %v", err)
	}

	obj := &drsapi.DrsObject{Id: "obj-1", Size: int64(len(payload))}
	headers := []string{"X-Provider-Token: secret"}
	accessURL := &drsapi.AccessURL{Url: "https://signed.example/download/object.bin", Headers: &headers}
	err = ResolvedToPath(context.Background(), drsCtx, Options{}, "obj-1", dstPath, obj, ResolvedAccess{AccessURL: *accessURL}, sydownload.DownloadOptions{
		MultipartThreshold: int64(len(payload) + 1),
		Concurrency:        2,
		ChunkSize:          8,
	})
	if err != nil {
		t.Fatalf("ResolvedToPath returned error: %v", err)
	}

	got, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("unexpected payload: got %q want %q", string(got), string(payload))
	}
	if rangeRequests == 0 {
		t.Fatal("expected downloader to attempt a range request before restarting")
	}
}

func TestDownloadResolvedToPathReturnsHTTPErrorBeforeWritingBody(t *testing.T) {
	t.Parallel()

	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/download/object.bin" {
			return nil, io.EOF
		}
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Body:       io.NopCloser(strings.NewReader("<html><body><h1>403 Forbidden</h1></body></html>")),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})}

	raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("syclient.New: %v", err)
	}
	client := raw
	drsCtx := &drs.Connection{Client: client}

	tmpDir := t.TempDir()
	dstPath := filepath.Join(tmpDir, "cache", "object.bin")
	obj := &drsapi.DrsObject{Id: "obj-1", Size: 685585}
	accessURL := &drsapi.AccessURL{Url: "https://signed.example/download/object.bin"}

	err = ResolvedToPath(context.Background(), drsCtx, Options{}, "obj-1", dstPath, obj, ResolvedAccess{AccessURL: *accessURL}, sydownload.DownloadOptions{
		MultipartThreshold: 685586,
		Concurrency:        2,
		ChunkSize:          8,
	})
	if err == nil {
		t.Fatal("expected HTTP error")
	}
	if !strings.Contains(err.Error(), "download from https://signed.example/download/object.bin failed") {
		t.Fatalf("expected download URL in error, got %v", err)
	}
	if !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 in error, got %v", err)
	}
	if !strings.Contains(err.Error(), "Forbidden") {
		t.Fatalf("expected response body in error, got %v", err)
	}
	if _, statErr := os.Stat(dstPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected no downloaded file to be written, got stat err=%v", statErr)
	}
	if _, statErr := os.Stat(dstPath + ".syfon-download.json"); !os.IsNotExist(statErr) {
		t.Fatalf("expected no download checkpoint to be written, got stat err=%v", statErr)
	}
}

func TestDownloadResolvedToPathRetriesTransientHTTPError(t *testing.T) {
	t.Parallel()

	payload := "downloaded"
	requests := 0
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		status := http.StatusServiceUnavailable
		body := "temporarily unavailable"
		if requests > 1 {
			status = http.StatusOK
			body = payload
		}
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})}

	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("syclient.New: %v", err)
	}
	dstPath := filepath.Join(t.TempDir(), "object.bin")
	err = ResolvedToPath(
		context.Background(),
		&drs.Connection{Client: client}, Options{},
		"obj-1",
		dstPath,
		&drsapi.DrsObject{Id: "obj-1", Size: int64(len(payload))},
		ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "https://signed.example/object.bin"}},
		sydownload.DownloadOptions{
			MultipartThreshold: int64(len(payload) + 1),
			Concurrency:        1,
			ChunkSize:          int64(len(payload)),
			RetryStrategy:      immediateDownloadRetry{},
		},
	)
	if err != nil {
		t.Fatalf("ResolvedToPath returned error: %v", err)
	}
	if requests != 2 {
		t.Fatalf("expected one retry, got %d requests", requests)
	}
	contents, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if string(contents) != payload {
		t.Fatalf("unexpected downloaded payload %q", contents)
	}

	var _ sytransfer.RetryStrategy = immediateDownloadRetry{}
}

func TestDownloadResolvedToPathRefreshesExpiredAccessURL(t *testing.T) {
	t.Parallel()

	const chunkSize = int64(1024 * 1024)
	firstChunk := bytes.Repeat([]byte("a"), int(chunkSize))
	secondChunk := bytes.Repeat([]byte("b"), int(chunkSize))
	thirdChunk := bytes.Repeat([]byte("c"), int(chunkSize))
	want := append(append(append([]byte(nil), firstChunk...), secondChunk...), thirdChunk...)
	var expiredRequests atomic.Int32
	var refreshRequests atomic.Int32
	expiredReady := make(chan struct{})

	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := func(status int, body []byte) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Body:       io.NopCloser(bytes.NewReader(body)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Request:    r,
			}, nil
		}

		switch {
		case r.URL.Path == "/download/expired" && r.Header.Get("Range") == "bytes=0-1048575":
			return response(http.StatusPartialContent, firstChunk)
		case r.URL.Path == "/download/expired":
			if expiredRequests.Add(1) == 2 {
				close(expiredReady)
			}
			<-expiredReady
			return response(http.StatusForbidden, []byte("AccessDenied: signed URL expired"))
		case r.URL.Path == "/ga4gh/drs/v1/objects/obj-1/access/s3":
			refreshRequests.Add(1)
			return response(http.StatusOK, []byte(`{"url":"https://signed.example/download/fresh"}`))
		case r.URL.Path == "/download/fresh" && r.Header.Get("Range") == "bytes=1048576-2097151":
			return response(http.StatusPartialContent, secondChunk)
		case r.URL.Path == "/download/fresh" && r.Header.Get("Range") == "bytes=2097152-3145727":
			return response(http.StatusPartialContent, thirdChunk)
		default:
			return nil, io.EOF
		}
	})}

	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("syclient.New: %v", err)
	}
	accessID := "s3"
	methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeS3, AccessId: &accessID}}
	dstPath := filepath.Join(t.TempDir(), "object.bin")
	err = ResolvedToPath(
		context.Background(),
		&drs.Connection{Client: client}, Options{},
		"obj-1",
		dstPath,
		&drsapi.DrsObject{Id: "obj-1", Size: int64(len(want)), AccessMethods: &methods},
		ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "https://signed.example/download/expired"}, AccessID: accessID},
		sydownload.DownloadOptions{
			MultipartThreshold: 1,
			Concurrency:        2,
			ChunkSize:          chunkSize,
			RetryStrategy:      immediateDownloadRetry{},
		},
	)
	if err != nil {
		t.Fatalf("ResolvedToPath returned error: %v", err)
	}
	if refreshRequests.Load() != 1 {
		t.Fatalf("access URL refresh requests = %d, want 1", refreshRequests.Load())
	}
	got, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("downloaded payload does not match the ranged responses")
	}
}

func TestDownloadResolvedToPathRefreshesSelectedAccessWithHeaders(t *testing.T) {
	t.Parallel()

	const payload = "payload"
	const selectedID = "selected-access"
	wrongID := "wrong-access"
	selectedMethods := []drsapi.AccessMethod{
		{Type: drsapi.AccessMethodTypeS3, AccessId: &wrongID},
		{Type: drsapi.AccessMethodTypeHttps, AccessId: func() *string { value := selectedID; return &value }()},
	}
	var refreshPath, retryHeader string
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := func(status int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}, Request: r}, nil
		}
		switch r.URL.Path {
		case "/download/expired":
			return response(http.StatusForbidden, "expired")
		case "/ga4gh/drs/v1/objects/obj-1/access/" + selectedID:
			refreshPath = r.URL.Path
			return response(http.StatusOK, `{"url":"https://signed.example/download/fresh","headers":["Authorization: fresh"]}`)
		case "/ga4gh/drs/v1/objects/obj-1/access/" + wrongID:
			return nil, fmt.Errorf("refresh used wrong access ID")
		case "/download/fresh":
			retryHeader = r.Header.Get("Authorization")
			return response(http.StatusOK, payload)
		default:
			return nil, fmt.Errorf("unexpected request path %s", r.URL.Path)
		}
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	selectedAccessID := selectedID
	err = ResolvedToPath(
		context.Background(),
		&drs.Connection{Client: client}, Options{},
		"obj-1",
		filepath.Join(t.TempDir(), "object.bin"),
		&drsapi.DrsObject{Id: "obj-1", Size: int64(len(payload)), AccessMethods: &selectedMethods},
		ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "https://signed.example/download/expired", Headers: func() *[]string { values := []string{"Authorization: expired"}; return &values }()}, AccessID: selectedAccessID},
		sydownload.DownloadOptions{MultipartThreshold: 1 << 20, Concurrency: 1, ChunkSize: 1 << 20, RetryStrategy: immediateDownloadRetry{}},
	)
	if err != nil {
		t.Fatalf("ResolvedToPath returned error: %v", err)
	}
	if refreshPath != "/ga4gh/drs/v1/objects/obj-1/access/"+selectedID {
		t.Fatalf("refresh path = %q, want selected access ID", refreshPath)
	}
	if retryHeader != "fresh" {
		t.Fatalf("retry Authorization = %q, want refreshed header", retryHeader)
	}
}

func TestSyfonDRSURIUsesObjectID(t *testing.T) {
	t.Setenv("GOOGLE_PROJECT", "billing-project")
	var requestPath, billingProject string
	httpClient := &http.Client{Transport: downloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requestPath = r.URL.Path
		billingProject = r.Header.Get("x-user-project")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"id":"object-1"}`)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	obj, err := getObjectByURI(context.Background(), &drs.Connection{Client: client, Endpoint: "http://example.test"}, "drs://example.test/object-1")
	if err != nil {
		t.Fatal(err)
	}
	if obj.Id != "object-1" || requestPath != "/ga4gh/drs/v1/objects/object-1" || billingProject != "billing-project" {
		t.Fatalf("object ID = %q, request path = %q, billing project = %q", obj.Id, requestPath, billingProject)
	}
}
