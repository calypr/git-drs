package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/calypr/git-drs/internal/drsobject"
	"github.com/calypr/git-drs/internal/lfs"
	"github.com/calypr/git-drs/internal/lookup"
	"github.com/calypr/git-drs/internal/remoteruntime"
	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/calypr/syfon/client/apierror"
	sycommon "github.com/calypr/syfon/client/common"
	"github.com/calypr/syfon/client/hash"
	"github.com/calypr/syfon/client/request"
	sytransfer "github.com/calypr/syfon/client/transfer"
	sydownload "github.com/calypr/syfon/client/transfer/download"
)

func AccessURLForHashScope(ctx context.Context, drsCtx *remoteruntime.GitContext, checksum string) (*drsapi.AccessURL, *drsapi.DrsObject, error) {
	resolved, object, err := ResolvedAccessURLForHashScope(ctx, drsCtx, checksum)
	if err != nil {
		return nil, nil, err
	}
	return &resolved.AccessURL, object, nil
}

func ResolvedAccessURLForHashScope(ctx context.Context, drsCtx *remoteruntime.GitContext, checksum string) (ResolvedAccess, *drsapi.DrsObject, error) {
	records, err := lookup.ObjectsByHashForScope(ctx, drsCtx, checksum)
	if err != nil {
		return ResolvedAccess{}, nil, err
	}
	if len(records) == 0 {
		return ResolvedAccess{}, nil, fmt.Errorf("no matching DRS record found for oid %s", hash.NormalizeChecksum(checksum))
	}
	match := records[0]
	if match.AccessMethods == nil || len(*match.AccessMethods) == 0 {
		return ResolvedAccess{}, nil, fmt.Errorf("AccessURLForHashScope: no access methods *available* for DRS object %s", match.Id)
	}
	access, err := planResolvedAccess(ctx, drsCtx, match)
	if err != nil {
		return ResolvedAccess{}, nil, err
	}
	return access, &match, nil
}

func AccessURLForDRSURI(ctx context.Context, drsCtx *remoteruntime.GitContext, drsURI string) (*drsapi.AccessURL, *drsapi.DrsObject, error) {
	access, obj, err := ResolvedAccessURLForDRSURI(ctx, drsCtx, drsURI)
	if err != nil {
		return nil, nil, err
	}
	return &access.AccessURL, obj, nil
}

func ResolvedAccessURLForDRSURI(ctx context.Context, drsCtx *remoteruntime.GitContext, drsURI string) (ResolvedAccess, *drsapi.DrsObject, error) {
	if strings.HasPrefix(drsURI, "//") {
		drsURI = "drs:" + drsURI
	}
	obj, err := GetObjectForDRSURI(ctx, drsCtx, drsURI)
	if err != nil {
		return ResolvedAccess{}, nil, err
	}
	if obj.AccessMethods == nil || len(*obj.AccessMethods) == 0 {
		return ResolvedAccess{}, nil, fmt.Errorf("AccessURLForDRSURI: no access methods *available* for DRS object %s", obj.Id)
	}
	access, err := planResolvedAccess(ctx, drsCtx, obj)
	if err != nil {
		return ResolvedAccess{}, nil, err
	}
	return access, &obj, nil
}

// GetObjectForDRSURI resolves local Syfon DRS URIs by their object ID.
func GetObjectForDRSURI(ctx context.Context, drsCtx *remoteruntime.GitContext, drsURI string) (drsapi.DrsObject, error) {
	if strings.HasPrefix(drsURI, "//") {
		drsURI = "drs:" + drsURI
	}
	uri, uriErr := url.Parse(drsURI)
	endpoint, endpointErr := url.Parse(drsCtx.Endpoint)
	if uriErr == nil && endpointErr == nil && strings.EqualFold(uri.Scheme, "drs") && endpoint.Host != "" && strings.EqualFold(uri.Host, endpoint.Host) && strings.Trim(uri.Path, "/") != "" {
		drsURI = strings.Trim(uri.Path, "/")
	}
	return lookup.GetObject(ctx, drsCtx.Client, drsURI)
}

