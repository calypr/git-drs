// Package resolver provides provider-neutral DRS metadata and access resolution.
package resolver

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/calypr/git-drs/internal/drslog"
	"github.com/calypr/git-drs/internal/drsobject"
	"github.com/calypr/git-drs/internal/retry"
	"github.com/calypr/syfon/client/apierror"
	"github.com/go-git/go-billy/v5/osfs"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

var (
	ErrCredentials  = errors.New("google application default credentials are unavailable")
	ErrUnauthorized = errors.New("not authorized to access AnVIL DRS object")
	ErrNotFound     = errors.New("AnVIL DRS object not found")
)

type Resolver interface {
	GetObject(context.Context, string) (*ResolvedObject, error)
	GetAccess(context.Context, string, string) (*ResolvedAccess, error)
}

// DownloadToCache serializes downloads to a destination, resumes partial data,
// and atomically promotes it. Neither the URL nor its headers are persisted.
func DownloadToCache(ctx context.Context, r Resolver, drsURI, destination string) error {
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
	var access *ResolvedAccess
	var accessID string
	var accessErrors []string
	if hub, ok := r.(*TerraHubResolver); ok {
		if err := hub.addDownloadMethods(ctx, drsURI, obj); err != nil {
			accessErrors = append(accessErrors, err.Error())
		}
	}
	methods := append([]AccessMethod(nil), obj.AccessMethods...)
	sort.SliceStable(methods, func(i, j int) bool {
		leftHTTP := methods[i].AccessURL != nil && isHTTPAccessURL(methods[i].AccessURL.URL)
		rightHTTP := methods[j].AccessURL != nil && isHTTPAccessURL(methods[j].AccessURL.URL)
		return leftHTTP && !rightHTTP
	})
	for _, method := range methods {
		rawURL := ""
		if method.AccessURL != nil {
			rawURL = method.AccessURL.URL
		}
		if strings.TrimSpace(method.AccessID) == "" && skipUnsupportedAccessMethod(drsURI, method.Type, method.AccessID, rawURL) {
			continue
		}
		if method.AccessURL != nil && strings.TrimSpace(method.AccessURL.URL) != "" {
			if isHTTPAccessURL(method.AccessURL.URL) {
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
				if skipUnsupportedAccessMethod(drsURI, method.Type, method.AccessID, access.URL) || !isHTTPAccessURL(access.URL) {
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
		if _, hub := r.(*TerraHubResolver); hub {
			context = fmt.Sprintf("; Terra DRS Hub returned no usable HTTP(S) accessUrl (GOOGLE_PROJECT=%q)", strings.TrimSpace(os.Getenv("GOOGLE_PROJECT")))
		}
		return fmt.Errorf("AnVIL DRS object has no supported HTTP(S) access method; access_methods=[%s]; access_errors=[%s]%s", strings.Join(methods, ", "), strings.Join(accessErrors, "; "), context)
	}
	client := *http.DefaultClient
	client.Transport = drslog.ObserveHTTPTransport(client.Transport)
	_, err = retry.Read(ctx, func() (struct{}, error) {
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
		if fresh == nil || !isHTTPAccessURL(fresh.URL) {
			return struct{}{}, fmt.Errorf("AnVIL access refresh returned no usable HTTP(S) URL")
		}
		access = fresh
		return struct{}{}, downloadResolvedToCache(ctx, &client, obj, access, destination)
	})
	return err
}

func downloadResolvedToCache(ctx context.Context, client *http.Client, obj *ResolvedObject, access *ResolvedAccess, destination string) error {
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

func isHTTPAccessURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil
}

func skipUnsupportedAccessMethod(oid, methodType, accessID, rawURL string) bool {
	scheme := drsobject.UnsupportedAccessScheme(rawURL)
	if scheme == "" {
		return false
	}
	drslog.InfoFile("Skipping unsupported access method", "oid", oid, "method_type", methodType,
		"url_scheme", scheme, "access_id", accessID, "reason", "native cloud downloads are not supported")
	return true
}

type AccessMethod struct {
	Type      string          `json:"type"`
	AccessID  string          `json:"access_id,omitempty"`
	AccessURL *ResolvedAccess `json:"access_url,omitempty"`
}

type ResolvedObject struct {
	DRSURI        string
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Size          int64          `json:"size"`
	Checksums     []Checksum     `json:"checksums"`
	AccessMethods []AccessMethod `json:"access_methods"`
}

type Checksum struct {
	Type     string `json:"type"`
	Checksum string `json:"checksum"`
}

type ResolvedAccess struct {
	URL     string   `json:"url"`
	Headers []string `json:"headers"`
}

// AnVILResolver routes every DRS authority through the configured trusted
// Terra/AnVIL resolver endpoint. Authorization is attached only by the HTTP
// client created for that endpoint; access URLs are returned ephemerally.
type AnVILResolver struct {
	endpoint *url.URL
	client   *http.Client
}

type TerraHubResolver struct {
	endpoint *url.URL
	client   *http.Client
	fallback *AnVILResolver
}

func NewAnVIL(ctx context.Context, endpoint string) (*AnVILResolver, error) {
	if _, err := trustedEndpoint(endpoint); err != nil {
		return nil, err
	}
	creds, err := google.FindDefaultCredentials(ctx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, fmt.Errorf("%w: run `gcloud auth application-default login`: %v", ErrCredentials, err)
	}
	return NewAnVILWithClient(endpoint, &http.Client{Transport: &oauth2.Transport{Base: http.DefaultTransport, Source: creds.TokenSource}})
}

// NewTerraHub creates a resolver for Terra DRS Hub using Google ADC for its
// bearer token. Hub then forwards that token to the selected DRS provider.
func NewTerraHub(ctx context.Context, endpoint, drsEndpoint string) (*TerraHubResolver, error) {
	if _, err := trustedTerraHubEndpoint(endpoint); err != nil {
		return nil, err
	}
	creds, err := google.FindDefaultCredentials(ctx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, fmt.Errorf("%w: run `gcloud auth application-default login`: %v", ErrCredentials, err)
	}

	client := &http.Client{
		Transport: &oauth2.Transport{Base: http.DefaultTransport, Source: creds.TokenSource},
	}
	hub, err := NewTerraHubWithClient(endpoint, client)
	if err != nil {
		return nil, err
	}
	hub.fallback, err = NewAnVILWithClient(drsEndpoint, client)
	if err != nil {
		return nil, err
	}
	return hub, nil
}

// Each resolver owns its redirect policy, even when Hub and its fallback share a transport.
func resolverHTTPClient(client *http.Client, origin *url.URL) *http.Client {
	bound := *client
	bound.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if origin.Scheme != "https" || req.URL.Scheme != "https" || req.URL.User != nil ||
			!strings.EqualFold(req.URL.Hostname(), origin.Hostname()) || httpsPort(req.URL) != httpsPort(origin) {
			return http.ErrUseLastResponse
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &bound
}

func httpsPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	return "443"
}

// NewTerraHubWithClient uses a caller-supplied client. Plain HTTP is accepted
// only for loopback endpoints so tests can exercise a local Hub instance.
func NewTerraHubWithClient(endpoint string, client *http.Client) (*TerraHubResolver, error) {
	u, err := trustedTerraHubEndpoint(endpoint)
	if err != nil {
		u, err = trustedLoopbackEndpoint(endpoint)
	}
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, fmt.Errorf("Terra DRS Hub HTTP client is required")
	}
	return &TerraHubResolver{endpoint: u, client: resolverHTTPClient(client, u)}, nil
}

func trustedTerraHubEndpoint(endpoint string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid Terra DRS Hub endpoint")
	}
	return u, nil
}

// NewAnVILWithClient uses a caller-supplied HTTP client for a trusted HTTPS
// resolver endpoint. The caller is responsible for attaching authentication.
func NewAnVILWithClient(endpoint string, client *http.Client) (*AnVILResolver, error) {
	u, err := trustedEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, fmt.Errorf("AnVIL resolver HTTP client is required")
	}
	return &AnVILResolver{endpoint: u, client: resolverHTTPClient(client, u)}, nil
}

