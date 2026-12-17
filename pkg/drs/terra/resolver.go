// Package terra resolves metadata and access URLs through Terra DRS Hub and AnVIL.
package terra

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/calypr/git-drs/pkg/drs/record"
	drsapi "github.com/calypr/syfon/apigen/drs"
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

type AccessMethod struct {
	Type      string          `json:"type"`
	AccessID  string          `json:"access_id,omitempty"`
	AccessURL *ResolvedAccess `json:"access_url,omitempty"`
}

type ResolvedObject struct {
	Contents      *[]json.RawMessage `json:"contents,omitempty"`
	InferredID    bool               `json:"-"`
	DRSURI        string
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Size          int64          `json:"size"`
	Checksums     []Checksum     `json:"checksums"`
	AccessMethods []AccessMethod `json:"access_methods"`
}

type Checksum = drsapi.Checksum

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
	fallback, err := NewAnVILWithClient(drsEndpoint, client)
	if err != nil {
		return nil, err
	}
	return NewTerraHubWithClient(endpoint, client, fallback)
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
func NewTerraHubWithClient(endpoint string, client *http.Client, fallback *AnVILResolver) (*TerraHubResolver, error) {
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
	return &TerraHubResolver{endpoint: u, client: resolverHTTPClient(client, u), fallback: fallback}, nil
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
		obj.InferredID = true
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
	u.RawPath = path.Join(u.EscapedPath(), "ga4gh", "drs", "v1")
	for _, part := range parts {
		u.RawPath += "/" + url.PathEscape(part)
	}
	u.Path, _ = url.PathUnescape(u.RawPath)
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

func (r *TerraHubResolver) AddFallbackAccess(ctx context.Context, drsURI string, obj *ResolvedObject) error {
	return r.addFallbackAccess(ctx, drsURI, obj, false)
}

// AddVerifiedFallbackAccess checks fallback metadata before using its access methods.
func (r *TerraHubResolver) AddVerifiedFallbackAccess(ctx context.Context, drsURI string, obj *ResolvedObject) error {
	return r.addFallbackAccess(ctx, drsURI, obj, true)
}

func (r *TerraHubResolver) addFallbackAccess(ctx context.Context, drsURI string, obj *ResolvedObject, verified bool) error {
	if r.fallback == nil {
		return nil
	}
	for _, method := range obj.AccessMethods {
		if method.AccessURL != nil && IsHTTPAccessURL(method.AccessURL.URL) {
			return nil
		}
	}
	direct, err := r.fallback.GetObject(ctx, drsURI)
	if err != nil {
		return fmt.Errorf("fetch fallback DRS object: %w", err)
	}
	if verified {
		if direct.ID != obj.ID || direct.Contents != nil || direct.InferredID {
			return errors.New("fallback DRS object identity mismatch")
		}
		expected, err := record.ContentSHA256(obj.Checksums)
		if err != nil {
			return err
		}
		actual, err := record.ContentSHA256(direct.Checksums)
		if err != nil {
			return err
		}
		if actual != expected {
			return errors.New("fallback DRS SHA-256 mismatch")
		}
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

func IsHTTPAccessURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil
}

// New selects Terra DRS Hub when configured, or the AnVIL DRS endpoint directly.
func New(ctx context.Context, endpoint, hubEndpoint string) (Resolver, error) {
	if hubEndpoint != "" {
		return NewTerraHub(ctx, hubEndpoint, endpoint)
	}
	return NewAnVIL(ctx, endpoint)
}
