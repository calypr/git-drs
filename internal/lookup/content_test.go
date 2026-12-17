package lookup

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/calypr/git-drs/internal/drsobject"
	"github.com/calypr/git-drs/internal/remoteruntime"
	drsapi "github.com/calypr/syfon/apigen/drs"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	syclient "github.com/calypr/syfon/client"
	"github.com/stretchr/testify/require"
)

const header = "sha256\tdrs_uri\n"

var sumA = strings.Repeat("a", 64)
var sumB = strings.Repeat("b", 64)

func TestMapping(t *testing.T) {
	scope := Scope{Endpoint: "https://example.org/base", Prefix: "drs.anv0"}
	good := sumA + "\tdrs://example.org/Ab%2Fc\n"
	parse := func(data string) (map[string][]string, error) {
		return parseTable(t.Context(), scope, strings.NewReader(data))
	}
	got, err := parse("extra\tdrs_uri\tsha256\nignored\tdrs://EXAMPLE.org/Ab%2Fc\t sha256:" + strings.ToUpper(sumA) + " \n")
	require.NoError(t, err)
	require.Equal(t, []string{"drs://example.org/Ab%2Fc"}, got[sumA])
	got, err = parse(header + good + good + sumA + "\tdrs://drs.anv0:ID\n")
	require.NoError(t, err)
	require.Len(t, got[sumA], 2)
	for _, bad := range []string{
		"drs_uri\tdrs_uri\tsha256\n" + good,
		"", header, "sha256\tsha256\tdrs_uri\n" + good, "sha256\tother\n" + good,
		header + good + "onlyone", header + good + sumB + "\tdrs://example.org/Ab%2Fc",
		header + strings.Repeat("X", maxRowBytes+1),
		header + strings.Repeat("x", 64) + "\tdrs://example.org/id",
		header + "42\tdrs://example.org/id",
	} {
		_, err := parse(bad)
		require.Error(t, err)
	}
	for _, uri := range []string{"", "drs://example.org/", "drs://evil:id", "https://example.org/x", "drs://other/x", "drs://user@example.org/id", "drs://example.org/%2e%2e", "drs://example.org/X?secret", "drs://example.org/X#secret", "drs://example.org/%00"} {
		_, err := parse(header + sumA + "\t" + uri)
		require.Error(t, err, uri)
		require.NotContains(t, err.Error(), "secret")
	}
}

func tableRepo(t *testing.T) string {
	t.Helper()
	t.Chdir(t.TempDir())
	require.NoError(t, exec.Command("git", "init", "-q").Run())
	return filepath.Join(t.TempDir(), "test.tsv")
}