func DownloadDRSURIToCachePath(ctx context.Context, drsCtx *remoteruntime.GitContext, drsURI, cachePath string) error {
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return fmt.Errorf("mkdir for cache path: %w", err)
	}
	access, obj, err := ResolvedAccessURLForDRSURI(ctx, drsCtx, drsURI)
	if err != nil {
		return err
	}
	return DownloadResolvedToCachePathWithAccess(ctx, drsCtx, drsURI, cachePath, obj, access)
}

func DownloadToCachePath(ctx context.Context, drsCtx *remoteruntime.GitContext, oid, cachePath string) error {
	if lfs.IsDRSURI(oid) {
		return DownloadDRSURIToCachePath(ctx, drsCtx, oid, cachePath)
	}

	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return fmt.Errorf("mkdir for cache path: %w", err)
	}

	access, match, err := ResolvedAccessURLForHashScope(ctx, drsCtx, oid)
	if err != nil {
		return err
	}
	return DownloadResolvedToCachePathWithAccess(ctx, drsCtx, oid, cachePath, match, access)
}

// DownloadToPath resolves a DRS object by checksum and writes its payload to
// the requested destination. Unlike DownloadToCachePath, this does not use
// the Git-LFS object cache and is intended for callers that are not operating
// on a Git checkout.
func DownloadToPath(ctx context.Context, drsCtx *remoteruntime.GitContext, oid, dstPath string) error {
	access, match, err := ResolvedAccessURLForHashScope(ctx, drsCtx, oid)
	if err != nil {
		return err
	}
	return DownloadResolvedToPathWithAccess(ctx, drsCtx, oid, dstPath, match, access, sydownload.DownloadOptions{
		MultipartThreshold: 5 * 1024 * 1024,
		Concurrency:        2,
		ChunkSize:          64 * 1024 * 1024,
	})
}

func DownloadResolvedToCachePath(ctx context.Context, drsCtx *remoteruntime.GitContext, oid, cachePath string, obj *drsapi.DrsObject, accessURL *drsapi.AccessURL) error {
	access := compatibilityResolvedAccess(obj, accessURL)
	return DownloadResolvedToCachePathWithAccess(ctx, drsCtx, oid, cachePath, obj, access)
}

func DownloadResolvedToCachePathWithAccess(ctx context.Context, drsCtx *remoteruntime.GitContext, oid, cachePath string, obj *drsapi.DrsObject, access ResolvedAccess, cacheRoots ...string) error {
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return fmt.Errorf("mkdir for cache path: %w", err)
	}
	if obj == nil || strings.TrimSpace(access.AccessURL.Url) == "" {
		return DownloadToCachePath(ctx, drsCtx, oid, cachePath)
	}
	cacheRoots = resolvedCacheRoots(drsCtx, cacheRoots)
	if isGlobusURL(access.AccessURL.Url) {
		return downloadGlobusResolved(ctx, drsCtx, access.AccessURL.Url, cachePath, oid, obj, cacheRoots...)
	}
	return DownloadResolvedToPathWithAccess(ctx, drsCtx, oid, cachePath, obj, access, sydownload.DownloadOptions{
		MultipartThreshold: 5 * 1024 * 1024,
		Concurrency:        2,
		ChunkSize:          64 * 1024 * 1024,
	})
}

func DownloadResolvedToPath(ctx context.Context, drsCtx *remoteruntime.GitContext, oid, dstPath string, obj *drsapi.DrsObject, accessURL *drsapi.AccessURL, opts sydownload.DownloadOptions) error {
	access := compatibilityResolvedAccess(obj, accessURL)
	return DownloadResolvedToPathWithAccess(ctx, drsCtx, oid, dstPath, obj, access, opts)
}

