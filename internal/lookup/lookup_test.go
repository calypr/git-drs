package lookup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/calypr/git-drs/internal/remoteruntime"
	drsapi "github.com/calypr/syfon/apigen/drs"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	syclient "github.com/calypr/syfon/client"
)

type lookupRoundTripFunc func(*http.Request) (*http.Response, error)

func (f lookupRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGetObjectBillingProject(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"unset", "", ""},
		{"empty", "", ""},
		{"whitespace", " \t\n", ""},
		{"trimmed", " requester-billing-project \n", "requester-billing-project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_PROJECT", "initial-project")
			requests := 0
			client, err := syclient.New("http://example.test", syclient.WithBearerToken("fixture-token"), syclient.WithHTTPClient(&http.Client{Transport: lookupRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.Method != http.MethodGet || req.URL.Path != "/ga4gh/drs/v1/objects/object-1" {
					t.Errorf("unexpected object request: %s %s", req.Method, req.URL.Path)
				}
				if got := req.Header.Get("x-user-project"); got != tc.want {
					t.Errorf("x-user-project = %q, want %q", got, tc.want)
				}
				if got := req.Header.Get("Authorization"); got != "Bearer fixture-token" {
					t.Errorf("Authorization = %q, want fixture bearer token", got)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"object-1","size":4}`)), Request: req}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("GOOGLE_PROJECT", tc.value)
			if tc.name == "unset" {
				if err := os.Unsetenv("GOOGLE_PROJECT"); err != nil {
					t.Fatal(err)
				}
			}
			obj, err := GetObject(t.Context(), client, "object-1")
			if err != nil || obj.Id != "object-1" || obj.Size != 4 || requests != 1 {
				t.Fatalf("object = %+v, error = %v, requests = %d", obj, err, requests)
			}
		})
	}
}

func TestObjectsByHashesForScopeUsesOneBulkRequestAndFiltersByScope(t *testing.T) {
	t.Parallel()

	projectAccessID := "s3-project"
	orgAccessID := "s3-org"
	projectMethods := []drsapi.AccessMethod{{
		Type:     drsapi.AccessMethodTypeS3,
		AccessId: &projectAccessID,
	}}
	orgMethods := []drsapi.AccessMethod{{
		Type:     drsapi.AccessMethodTypeS3,
		AccessId: &orgAccessID,
	}}
	otherMethods := []drsapi.AccessMethod{{
		Type: drsapi.AccessMethodTypeS3,
	}}
	projectControlled := []string{"/organization/org1/project/proj1"}
	orgControlled := []string{"/organization/org1"}
	otherControlled := []string{"/organization/other/project/proj"}
	abcHashes := internalapi.HashInfo{"sha256": "abc"}
	defHashes := internalapi.HashInfo{"sha256": "def"}
	temporaryHashes := internalapi.HashInfo{"git-drs-placeholder": "temporary"}
	checksumResponse := struct {
		Results map[string][]internalapi.InternalRecord `json:"results"`
	}{Results: map[string][]internalapi.InternalRecord{
		"abc": {
			{Did: "obj-project", ControlledAccess: &projectControlled, Hashes: &abcHashes, AccessMethods: &projectMethods},
			{Did: "obj-org", ControlledAccess: &orgControlled, Hashes: &abcHashes, AccessMethods: &orgMethods},
		},
		"def": {
			{Did: "obj-other", ControlledAccess: &otherControlled, Hashes: &defHashes, AccessMethods: &otherMethods},
		},
		"temporary": {
			{Did: "obj-placeholder", ControlledAccess: &projectControlled, Hashes: &temporaryHashes, AccessMethods: &projectMethods},
		},
	}}
	checksumBody, err := json.Marshal(checksumResponse)
	if err != nil {
		t.Fatalf("marshal checksum response: %v", err)
	}

	requests := 0
	httpClient := &http.Client{Transport: lookupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Method != http.MethodPost || r.URL.Path != "/index/bulk/hashes" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			return nil, io.EOF
		}
		var request internalapi.BulkHashesRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode bulk request: %v", err)
			return nil, err
		}
		if want := []string{"abc", "def", "temporary"}; !reflect.DeepEqual(request.Hashes, want) {
			t.Errorf("bulk hashes = %v, want %v", request.Hashes, want)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(string(checksumBody))),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	})}

	raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("syclient.New: %v", err)
	}
	client := raw
	ctx := &remoteruntime.GitContext{Client: client, Organization: "org1", ProjectId: "proj1"}

	got, err := ObjectsByHashesForScope(context.Background(), ctx, []string{"sha256:abc", "sha256:def", "abc", "temporary"})
	if err != nil {
		t.Fatalf("ObjectsByHashesForScope returned error: %v", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want one bulk request", requests)
	}
	if len(got["sha256:abc"]) != 2 {
		t.Fatalf("expected project and org-wide matches for abc, got %+v", got["sha256:abc"])
	}
	if len(got["sha256:def"]) != 0 {
		t.Fatalf("expected non-matching scope to be filtered, got %+v", got["sha256:def"])
	}
	if records := got["temporary"]; len(records) != 1 || records[0].Checksums[0].Type != "git-drs-placeholder" {
		t.Fatalf("expected placeholder checksum record, got %+v", records)
	}
}

func TestObjectsByHashFallsBackToPlaceholderChecksumQuery(t *testing.T) {
	t.Parallel()

	oid := strings.Repeat("a", 64)
	placeholderValue := "git-drs-placeholder/" + oid
	placeholderHashes := internalapi.HashInfo{"git-drs-placeholder": placeholderValue}
	requests := 0
	httpClient := &http.Client{Transport: lookupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		var request internalapi.BulkHashesRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		var body string
		switch requests {
		case 1:
			if !reflect.DeepEqual(request.Hashes, []string{oid}) {
				t.Errorf("initial hashes = %v, want [%s]", request.Hashes, oid)
			}
			body = `{"results":{"` + oid + `":[]}}`
		case 2:
			if !reflect.DeepEqual(request.Hashes, []string{placeholderValue}) {
				t.Errorf("fallback hashes = %v, want [%s]", request.Hashes, placeholderValue)
			}
			response, err := json.Marshal(map[string]any{
				"results": map[string][]internalapi.InternalRecord{
					placeholderValue: {{Did: "placeholder-object", Hashes: &placeholderHashes}},
				},
			})
			if err != nil {
				return nil, err
			}
			body = string(response)
		default:
			t.Errorf("unexpected request %d", requests)
			return nil, io.EOF
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	})}

	raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("syclient.New: %v", err)
	}
	objects, err := ObjectsByHash(context.Background(), &remoteruntime.GitContext{Client: raw}, oid)
	if err != nil {
		t.Fatalf("ObjectsByHash returned error: %v", err)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want two bulk requests", requests)
	}
	if len(objects) != 1 || objects[0].Id != "placeholder-object" {
		t.Fatalf("placeholder lookup = %+v, want placeholder-object", objects)
	}
}

func TestMissingSHA256ForScopeUsesProjectScopedEndpoint(t *testing.T) {
	t.Parallel()
	var gotRequest struct {
		Organization string   `json:"organization"`
		Project      string   `json:"project"`
		SHA256       []string `json:"sha256"`
	}
	httpClient := &http.Client{Transport: lookupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.Path != "/index/bulk/sha256/missing" {
			return nil, fmt.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotRequest); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"checked":2,"missing_sha256":["missing"]}`)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	})}
	raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("syclient.New: %v", err)
	}
	client := raw
	ctx := &remoteruntime.GitContext{Client: client, Organization: "org", ProjectId: "project"}

	missing, err := MissingSHA256ForScope(context.Background(), ctx, []string{"present", "missing"})
	if err != nil {
		t.Fatalf("MissingSHA256ForScope returned error: %v", err)
	}
	if !slices.Equal(missing, []string{"missing"}) {
		t.Fatalf("unexpected missing values: %v", missing)
	}
	if gotRequest.Organization != "org" || gotRequest.Project != "project" || !slices.Equal(gotRequest.SHA256, []string{"present", "missing"}) {
		t.Fatalf("unexpected request payload: %+v", gotRequest)
	}
}