func trustedEndpoint(endpoint string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" || u.Scheme != "https" || u.User != nil {
		return nil, fmt.Errorf("invalid AnVIL resolver endpoint")
	}
	return u, nil
}

func trustedLoopbackEndpoint(endpoint string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid Terra DRS Hub endpoint")
	}
	host := u.Hostname()
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return nil, fmt.Errorf("invalid Terra DRS Hub endpoint")
	}
	return u, nil
}

func NormalizeDRSURI(raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	// DRS compact identifiers use a colon between the authority and object ID
	// (for example, drs://drs.anv0:v2_...). net/url interprets that colon as
	// the beginning of a port and rejects the URI before we can extract the ID.
	if len(trimmed) >= len("drs://") && strings.EqualFold(trimmed[:len("drs://")], "drs://") {
		remainder := trimmed[len("drs://"):]
		if separator := strings.IndexByte(remainder, ':'); separator >= 0 && !strings.Contains(remainder[:separator], "/") {
			authority, escapedID := remainder[:separator], remainder[separator+1:]
			authorityURL, authorityErr := url.Parse("https://" + authority)
			id, idErr := url.PathUnescape(escapedID)
			if authorityErr != nil || authorityURL.Host != authority || authorityURL.Hostname() == "" || authorityURL.User != nil ||
				strings.ContainsAny(escapedID, "?#/") {
				return "", "", fmt.Errorf("invalid DRS URI %q", raw)
			}
			if idErr != nil || strings.TrimSpace(id) == "" {
				return "", "", fmt.Errorf("invalid DRS URI %q: object ID is required", raw)
			}
			return "drs://" + strings.ToLower(authority) + ":" + escapedID, id, nil
		}
	}

	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "drs") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", fmt.Errorf("invalid DRS URI %q", raw)
	}
	id, err := url.PathUnescape(strings.TrimPrefix(u.EscapedPath(), "/"))
	if err != nil || strings.TrimSpace(id) == "" {
		return "", "", fmt.Errorf("invalid DRS URI %q: object ID is required", raw)
	}
	u.Scheme = "drs"
	u.Host = strings.ToLower(u.Host)
	return u.String(), id, nil
}