// compatibilityResolvedAccess preserves refresh support for callers of the
// legacy URL-only helpers when the access method is unambiguous. Production
// planning paths carry ResolvedAccess directly and never infer this identity.
func compatibilityResolvedAccess(obj *drsapi.DrsObject, accessURL *drsapi.AccessURL) ResolvedAccess {
	var resolved ResolvedAccess
	if accessURL == nil {
		return resolved
	}
	resolved.AccessURL = cloneAccessURL(*accessURL, strings.TrimSpace(accessURL.Url))
	if obj == nil || obj.AccessMethods == nil {
		return resolved
	}

	var onlyAccessID string
	for _, method := range *obj.AccessMethods {
		if method.AccessId == nil || strings.TrimSpace(*method.AccessId) == "" {
			continue
		}
		accessID := strings.TrimSpace(*method.AccessId)
		if method.AccessUrl != nil && strings.TrimSpace(method.AccessUrl.Url) == resolved.AccessURL.Url {
			resolved.AccessID = accessID
			return resolved
		}
		if onlyAccessID == "" {
			onlyAccessID = accessID
		} else if onlyAccessID != accessID {
			return resolved
		}
	}
	resolved.AccessID = onlyAccessID
	return resolved
}

func DownloadResolvedToPathWithAccess(ctx context.Context, drsCtx *remoteruntime.GitContext, oid, dstPath string, obj *drsapi.DrsObject, access ResolvedAccess, opts sydownload.DownloadOptions, cacheRoots ...string) error {
	if isResumableDownload(ctx) {
		opts.MultipartThreshold = int64(1<<63 - 1)
		opts.Concurrency = 1
	}
	cacheRoots = resolvedCacheRoots(drsCtx, cacheRoots)
	if strings.TrimSpace(access.AccessURL.Url) != "" && isGlobusURL(access.AccessURL.Url) {
		return downloadGlobusResolved(ctx, drsCtx, access.AccessURL.Url, dstPath, oid, obj, cacheRoots...)
	}
	if drsCtx == nil || drsCtx.Client == nil {
		return fmt.Errorf("DRS client unavailable")
	}
	if obj == nil || strings.TrimSpace(access.AccessURL.Url) == "" {
		return fmt.Errorf("resolved DRS object and access URL are required")
	}
	_, statErr := os.Lstat(dstPath)
	if statErr != nil && !os.IsNotExist(statErr) {
		return fmt.Errorf("stat download destination: %w", statErr)
	}
	hadDestination := statErr == nil
	src := &resolvedSource{
		requestor:    drsCtx.Client,
		accessURL:    strings.TrimSpace(access.AccessURL.Url),
		headers:      cloneAccessHeaders(access.AccessURL.Headers),
		accessID:     strings.TrimSpace(access.AccessID),
		expectedSize: obj.Size,
		identity:     resolvedDownloadIdentity(oid, obj),
	}
	if isResumableDownload(ctx) && sycommon.GetProgress(ctx) != nil {
		if err := migratePullCheckpoint(dstPath, src.identity, obj.Size); err != nil {
			return err
		}
		// Pull checks the SHA-256 itself so it can report bytes read while verifying.
		// Keep Syfon's resume identity stable without triggering its hidden hash pass.
		src.identity = "git-drs:" + src.identity
	}
	if src.accessID != "" && strings.TrimSpace(obj.Id) != "" {
		src.drsClient = drsCtx.Client.DRSAPI()
		src.objectID = strings.TrimSpace(obj.Id)
	}
	if callback := sycommon.GetProgress(ctx); callback != nil {
		if err := callback(sycommon.ProgressEvent{Event: "access-resolved", Oid: sycommon.GetOid(ctx)}); err != nil {
			return err
		}
	}
	var backend sytransfer.ReadBackend = src
	if callback := sycommon.GetProgress(ctx); callback != nil {
		initial := int64(0)
		if isResumableDownload(ctx) {
			initial = resumableOffset(dstPath, obj.Size)
		}
		backend = newStreamingProgressSource(src, callback, sycommon.GetOid(ctx), obj.Size, initial)
		if initial > 0 {
			if err := callback(sycommon.ProgressEvent{Event: "progress", Oid: sycommon.GetOid(ctx), BytesSoFar: initial}); err != nil {
				return err
			}
		}
		// The syfon engine emits its buffered progress again after the transfer.
		ctx = sycommon.WithProgress(ctx, func(event sycommon.ProgressEvent) error {
			if event.Event == "progress" {
				return nil
			}
			return callback(event)
		})
	}
	var err error
	if isResumableDownload(ctx) {
		retryStrategy := opts.RetryStrategy
		if retryStrategy == nil {
			retryStrategy = sytransfer.DefaultBackoff()
		}
		backend = resumableRetryBoundarySource{ReadBackend: backend, expectedSize: obj.Size}
		err = sytransfer.RetryAction(ctx, backend.Logger(), retryStrategy, sycommon.MaxRetryCount, func() error {
			if err := ctx.Err(); err != nil {
				return sytransfer.NonRetryable(err)
			}
			err := sydownload.DownloadToPathWithOptions(ctx, backend, oid, dstPath, opts)
			if err == nil {
				return nil
			}
			var sourceFailure *resumableSourceFailure
			if errors.As(err, &sourceFailure) {
				if sourceFailure.retryable {
					return sourceFailure
				}
				return sytransfer.NonRetryable(sourceFailure.err)
			}
			return sytransfer.NonRetryable(err)
		})
	} else {
		err = sydownload.DownloadToPathWithOptions(ctx, backend, oid, dstPath, opts)
	}
	if err != nil && !hadDestination && !isResumableDownload(ctx) {
		// The transfer engine creates its resume checkpoint before the first
		// request. Do not leave a failed new download looking resumable to a
		// caller; an existing partial destination remains available for retry.
		_ = os.Remove(dstPath)
		_ = os.Remove(dstPath + ".syfon-download.json")
	}
	return err
}