func TestMissingSHA256ForScopeReportsUnsupportedServer(t *testing.T) {
	t.Parallel()
	httpClient := &http.Client{Transport: lookupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader("not found")),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})}
	raw, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("syclient.New: %v", err)
	}
	_, err = MissingSHA256ForScope(context.Background(), &remoteruntime.GitContext{Client: raw, Organization: "org", ProjectId: "project"}, []string{"oid"})
	if !errors.Is(err, ErrBulkMissingSHA256Unsupported) {
		t.Fatalf("expected unsupported endpoint error, got %v", err)
	}
}

func TestMissingSHA256ForScopeRejectsIncompleteOrUnrequestedResults(t *testing.T) {
	requested := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{name: "incomplete checked count", body: `{"checked":0,"missing_sha256":[]}`, want: "checked 0"},
		{name: "unrequested missing checksum", body: `{"checked":2,"missing_sha256":["` + strings.Repeat("c", 64) + `"]}`, want: "unrequested checksum"},
		{name: "missing subset omitted", body: `{"checked":2}`, want: "omitted missing_sha256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpClient := &http.Client{Transport: lookupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Request:    r,
				}, nil
			})}
			client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
			if err != nil {
				t.Fatal(err)
			}
			_, err = MissingSHA256ForScope(context.Background(), &remoteruntime.GitContext{Client: client, Organization: "org", ProjectId: "project"}, requested)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("MissingSHA256ForScope error = %v, want text %q", err, tc.want)
			}
		})
	}
}