func (r *AnVILResolver) GetObject(ctx context.Context, drsURI string) (*ResolvedObject, error) {
	canonical, id, err := NormalizeDRSURI(drsURI)
	if err != nil {
		return nil, err
	}
	var obj ResolvedObject
	if err := r.getJSON(ctx, r.apiURL("objects", id), &obj); err != nil {
		return nil, err
	}
	obj.DRSURI = canonical
	if obj.ID == "" {
		obj.ID = id
	}
	return &obj, nil
}

func (r *AnVILResolver) GetAccess(ctx context.Context, drsURI, accessID string) (*ResolvedAccess, error) {
	_, id, err := NormalizeDRSURI(drsURI)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(accessID) == "" {
		return nil, fmt.Errorf("access ID is required")
	}
	var access ResolvedAccess
	if err := r.getJSON(ctx, r.apiURL("objects", id, "access", accessID), &access); err != nil {
		return nil, err
	}
	if strings.TrimSpace(access.URL) == "" {
		return nil, fmt.Errorf("AnVIL resolver returned an empty access URL")
	}
	return &access, nil
}

func (r *AnVILResolver) apiURL(parts ...string) string {
	u := *r.endpoint
	segments := append([]string{u.Path, "ga4gh", "drs", "v1"}, parts...)
	u.Path = path.Join(segments...)
	return u.String()
}