// resumableRetryBoundarySource stops syfon's inner retry loop after a source
// error. The outer retry re-enters syfon with its checkpoint and partial file,
// allowing downloadSingle to request the range beginning at the saved offset.
type resumableRetryBoundarySource struct {
	sytransfer.ReadBackend
	expectedSize int64
}

func (s resumableRetryBoundarySource) GetReader(ctx context.Context, guid string) (io.ReadCloser, error) {
	body, err := s.ReadBackend.GetReader(ctx, guid)
	if err != nil {
		return nil, wrapResumableSourceFailure(err)
	}
	return &resumableRetryBoundaryBody{ReadCloser: body, remaining: s.expectedSize}, nil
}

func (s resumableRetryBoundarySource) GetRangeReader(ctx context.Context, guid string, offset, length int64) (io.ReadCloser, error) {
	body, err := s.ReadBackend.GetRangeReader(ctx, guid, offset, length)
	if err != nil {
		if errors.Is(err, sytransfer.ErrRangeIgnored) {
			return body, err
		}
		return nil, wrapResumableSourceFailure(err)
	}
	remaining := length
	if remaining <= 0 {
		remaining = s.expectedSize
	}
	return &resumableRetryBoundaryBody{ReadCloser: body, remaining: remaining}, nil
}

type resumableRetryBoundaryBody struct {
	io.ReadCloser
	remaining int64
}

func (b *resumableRetryBoundaryBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.remaining > 0 && n > 0 {
		b.remaining -= int64(n)
		if b.remaining < 0 {
			b.remaining = 0
		}
	}
	if errors.Is(err, io.EOF) && b.remaining > 0 {
		err = io.ErrUnexpectedEOF
	}
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, sytransfer.ErrRangeIgnored) {
		return n, err
	}
	return n, wrapResumableSourceFailure(err)
}

func (b *resumableRetryBoundaryBody) Close() error {
	if err := b.ReadCloser.Close(); err != nil {
		return wrapResumableSourceFailure(err)
	}
	return nil
}

type resumableSourceFailure struct {
	err       error
	retryable bool
}

func (e *resumableSourceFailure) Error() string { return e.err.Error() }

func (e *resumableSourceFailure) Unwrap() error { return e.err }

func wrapResumableSourceFailure(err error) error {
	if err == nil || errors.Is(err, sytransfer.ErrRangeIgnored) {
		return err
	}
	retryable := !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	var callbackErr progressCallbackFailure
	if errors.As(err, &callbackErr) {
		retryable = false
	}
	var responseErr *apierror.APIError
	if errors.As(err, &responseErr) && permanentDownloadStatus(responseErr.Status) {
		retryable = false
	}
	return sytransfer.NonRetryable(&resumableSourceFailure{err: err, retryable: retryable})
}

