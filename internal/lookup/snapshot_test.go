package lookup

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/calypr/git-drs/internal/remoteruntime"
	"github.com/stretchr/testify/require"
)

func TestServiceInfoRejectsUnsafeResponses(t *testing.T) {
	for _, endpoint := range []string{"", "relative", "https://user:pass@host", "https://%xx"} {
		_, err := ServiceInfo(t.Context(), http.DefaultClient, endpoint)
		require.Error(t, err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect/ga4gh/drs/v1/service-info":
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		case "/large/ga4gh/drs/v1/service-info":
			fmt.Fprint(w, strings.Repeat("x", (1<<20)+1))
		case "/short/ga4gh/drs/v1/service-info":
			w.Header().Set("Content-Length", "100")
			fmt.Fprint(w, "{}")
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	defer server.Close()
	for path, want := range map[string]string{"redirect": "302", "large": "too large", "short": "unexpected EOF"} {
		raw, err := ServiceInfo(t.Context(), server.Client(), server.URL+"/"+path+"/?token=private")
		require.Empty(t, raw)
		require.ErrorContains(t, err, want)
	}
}

func TestSnapshotRejectsInvalidStorage(t *testing.T) {
	file := tableRepo(t)
	ctx := t.Context()
	s := Scope{Remote: "archive", Endpoint: "https://example.org"}
	require.ErrorIs(t, Install(ctx, s, file), os.ErrNotExist)
	data := header + sumA + "\tdrs://example.org/A\n"
	require.NoError(t, os.WriteFile(file, []byte(data), 0600))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := parseTable(canceled, s, strings.NewReader(data))
	require.ErrorIs(t, err, context.Canceled)
	for _, endpoint := range []string{"file:///tmp", "https://user@host", "https://host?token=private"} {
		invalid := s
		invalid.Endpoint = endpoint
		require.ErrorContains(t, Install(ctx, invalid, file), "invalid DRS lookup endpoint")
		_, err = loadTable(ctx, invalid)
		require.ErrorContains(t, err, "invalid DRS lookup endpoint")
	}
	path, err := s.path(ctx)
	require.NoError(t, err)
	dir := filepath.Dir(path)
	require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0700))
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, dir))
	require.ErrorContains(t, Install(ctx, s, file), "invalid lookup directory")
	files, err := os.ReadDir(outside)
	require.NoError(t, err)
	require.Empty(t, files)
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.MkdirAll(path, 0700))
	require.Error(t, Install(ctx, s, file))
	files, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1, "failed rename left a temporary snapshot")
	_, err = loadTable(ctx, s)
	require.ErrorContains(t, err, "invalid SHA-256 lookup table file")
}

func TestSnapshotRevalidatesMappings(t *testing.T) {
	file := tableRepo(t)
	ctx := t.Context()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ga4gh/drs/v1/service-info" {
			t.Errorf("unexpected request %s", r.URL)
		}
		fmt.Fprint(w, "{}")
	}))
	defer server.Close()
	s := Scope{Remote: "archive", Endpoint: server.URL}
	g := &remoteruntime.GitContext{RemoteName: s.Remote, Endpoint: s.Endpoint}
	require.NoError(t, os.WriteFile(file, []byte(header+sumA+"\tdrs://127.0.0.1/A\n"), 0600))
	require.NoError(t, Install(ctx, s, file))
	path, err := s.path(ctx)
	require.NoError(t, err)
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, tc := range []struct{ snapshot, digest, want string }{
		{string(saved), sumB, "no mapping in local"},
		{string(saved) + "{}", sumA, "corrupt"},
		{strings.Replace(string(saved), "drs://127.0.0.1", "drs://other.example", 1), sumA, "outside remote"},
	} {
		require.NoError(t, os.WriteFile(path, []byte(tc.snapshot), 0600))
		result, err := ResolveContent(ctx, g, nil, []string{tc.digest})
		require.Empty(t, result)
		require.ErrorContains(t, err, tc.want)
	}
}