func (r *AnVILResolver) getJSON(ctx context.Context, endpoint string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if userProject := strings.TrimSpace(os.Getenv("GOOGLE_PROJECT")); userProject != "" {
		req.Header.Set("x-user-project", userProject)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("AnVIL resolver unavailable: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrUnauthorized
	case http.StatusNotFound:
		return ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("AnVIL resolver returned HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(dst); err != nil {
		return fmt.Errorf("decode AnVIL resolver response: %w", err)
	}
	return nil
}

type terraHubRequest struct {
	URL         string   `json:"url"`
	Fields      []string `json:"fields"`
	UserProject string   `json:"userProject,omitempty"`
}

type terraHubResponse struct {
	Name      string            `json:"name"`
	FileName  string            `json:"fileName"`
	GSURI     string            `json:"gsUri"`
	Size      int64             `json:"size"`
	Hashes    map[string]string `json:"hashes"`
	AccessURL *struct {
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	} `json:"accessUrl"`
}

// GetObject resolves metadata through Terra DRS Hub. Downloads can also inspect
// the configured DRS endpoint when Hub returns no usable HTTP(S) URL.
func (r *TerraHubResolver) GetObject(ctx context.Context, drsURI string) (*ResolvedObject, error) {
	canonical, id, err := NormalizeDRSURI(drsURI)
	if err != nil {
		return nil, err
	}
	userProject := strings.TrimSpace(os.Getenv("GOOGLE_PROJECT"))
	body, err := json.Marshal(terraHubRequest{
		URL:         canonical,
		Fields:      []string{"size", "fileName", "hashes", "accessUrl", "gsUri"},
		UserProject: userProject,
	})
	if err != nil {
		return nil, err
	}
	u := *r.endpoint
	u.Path = path.Join(u.Path, "api", "v4", "drs", "resolve")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Terra DRS Hub unavailable: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, ErrUnauthorized
	case http.StatusNotFound:
		return nil, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("Terra DRS Hub returned HTTP %d", resp.StatusCode)
	}
	var metadata terraHubResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&metadata); err != nil {
		return nil, fmt.Errorf("decode Terra DRS Hub response: %w", err)
	}
	if metadata.Size < 0 {
		return nil, fmt.Errorf("Terra DRS Hub returned an invalid object size")
	}
	checksums := make([]Checksum, 0, len(metadata.Hashes))
	for kind, checksum := range metadata.Hashes {
		checksums = append(checksums, Checksum{Type: kind, Checksum: checksum})
	}
	sort.Slice(checksums, func(i, j int) bool { return checksums[i].Type < checksums[j].Type })
	name := metadata.FileName
	if name == "" {
		name = metadata.Name
	}
	obj := &ResolvedObject{DRSURI: canonical, ID: id, Name: name, Size: metadata.Size, Checksums: checksums}
	if metadata.AccessURL != nil && strings.TrimSpace(metadata.AccessURL.URL) != "" {
		headerNames := make([]string, 0, len(metadata.AccessURL.Headers))
		for key := range metadata.AccessURL.Headers {
			headerNames = append(headerNames, key)
		}
		sort.Strings(headerNames)
		headers := make([]string, 0, len(headerNames))
		for _, key := range headerNames {
			headers = append(headers, key+": "+metadata.AccessURL.Headers[key])
		}
		obj.AccessMethods = []AccessMethod{{AccessURL: &ResolvedAccess{URL: metadata.AccessURL.URL, Headers: headers}}}
	}
	if strings.TrimSpace(metadata.GSURI) != "" {
		obj.AccessMethods = append(obj.AccessMethods, AccessMethod{Type: "gs", AccessURL: &ResolvedAccess{URL: metadata.GSURI}})
	}
	return obj, nil
}

func (r *TerraHubResolver) addDownloadMethods(ctx context.Context, drsURI string, obj *ResolvedObject) error {
	if r.fallback == nil {
		return nil
	}
	for _, method := range obj.AccessMethods {
		if method.AccessURL != nil && isHTTPAccessURL(method.AccessURL.URL) {
			return nil
		}
	}
	direct, err := r.fallback.GetObject(ctx, drsURI)
	if err != nil {
		return fmt.Errorf("fetch fallback DRS object: %w", err)
	}
	obj.AccessMethods = append(obj.AccessMethods, direct.AccessMethods...)
	obj.Checksums = append(obj.Checksums, direct.Checksums...)
	return nil
}

func (r *TerraHubResolver) GetAccess(ctx context.Context, drsURI, accessID string) (*ResolvedAccess, error) {
	if r.fallback != nil {
		return r.fallback.GetAccess(ctx, drsURI, accessID)
	}
	return nil, fmt.Errorf("Terra DRS Hub resolves access URLs with object metadata")
}