func resolvedCacheRoots(drsCtx *remoteruntime.GitContext, roots []string) []string {
	if len(roots) > 0 || drsCtx == nil || strings.TrimSpace(drsCtx.LFSObjectsRoot) == "" || strings.TrimSpace(drsCtx.RepositoryRoot) == "" {
		return roots
	}
	return []string{drsCtx.LFSObjectsRoot, drsCtx.RepositoryRoot}
}

func resolvedDownloadIdentity(oid string, obj *drsapi.DrsObject) string {
	for _, checksum := range obj.Checksums {
		if strings.EqualFold(strings.TrimSpace(checksum.Type), "sha256") {
			if value := strings.ToLower(strings.TrimSpace(checksum.Checksum)); value != "" {
				return "sha256:" + value
			}
		}
	}
	return strings.TrimSpace(oid)
}

func downloadGlobusResolved(ctx context.Context, drsCtx *remoteruntime.GitContext, accessURL, dstPath, oid string, obj *drsapi.DrsObject, cacheRoots ...string) error {
	if obj == nil {
		return fmt.Errorf("resolved DRS object is required")
	}
	download := GlobusDownload{OID: oid, CachePath: dstPath, Object: obj, AccessURL: accessURL}
	if len(cacheRoots) > 0 {
		download.ObjectsRoot = cacheRoots[0]
	}
	if len(cacheRoots) > 1 {
		download.RepositoryRoot = cacheRoots[1]
	}
	return DownloadGlobusBatch(ctx, drsCtx, []GlobusDownload{download})
}

func verifyGlobusDownload(dstPath, oid string, obj *drsapi.DrsObject, placeholder bool) error {
	info, err := os.Stat(dstPath)
	if err != nil {
		return fmt.Errorf("verify Globus download: %w", err)
	}
	if info.Size() != obj.Size {
		return fmt.Errorf("verify Globus download: size mismatch: expected %d, got %d", obj.Size, info.Size())
	}
	placeholder = placeholder || hasPlaceholderChecksum(obj, oid)
	want := ""
	if !placeholder {
		want = strings.ToLower(hash.NormalizeChecksum(oid))
		if decoded, err := hex.DecodeString(want); err != nil || len(decoded) != sha256.Size {
			want = ""
		}
	}
	if want == "" {
		for _, checksum := range obj.Checksums {
			checksumType := strings.ToLower(strings.TrimSpace(checksum.Type))
			if checksumType == "sha256" || checksumType == "sha-256" {
				want = strings.ToLower(hash.NormalizeChecksum(checksum.Checksum))
				break
			}
		}
	}
	if want == "" {
		return nil
	}
	f, err := os.Open(dstPath)
	if err != nil {
		return fmt.Errorf("verify Globus download: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("verify Globus download: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("verify Globus download: sha256 mismatch: expected %s, got %s", want, got)
	}
	return nil
}

func hasPlaceholderChecksum(obj *drsapi.DrsObject, oid string) bool {
	if obj == nil {
		return false
	}
	for _, checksum := range obj.Checksums {
		if strings.EqualFold(strings.TrimSpace(checksum.Type), "git-drs-placeholder") && drsobject.IsPlaceholderChecksumValue(checksum.Checksum, oid) {
			return true
		}
	}
	return false
}

type resolvedSource struct {
	requestor interface {
		Do(*http.Request) (*http.Response, error)
	}
	accessURLMu  sync.RWMutex
	accessURL    string
	headers      *[]string
	drsClient    *drsapi.ClientWithResponses
	objectID     string
	accessID     string
	expectedSize int64
	identity     string
}

type accessURLRequestor struct {
	request.HTTPDoer
	headers *[]string
}

func (r accessURLRequestor) Do(req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("download request is nil")
	}
	requestCopy := req.Clone(req.Context())
	if r.headers != nil {
		for _, header := range *r.headers {
			key, value, ok := strings.Cut(header, ":")
			if !ok || strings.TrimSpace(key) == "" {
				return nil, fmt.Errorf("invalid access URL header")
			}
			requestCopy.Header.Set(strings.TrimSpace(key), strings.TrimSpace(value))
		}
	}
	return r.HTTPDoer.Do(requestCopy)
}

