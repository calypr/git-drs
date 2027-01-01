package filter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
	"github.com/calypr/git-drs/pkg/transfer/download"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/terra"
	"github.com/calypr/git-drs/pkg/git/filter"
	"github.com/calypr/git-drs/tests/testutils"
	"github.com/git-lfs/pktline"
	"github.com/spf13/cobra"
)

type recordingResolver struct {
	accessURL string
	drsURI    string
}

func (r *recordingResolver) GetObject(_ context.Context, drsURI string) (*terra.ResolvedObject, error) {
	r.drsURI = drsURI
	return &terra.ResolvedObject{
		Size:          13,
		AccessMethods: []terra.AccessMethod{{AccessID: "access-1"}},
	}, nil
}

func (r *recordingResolver) GetAccess(context.Context, string, string) (*terra.ResolvedAccess, error) {
	return &terra.ResolvedAccess{URL: r.accessURL}, nil
}

func TestSmudgeHandlerUsesTerraResolver(t *testing.T) {
	t.Setenv("GIT_DRS_SKIP_SMUDGE", "false")
	payload := []byte("terra payload")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	repo := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = repo
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	r := &recordingResolver{accessURL: server.URL}
	ctx := &drs.Connection{}
	objectsRoot, err := cache.ResolveObjectsRoot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	handler := makeSmudgeHandlerWithRoot(objectsRoot, slog.New(slog.NewTextHandler(io.Discard, nil)), func(context.Context) (filter.SmudgeDownloadFunc, error) {
		return smudgeDownload(ctx, r, download.Options{}), nil
	})
	pointer := "version https://calypr.github.io/spec/v1\noid drs://example.org/object-1\nsize 13\n"
	var output bytes.Buffer
	if err := handler(context.Background(), filter.FilterRequest{Pathname: "data.bin"}, bytes.NewBufferString(pointer), &output); err != nil {
		t.Fatalf("smudge handler: %v", err)
	}
	if got, want := output.String(), string(payload); got != want {
		t.Fatalf("smudged content = %q, want %q", got, want)
	}
	if got, want := r.drsURI, "drs://example.org/object-1"; got != want {
		t.Fatalf("resolver DRS URI = %q, want %q", got, want)
	}
}

func TestFilterStartsForConfiguredLocalRepository(t *testing.T) {
	repo := t.TempDir()
	t.Chdir(repo)
	init := exec.Command("git", "init", "-q")
	if output, err := init.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	testutils.CreateTestConfig(t, repo, &drs.Config{
		DefaultRemote: "fixture",
		Remotes: map[drs.Remote]drs.RemoteSelect{
			"fixture": {Local: &drs.LocalRemote{
				BaseURL: "http://example.invalid", Organization: "org",
				ProjectID: "project", Bucket: "fixture-bucket",
			}},
		},
	})

	trace := filepath.Join(t.TempDir(), "git-trace")
	t.Setenv("GIT_TRACE", trace)
	input, err := os.CreateTemp(t.TempDir(), "filter-input")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	client := pktline.NewPktline(nil, input)
	if err := client.WritePacketList([]string{"git-filter-client", "version=2"}); err != nil {
		t.Fatal(err)
	}
	if err := client.WritePacketList([]string{"capability=clean", "capability=smudge"}); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}

	output, err := os.CreateTemp(t.TempDir(), "filter-output")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = input, output
	defer func() { os.Stdin, os.Stdout = stdin, stdout }()
	if err := runFilter(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := output.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	server := pktline.NewPktline(output, nil)
	for _, want := range [][]string{
		{"git-filter-server", "version=2"},
		{"capability=clean", "capability=smudge"},
	} {
		got, err := server.ReadPacketList()
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("filter response = %v, %v; want %v", got, err, want)
		}
	}
	commands, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(commands, []byte("drs.remote.fixture")) {
		t.Fatalf("filter startup resolved remote credentials before a cache miss: %s", commands)
	}

}

