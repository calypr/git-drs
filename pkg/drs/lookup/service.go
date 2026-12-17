package lookup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var ErrNoServiceInfo = errors.New("DRS service-info returned 404 Not Found")

func ServiceInfo(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	serviceInfoURL, err := drsServiceInfoURL(endpoint)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serviceInfoURL, nil)
	if err != nil {
		return "", err
	}
	// Discovery must describe the configured endpoint, so never follow redirects.
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := direct.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", ErrNoServiceInfo
	}
	serviceInfo, readErr := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if len(serviceInfo) > 1<<20 {
		return "", fmt.Errorf("DRS service-info response too large")
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("DRS service-info returned %s", resp.Status)
	}
	if readErr != nil {
		return "", readErr
	}
	return strings.TrimSpace(string(serviceInfo)), nil
}

func drsServiceInfoURL(endpoint string) (string, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return "", fmt.Errorf("DRS endpoint is empty")
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	if parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil {
		return "", fmt.Errorf("DRS endpoint must be an absolute URL without credentials")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/ga4gh/drs/v1/service-info"
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}