func (s *resolvedSource) Name() string {
	return "resolved-url"
}

func (s *resolvedSource) Logger() sytransfer.TransferLogger {
	return sytransfer.NoOpLogger{}
}

func (s *resolvedSource) Stat(ctx context.Context, guid string) (*sytransfer.ObjectMetadata, error) {
	return &sytransfer.ObjectMetadata{
		Size:         s.expectedSize,
		AcceptRanges: s.expectedSize > 0,
		Provider:     "drs",
		Identity:     s.identity,
	}, nil
}

func (s *resolvedSource) GetReader(ctx context.Context, guid string) (io.ReadCloser, error) {
	return s.download(ctx, nil, nil)
}

func (s *resolvedSource) GetRangeReader(ctx context.Context, guid string, offset, length int64) (io.ReadCloser, error) {
	if length <= 0 {
		return s.download(ctx, nil, nil)
	}
	end := offset + length - 1
	return s.download(ctx, &offset, &end)
}

func (s *resolvedSource) download(ctx context.Context, start, end *int64) (io.ReadCloser, error) {
	accessURL, headers := s.currentAccess()
	requestor := accessURLRequestor{HTTPDoer: s.requestor, headers: headers}
	resp, err := sytransfer.GenericDownload(ctx, requestor, accessURL, start, end)
	if err != nil {
		return nil, err
	}
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && s.canRefreshAccessURL() {
		resp.Body.Close()
		accessURL, headers, err = s.refreshAccessURL(ctx, accessURL)
		if err != nil {
			return nil, fmt.Errorf("refresh DRS access URL: %w", err)
		}
		requestor = accessURLRequestor{HTTPDoer: s.requestor, headers: headers}
		resp, err = sytransfer.GenericDownload(ctx, requestor, accessURL, start, end)
		if err != nil {
			return nil, err
		}
	}
	if resp.StatusCode >= http.StatusBadRequest {
		err := sycommon.ResponseBodyError(resp, fmt.Sprintf("download from %s failed", accessURL))
		resp.Body.Close()
		if permanentDownloadStatus(resp.StatusCode) {
			return nil, sytransfer.NonRetryable(err)
		}
		return nil, err
	}
	if start != nil && resp.StatusCode == http.StatusOK {
		resp.Body.Close()
		return nil, sytransfer.ErrRangeIgnored
	}
	return resp.Body, nil
}

func (s *resolvedSource) canRefreshAccessURL() bool {
	return s.drsClient != nil && s.objectID != "" && s.accessID != ""
}

func (s *resolvedSource) refreshAccessURL(ctx context.Context, failedURL string) (string, *[]string, error) {
	s.accessURLMu.Lock()
	defer s.accessURLMu.Unlock()
	if s.accessURL != failedURL {
		return s.accessURL, cloneAccessHeaders(s.headers), nil
	}
	refreshed, err := getAccessURL(ctx, s.drsClient, s.objectID, s.accessID)
	if err != nil {
		return "", nil, err
	}
	refreshedURL := strings.TrimSpace(refreshed.Url)
	if refreshedURL == "" {
		return "", nil, fmt.Errorf("DRS access URL is empty")
	}
	s.accessURL = refreshedURL
	s.headers = cloneAccessHeaders(refreshed.Headers)
	return s.accessURL, cloneAccessHeaders(s.headers), nil
}

func (s *resolvedSource) currentAccess() (string, *[]string) {
	s.accessURLMu.RLock()
	defer s.accessURLMu.RUnlock()
	return s.accessURL, cloneAccessHeaders(s.headers)
}

func permanentDownloadStatus(status int) bool {
	return status >= http.StatusBadRequest && status < http.StatusInternalServerError &&
		status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}