func TestSmudgeInitializesRemoteOnlyOnCacheMiss(t *testing.T) {
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	t.Setenv("GIT_DRS_SKIP_SMUDGE", "false")
	root := t.TempDir()
	payloads := map[string]string{}
	addPayload := func(payload string) string {
		oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
		payloads[oid] = payload
		return oid
	}
	cached := addPayload("locally cached bytes")
	first := addPayload("first remote payload")
	second := addPayload("second remote payload")
	skipped := addPayload("skip this missing payload")
	path, err := cache.ObjectPath(root, cached)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(payloads[cached]), 0o600); err != nil {
		t.Fatal(err)
	}
	cachedPointer := pointer.FormatLFS(cached, int64(len(payloads[cached])))

	loads, downloads := 0, 0
	handler := makeSmudgeHandlerWithRoot(root, slog.New(slog.NewTextHandler(io.Discard, nil)), func(context.Context) (filter.SmudgeDownloadFunc, error) {
		loads++
		return func(_ context.Context, oid, path string) error {
			downloads++
			return os.WriteFile(path, []byte(payloads[oid]), 0o600)
		}, nil
	})
	smudge := func(input, want string) {
		t.Helper()
		var out bytes.Buffer
		if err := handler(t.Context(), filter.FilterRequest{Pathname: "test.bin"}, strings.NewReader(input), &out); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Fatalf("smudged bytes = %q, want %q", out.String(), want)
		}
	}
	smudge("regular Git blob", "regular Git blob")
	smudge(cachedPointer, payloads[cached])
	t.Setenv("GIT_DRS_SKIP_SMUDGE", "true")
	smudge(cachedPointer, cachedPointer)
	skippedPointer := pointer.FormatLFS(skipped, int64(len(payloads[skipped])))
	smudge(skippedPointer, skippedPointer)
	if loads != 0 || downloads != 0 {
		t.Fatalf("local operations caused %d remote setups and %d downloads", loads, downloads)
	}

	t.Setenv("GIT_DRS_SKIP_SMUDGE", "false")
	for _, oid := range []string{first, second, first} {
		smudge(pointer.FormatLFS(oid, int64(len(payloads[oid]))), payloads[oid])
	}
	if loads != 1 || downloads != 2 {
		t.Fatalf("remote setups = %d, downloads = %d, want 1 and 2", loads, downloads)
	}
}

func TestSmudgeWithoutDefaultRemoteLeavesUncachedPointer(t *testing.T) {
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	t.Setenv("GIT_DRS_SKIP_SMUDGE", "false")
	repo := t.TempDir()
	t.Chdir(repo)
	if output, err := exec.Command("git", "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	root, err := cache.ResolveObjectsRoot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := makeSmudgeHandlerWithRoot(root, log, func(ctx context.Context) (filter.SmudgeDownloadFunc, error) {
		return loadSmudgeDownload(ctx, root, log)
	})
	input := pointer.FormatLFS(strings.Repeat("a", 64), 20)
	var output bytes.Buffer
	if err := handler(t.Context(), filter.FilterRequest{Pathname: "data.bin"}, strings.NewReader(input), &output); err != nil {
		t.Fatal(err)
	}
	if output.String() != input {
		t.Fatalf("smudge output = %q, want original pointer", output.String())
	}
}

func TestSmudgeDownloadsThroughDeferredLocalRemote(t *testing.T) {
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	t.Setenv("GIT_DRS_SKIP_SMUDGE", "false")
	repo := t.TempDir()
	t.Chdir(repo)
	if output, err := exec.Command("git", "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	payload := "payload fetched after a cache miss"
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		switch req.URL.Path {
		case "/index/bulk/hashes":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"results": map[string]any{
				oid: []any{map[string]any{
					"did": "fixture", "size": len(payload), "hashes": map[string]string{"sha256": oid},
					"controlled_access": []string{"/organization/org/project/project"},
					"access_methods":    []map[string]any{{"type": "https", "access_url": map[string]string{"url": "http://" + req.Host + "/payload"}}},
				}},
			}})
		case "/payload":
			_, _ = io.WriteString(w, payload)
		default:
			t.Errorf("unexpected DRS request: %s", req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	testutils.CreateTestConfig(t, repo, &drs.Config{
		DefaultRemote: "fixture",
		Remotes: map[drs.Remote]drs.RemoteSelect{
			"fixture": {Local: &drs.LocalRemote{BaseURL: server.URL, Organization: "org", ProjectID: "project", Bucket: "fixture-bucket"}},
		},
	})
	root, err := cache.ResolveObjectsRoot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := makeSmudgeHandlerWithRoot(root, log, func(ctx context.Context) (filter.SmudgeDownloadFunc, error) {
		return loadSmudgeDownload(ctx, root, log)
	})
	if got := requests.Load(); got != 0 {
		t.Fatalf("requests before a cache miss = %d, want 0", got)
	}
	for range 2 {
		var out bytes.Buffer
		input := pointer.FormatLFS(oid, int64(len(payload)))
		if err := handler(t.Context(), filter.FilterRequest{Pathname: "data.bin"}, strings.NewReader(input), &out); err != nil {
			t.Fatal(err)
		}
		if out.String() != payload {
			t.Fatalf("smudge output = %q, want %q", out.String(), payload)
		}
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want one metadata lookup and one payload download", got)
	}
}