func TestInstallSnapshot(t *testing.T) {
	file := tableRepo(t)
	s := Scope{Remote: "a/b", Endpoint: "https://example.org/base/", Project: "p"}
	ctx := t.Context()
	install := func(data string) error {
		require.NoError(t, os.WriteFile(file, []byte(header+data), 0600))
		return Install(ctx, s, file)
	}
	row := sumA + "\tdrs://example.org/A\n"
	require.NoError(t, install(row))
	path, err := s.path(ctx)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Zero(t, info.Mode().Perm()&0077)
	require.Error(t, install(row+"bad"))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, Install(cancelled, s, file))
	pairs, err := loadTable(ctx, s)
	require.NoError(t, err)
	require.Len(t, pairs[sumA], 1)
	changed := s
	changed.Project = ""
	_, err = loadTable(ctx, changed)
	require.ErrorContains(t, err, "scope")
	changed = s
	changed.Endpoint = "https://example.org/new"
	_, err = loadTable(ctx, changed)
	require.ErrorContains(t, err, "scope")
	require.NoError(t, install(sumB+"\tdrs://example.org/B\n"))
	pairs, err = loadTable(ctx, s)
	require.NoError(t, err)
	require.NotContains(t, pairs, sumA)
	t.Run("linked worktree", func(t *testing.T) {
		require.NoError(t, exec.Command("git", "-c", "user.email=test@example.org", "-c", "user.name=Tests", "commit", "--allow-empty", "-m", "initial").Run())
		linked := filepath.Join(t.TempDir(), "linked")
		require.NoError(t, exec.Command("git", "worktree", "add", "--detach", linked).Run())
		t.Chdir(linked)
		got, err := loadTable(t.Context(), s)
		require.NoError(t, err)
		require.Equal(t, pairs, got)
	})
	t.Run("separate clone", func(t *testing.T) {
		tableRepo(t)
		_, err := loadTable(t.Context(), s)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	require.NoError(t, os.WriteFile(path, []byte("{"), 0600))
	_, err = loadTable(ctx, s)
	require.ErrorContains(t, err, "corrupt")
}

func TestConcurrentSnapshotReplacement(t *testing.T) {
	file := tableRepo(t)
	s := Scope{Remote: "archive", Endpoint: "https://example.org"}
	ctx := t.Context()
	require.NoError(t, os.WriteFile(file, []byte(header+sumA+"\tdrs://example.org/A\n"), 0600))
	require.NoError(t, os.WriteFile(file+".next", []byte(header+sumB+"\tdrs://example.org/B\n"), 0600))
	require.NoError(t, Install(ctx, s, file))

	done := make(chan error, 1)
	go func() {
		for _, path := range []string{file + ".next", file, file + ".next", file} {
			if err := Install(ctx, s, path); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	defer func() { require.NoError(t, <-done) }()
	for range 8 {
		pairs, err := loadTable(ctx, s)
		require.NoError(t, err)
		require.Contains(t, []map[string][]string{
			{sumA: {"drs://example.org/A"}},
			{sumB: {"drs://example.org/B"}},
		}, pairs)
	}
}

func TestResolveContentRouting(t *testing.T) {
	file := tableRepo(t)
	const advertised = `{"drs":{"sha256Lookup":{"version":1,"protocol":"syfon-bulk-hashes"}}}`
	const unsupported = `{"drs":{"sha256Lookup":{"version":1,"protocol":"unsupported"}}}`
	for _, tc := range []struct {
		name, info, config string
		infoCode, bulkCode int
		ids                []string
		wantID, wantErr    string
	}{
		{"unknown", "{}", "", 200, 0, nil, "mapped", ""},
		{"malformed discovery", "{", "unsupported", 200, 0, nil, "", "invalid DRS service-info"},
		{"empty server ID", advertised, "", 200, 200, []string{""}, "", "empty DRS ID"},
		{"no discovery", "", "", 404, 0, nil, "mapped", ""},
		{"local negative", "{}", "unsupported", 200, 0, nil, "mapped", ""},
		{"negative", unsupported, "", 200, 0, nil, "mapped", ""},
		{"conflict", unsupported, syfonProtocol, 200, 0, nil, "mapped", ""},
		{"unfamiliar", strings.Replace(advertised, "syfon-bulk-hashes", "other", 1), syfonProtocol, 200, 0, nil, "mapped", ""},
		{"remote", advertised, "", 200, 200, []string{"server", "server"}, "server", ""},
		{"configured", "", syfonProtocol, 404, 200, []string{"server"}, "server", ""},
		{"miss", advertised, "", 200, 200, nil, "", "no matching"},
		{"ambiguous", advertised, "", 200, 200, []string{"one", "two"}, "", "ambiguous"},
		{"route", advertised, "", 200, 404, nil, "", "indeterminate"},
		{"lookup denied", advertised, "", 200, 403, nil, "", "403"},
		{"unauthorized", "", syfonProtocol, 401, 0, nil, "", "401"},
		{"limited", "", "", 429, 0, nil, "", "429"},
		{"unavailable", "", "", 503, 0, nil, "", "503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var discovery, bulk, metadata atomic.Int32
			acl := []string{"/organization/org/project/p"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/ga4gh/drs/v1/service-info":
					discovery.Add(1)
					w.WriteHeader(tc.infoCode)
					fmt.Fprint(w, tc.info)
				case "/index/bulk/hashes":
					bulk.Add(1)
					if tc.bulkCode == 0 {
						t.Error("unexpected digest request")
						w.WriteHeader(500)
						return
					}
					var req internalapi.BulkHashesRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Hashes) != 1 || req.Hashes[0] != sumA {
						t.Errorf("bad bulk request: %v, %v", req, err)
					}
					w.WriteHeader(tc.bulkCode)
					records := []internalapi.InternalRecord{{Did: "outside"}}
					for _, id := range tc.ids {
						records = append(records, internalapi.InternalRecord{Did: id, ControlledAccess: &acl})
					}
					json.NewEncoder(w).Encode(map[string]any{"results": map[string]any{sumA: records}})
				case "/ga4gh/drs/v1/objects/" + tc.wantID:
					metadata.Add(1)
					json.NewEncoder(w).Encode(drsapi.DrsObject{Id: tc.wantID, ControlledAccess: &acl, Checksums: []drsapi.Checksum{{Type: "sha-256", Checksum: sumA}}})
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			client, err := syclient.New(server.URL)
			require.NoError(t, err)
			g := &remoteruntime.GitContext{RemoteName: "archive", Endpoint: server.URL, Organization: "org", ProjectId: "p", SHA256Lookup: tc.config, Client: client}
			s := Scope{Remote: "archive", Endpoint: server.URL, Organization: "org", Project: "p"}
			require.NoError(t, os.WriteFile(file, []byte(header+sumA+"\tdrs://127.0.0.1/mapped\n"), 0600))
			require.NoError(t, Install(t.Context(), s, file))
			results, err := ResolveContent(t.Context(), g, nil, []string{sumA, "sha256:" + sumA})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Zero(t, metadata.Load())
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.wantID, results[sumA].Object.Id)
				require.Equal(t, tc.wantID, results["sha256:"+sumA].Object.Id)
				require.EqualValues(t, 1, metadata.Load())
			}
			require.EqualValues(t, 1, discovery.Load())
			if tc.bulkCode != 0 {
				require.EqualValues(t, 1, bulk.Load())
			} else {
				require.Zero(t, bulk.Load())
			}
		})
	}
}

