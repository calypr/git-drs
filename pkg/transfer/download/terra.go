package download

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/calypr/git-drs/pkg/drs/terra"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/calypr/syfon/client/apierror"
	"github.com/go-git/go-billy/v5/osfs"
)

// TerraToCache serializes downloads to a destination, resumes partial data,
// and atomically promotes it. Neither the URL nor its headers are persisted.
func TerraToCache(ctx context.Context, r terra.Resolver, drsURI, destination string) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	// Preserve replacement of an existing destination, but reuse a file promoted
	// by another process while this caller was acquiring the lock.
	previous, err := os.Lstat(destination)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	// Resolve expiring URLs after taking ownership; retain the lock inode for waiters.
	lock, err := osfs.New(filepath.Dir(destination)).OpenFile(filepath.Base(destination)+".git-drs-partial.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := lock.Lock(); err != nil {
		return fmt.Errorf("lock AnVIL download: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if info, err := os.Lstat(destination); err == nil && info.Mode().IsRegular() && (previous == nil || !os.SameFile(previous, info)) {
		return nil
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	obj, err := r.GetObject(ctx, drsURI)
	if err != nil {
		return err
	}
	if cache.IsStagePath(destination) {
		if reused, err := reuseTerraStage(ctx, drsURI, destination, obj); err != nil || reused {
			return err
		}
	}
	var access *terra.ResolvedAccess
	var accessID string
	var accessErrors []string
	if hub, ok := r.(*terra.TerraHubResolver); ok {
		if err := hub.AddFallbackAccess(ctx, drsURI, obj); err != nil {
			accessErrors = append(accessErrors, err.Error())
		}
	}
	methods := append([]terra.AccessMethod(nil), obj.AccessMethods...)
	sort.SliceStable(methods, func(i, j int) bool {
		leftHTTP := methods[i].AccessURL != nil && terra.IsHTTPAccessURL(methods[i].AccessURL.URL)
		rightHTTP := methods[j].AccessURL != nil && terra.IsHTTPAccessURL(methods[j].AccessURL.URL)
		return leftHTTP && !rightHTTP
	})
	for _, method := range methods {
		rawURL := ""
		if method.AccessURL != nil {
			rawURL = method.AccessURL.URL
		}
		if strings.TrimSpace(method.AccessID) == "" && skipUnsupportedTerraAccessMethod(drsURI, method.Type, method.AccessID, rawURL) {
			continue
		}
		if method.AccessURL != nil && strings.TrimSpace(method.AccessURL.URL) != "" {
			if terra.IsHTTPAccessURL(method.AccessURL.URL) {
				access = method.AccessURL
			}
		}
		if access == nil && strings.TrimSpace(method.AccessID) != "" {
			access, err = r.GetAccess(ctx, drsURI, method.AccessID)
			if err != nil {
				accessErrors = append(accessErrors, fmt.Sprintf("access_id=%q: %v", method.AccessID, err))
				// A failed access-ID lookup must not hide later usable methods.
				access = nil
			} else {
				if skipUnsupportedTerraAccessMethod(drsURI, method.Type, method.AccessID, access.URL) || !terra.IsHTTPAccessURL(access.URL) {
					access = nil
				}
			}
		}
		if access != nil {
			accessID = strings.TrimSpace(method.AccessID)
			break
		}
	}
	if access == nil {
		methods := make([]string, 0, len(obj.AccessMethods))
		for _, method := range obj.AccessMethods {
			scheme := ""
			if method.AccessURL != nil {
				if u, err := url.Parse(strings.TrimSpace(method.AccessURL.URL)); err == nil {
					scheme = u.Scheme
				} else {
					scheme = "invalid"
				}
			}
			methods = append(methods, fmt.Sprintf("{type=%q access_id=%q url_scheme=%q}", method.Type, method.AccessID, scheme))
		}
		context := ""
		if _, hub := r.(*terra.TerraHubResolver); hub {
			context = fmt.Sprintf("; Terra DRS Hub returned no usable HTTP(S) accessUrl (GOOGLE_PROJECT=%q)", strings.TrimSpace(os.Getenv("GOOGLE_PROJECT")))
		}
		return fmt.Errorf("AnVIL DRS object has no supported HTTP(S) access method; access_methods=[%s]; access_errors=[%s]%s", strings.Join(methods, ", "), strings.Join(accessErrors, "; "), context)
	}
	client := *http.DefaultClient
	client.Transport = logger.ObserveHTTPTransport(client.Transport)
	_, err = drs.RetryRead(ctx, func() (struct{}, error) {
		err := downloadResolvedToCache(ctx, &client, obj, access, drsURI, destination)
		var response *apierror.APIError
		if accessID == "" || !errors.As(err, &response) ||
			(response.Status != http.StatusUnauthorized && response.Status != http.StatusForbidden) {
			return struct{}{}, err
		}
		fresh, err := r.GetAccess(ctx, drsURI, accessID)
		if err != nil {
			return struct{}{}, fmt.Errorf("refresh AnVIL download access: %w", err)
		}
		if fresh == nil || !terra.IsHTTPAccessURL(fresh.URL) {
			return struct{}{}, fmt.Errorf("AnVIL access refresh returned no usable HTTP(S) URL")
		}
		access = fresh
		return struct{}{}, downloadResolvedToCache(ctx, &client, obj, access, drsURI, destination)
	})
	return err
}

func downloadResolvedToCache(ctx context.Context, client *http.Client, obj *terra.ResolvedObject, access *terra.ResolvedAccess, oid, destination string) error {
	partialPath := destination + ".git-drs-partial"
	tmp, err := os.OpenFile(partialPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer tmp.Close()
	info, err := tmp.Stat()
	if err != nil {
		return err
	}
	offset := info.Size()
	if offset >= obj.Size {
		offset = 0
	}
	if offset == 0 {
		if err := tmp.Truncate(0); err != nil {
			return err
		}
	}
	checksums := newTerraHashes()
	hashers := checksums.writer()
	if offset > 0 {
		if _, err := io.Copy(hashers, io.NewSectionReader(tmp, 0, offset)); err != nil {
			return err
		}
	}
	if _, err := tmp.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, access.URL, nil)
	if err != nil {
		return err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	for _, header := range access.Headers {
		key, value, ok := strings.Cut(header, ":")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return fmt.Errorf("AnVIL resolver returned an invalid access header")
		}
		req.Header.Add(key, strings.TrimSpace(value))
	}
	resp, err := client.Do(req)
	if err != nil {
		var requestError *url.Error
		if errors.As(err, &requestError) {
			err = requestError.Err
		}
		return fmt.Errorf("AnVIL data download failed: %w", err)
	}
	defer resp.Body.Close()
	if offset > 0 && resp.StatusCode == http.StatusOK {
		if err := tmp.Truncate(0); err != nil {
			return err
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return err
		}
		checksums = newTerraHashes()
		hashers = checksums.writer()
		offset = 0
	}
	if offset > 0 && resp.StatusCode == http.StatusPartialContent {
		prefix := "bytes " + strconv.FormatInt(offset, 10) + "-"
		if !strings.HasPrefix(resp.Header.Get("Content-Range"), prefix) {
			return fmt.Errorf("AnVIL data download returned an unexpected content range")
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("AnVIL data download returned HTTP %d: %w", resp.StatusCode, &apierror.APIError{
			Status: resp.StatusCode, Headers: resp.Header,
		})
	}
	if offset == 0 && resp.StatusCode == http.StatusPartialContent {
		return fmt.Errorf("AnVIL data download returned a partial response without a range request")
	}
	_, copyErr := io.Copy(io.MultiWriter(tmp, hashers), resp.Body)
	if copyErr != nil {
		return fmt.Errorf("AnVIL data download interrupted: %w", copyErr)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	info, err = tmp.Stat()
	if err != nil {
		return err
	}
	if obj.Size >= 0 {
		if info.Size() < obj.Size {
			return fmt.Errorf("AnVIL data download incomplete at %d of %d bytes: %w", info.Size(), obj.Size, io.ErrUnexpectedEOF)
		}
		if info.Size() > obj.Size {
			return fmt.Errorf("AnVIL data size mismatch: expected %d, got %d", obj.Size, info.Size())
		}
	}
	checked, err := checksums.verify(obj.Checksums)
	if err != nil {
		if errors.Is(err, errTerraChecksumMismatch) {
			_ = os.Remove(partialPath)
		}
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cache.InstallDownload(partialPath, destination); err != nil {
		return err
	}
	if checked && cache.IsStagePath(destination) {
		// Rename changes ctime. Record the receipt against the installed inode.
		if installed, err := os.Stat(destination); err == nil && os.SameFile(info, installed) &&
			info.Size() == installed.Size() && info.ModTime().Equal(installed.ModTime()) {
			checksums.remember(oid, destination, installed)
		}
	}
	return nil
}

func reuseTerraStage(ctx context.Context, oid, path string, obj *terra.ResolvedObject) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && (!info.Mode().IsRegular() || info.Size() != obj.Size)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(obj.Checksums) == 0 || cache.IncompleteDownloadCheckpoint(path, -1) {
		return false, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	checksums := newTerraHashes()
	n, err := io.Copy(checksums.writer(), cancellableDownloadReader{ctx: ctx, Reader: file})
	if err != nil {
		return false, err
	}
	if n != info.Size() {
		return false, nil
	}
	checked, err := checksums.verify(obj.Checksums)
	if errors.Is(err, errTerraChecksumMismatch) {
		return false, nil
	}
	if err != nil || !checked {
		return false, err
	}
	changed, err := (cache.ObjectState{Info: info}).Changed(path)
	if err != nil || changed {
		return false, err
	}
	checksums.remember(oid, path, info)
	return true, nil
}

type terraHashes struct {
	sha256 hash.Hash
	md5    hash.Hash
	crc32c hash.Hash
}

func newTerraHashes() terraHashes {
	return terraHashes{sha256.New(), md5.New(), crc32.New(crc32.MakeTable(crc32.Castagnoli))}
}

func (h terraHashes) writer() io.Writer {
	return io.MultiWriter(h.sha256, h.md5, h.crc32c)
}

func (h terraHashes) remember(oid, path string, info os.FileInfo) {
	object := cache.Object{OID: oid, Size: info.Size(), SHA256: hex.EncodeToString(h.sha256.Sum(nil))}
	object.RememberVerified(path, info)
}

var errTerraChecksumMismatch = errors.New("AnVIL data checksum mismatch")

func (h terraHashes) verify(checksums []terra.Checksum) (bool, error) {
	checked := false
	for _, checksum := range checksums {
		checksumType := strings.ToLower(strings.TrimSpace(checksum.Type))
		var hasher hash.Hash
		switch checksumType {
		case "sha256", "sha-256":
			hasher = h.sha256
		case "md5":
			hasher = h.md5
		case "crc32c":
			hasher = h.crc32c
		default:
			continue
		}
		expected := strings.TrimSpace(checksum.Checksum)
		if prefix, value, ok := strings.Cut(expected, ":"); ok {
			prefix = strings.ToLower(strings.TrimSpace(prefix))
			if prefix == checksumType ||
				((checksumType == "sha256" || checksumType == "sha-256") && (prefix == "sha256" || prefix == "sha-256")) {
				expected = strings.TrimSpace(value)
			}
		}
		expectedBytes, decodeErr := hex.DecodeString(expected)
		if decodeErr != nil || len(expectedBytes) != hasher.Size() {
			return false, fmt.Errorf("AnVIL DRS object has an invalid %s checksum", checksumType)
		}
		actual := hasher.Sum(nil)
		if subtle.ConstantTimeCompare(actual, expectedBytes) != 1 {
			return false, fmt.Errorf("%w for %s", errTerraChecksumMismatch, checksumType)
		}
		checked = true
	}
	return checked, nil
}

func skipUnsupportedTerraAccessMethod(oid, methodType, accessID, rawURL string) bool {
	scheme := unsupportedAccessScheme(rawURL)
	if scheme == "" {
		return false
	}
	logger.InfoFile("Skipping unsupported access method", "oid", oid, "method_type", methodType,
		"url_scheme", scheme, "access_id", accessID, "reason", "native cloud downloads are not supported")
	return true
}
