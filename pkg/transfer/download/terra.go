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
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/calypr/syfon/client/apierror"
	"github.com/go-git/go-billy/v5/osfs"
)

// TerraToCache serializes downloads to a destination, resumes partial data,
// and atomically promotes it. Neither the URL nor its headers are persisted.
func TerraToCache(ctx context.Context, r terra.Resolver, drsURI, destination string) error {
	return terraToCache(ctx, r, drsURI, destination, nil)
}

func terraToCache(ctx context.Context, r terra.Resolver, drsURI, destination string, verified *terra.ResolvedObject) error {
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
	var obj *terra.ResolvedObject
	if verified != nil {
		// The same mapping can serve more than one destination in a batch.
		copy := *verified
		copy.AccessMethods = append([]terra.AccessMethod(nil), verified.AccessMethods...)
		copy.Checksums = append([]terra.Checksum(nil), verified.Checksums...)
		obj = &copy
	} else {
		obj, err = r.GetObject(ctx, drsURI)
		if err != nil {
			return err
		}
	}
	var access *terra.ResolvedAccess
	var accessID string
	var accessErrors []string
	if hub, ok := r.(*terra.TerraHubResolver); ok {
		if verified != nil {
			if err := hub.AddVerifiedFallbackAccess(ctx, drsURI, obj); err != nil {
				return err
			}
		} else if err := hub.AddFallbackAccess(ctx, drsURI, obj); err != nil {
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
		err := downloadResolvedToCache(ctx, &client, obj, access, destination)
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
		return struct{}{}, downloadResolvedToCache(ctx, &client, obj, access, destination)
	})
	return err
}

func downloadResolvedToCache(ctx context.Context, client *http.Client, obj *terra.ResolvedObject, access *terra.ResolvedAccess, destination string) error {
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
	shaHasher := sha256.New()
	md5Hasher := md5.New()
	crcHasher := crc32.New(crc32.MakeTable(crc32.Castagnoli))
	hashers := io.MultiWriter(shaHasher, md5Hasher, crcHasher)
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
		shaHasher.Reset()
		md5Hasher.Reset()
		crcHasher.Reset()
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
	if obj.Size >= 0 {
		info, statErr := tmp.Stat()
		if statErr != nil {
			return statErr
		}
		if info.Size() < obj.Size {
			return fmt.Errorf("AnVIL data download incomplete at %d of %d bytes: %w", info.Size(), obj.Size, io.ErrUnexpectedEOF)
		}
		if info.Size() > obj.Size {
			return fmt.Errorf("AnVIL data size mismatch: expected %d, got %d", obj.Size, info.Size())
		}
	}
	for _, checksum := range obj.Checksums {
		checksumType := strings.ToLower(strings.TrimSpace(checksum.Type))
		var hasher hash.Hash
		switch checksumType {
		case "sha256", "sha-256":
			hasher = shaHasher
		case "md5":
			hasher = md5Hasher
		case "crc32c":
			hasher = crcHasher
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
			return fmt.Errorf("AnVIL DRS object has an invalid %s checksum", checksumType)
		}
		actual := hasher.Sum(nil)
		if subtle.ConstantTimeCompare(actual, expectedBytes) != 1 {
			_ = os.Remove(partialPath)
			return fmt.Errorf("AnVIL data checksum mismatch for %s", checksumType)
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(partialPath, destination)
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