func TestLocalLookupErrors(t *testing.T) {
	file := tableRepo(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/ga4gh/drs/v1/service-info" {
			fmt.Fprint(w, "{}")
			return
		}
		requests.Add(1)
		record := drsapi.DrsObject{Id: strings.TrimPrefix(r.URL.Path, "/ga4gh/drs/v1/objects/"), ControlledAccess: &[]string{"/organization/org/project/p"}, Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: sumA}}}
		switch record.Id {
		case "stale":
			w.WriteHeader(404)
			return
		case "denied":
			http.Error(w, "sensitive", 403)
			return
		case "bundle":
			record.Contents = &[]drsapi.ContentsObject{}
		case "different":
			record.Id = "other"
		case "wrong":
			record.Checksums[0].Checksum = sumB
		case "conflict":
			record.Checksums = append(record.Checksums, drsapi.Checksum{Type: "sha-256", Checksum: sumB})
		case "missing":
			record.Checksums[0].Type = "md5"
		case "outside":
			record.ControlledAccess = &[]string{"/organization/org/project/not-p"}
		default:
			t.Errorf("unexpected request: %v", r.URL)
		}
		json.NewEncoder(w).Encode(record)
	}))
	defer server.Close()
	client, err := syclient.New(server.URL)
	require.NoError(t, err)
	g := &remoteruntime.GitContext{RemoteName: "a", Endpoint: server.URL, Organization: "org", ProjectId: "p", Client: client}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = ResolveContent(cancelled, g, nil, []string{sumA})
	require.ErrorIs(t, err, context.Canceled)
	s := Scope{Remote: "a", Endpoint: server.URL, Organization: "org", Project: "p"}
	check := func(d, want string) {
		t.Helper()
		result, err := ResolveContent(t.Context(), g, nil, []string{d})
		require.Empty(t, result)
		require.ErrorContains(t, err, want)
		require.NotContains(t, err.Error(), "sensitive")
	}
	check("not-a-hash", "64 hexadecimal")
	check(sumA, "unknown")
	g.SHA256Lookup = "unsupported"
	check(sumA, "install")
	install := func(rows string) {
		require.NoError(t, os.WriteFile(file, []byte(header+rows), 0600))
		require.NoError(t, Install(t.Context(), s, file))
	}
	row := sumA + "\tdrs://127.0.0.1/"
	install(row + "A\n" + row + "B\n")
	check(sumA, "ambiguous")
	check(sumB, "no mapping")
	require.Zero(t, requests.Load())
	install(row + "missing\n")
	result, err := ResolveContent(t.Context(), g, nil, []string{sumA})
	require.Empty(t, result)
	require.ErrorIs(t, err, drsobject.ErrNoSHA256)
	require.NotContains(t, err.Error(), "sensitive")
	for id, want := range map[string]string{"stale": "stale", "denied": "403", "bundle": "blob", "different": "identifier", "wrong": "mismatch", "conflict": "conflicting", "outside": "scope"} {
		install(row + id + "\n")
		check(sumA, want)
	}
	require.EqualValues(t, 8, requests.Load())
}
