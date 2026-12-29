package filter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/calypr/git-drs/pkg/git"
)

func TestGitPathspecBatchesRespectLimitsAndLiteralPaths(t *testing.T) {
	paths := make([]string, gitPathspecBatchCountLimit+1)
	for i := range paths {
		paths[i] = fmt.Sprintf("data/file-%03d[1].bin", i)
	}
	paths = append([]string{"", strings.Repeat("x", gitPathspecBatchByteLimit)}, paths...)

	batches := gitPathspecBatches(paths)
	if len(batches) != 3 {
		t.Fatalf("got %d batches, want byte-limited, count-limited, and final batch: %#v", len(batches), batches)
	}
	if got := batches[0]; len(got) != 1 || got[0] != ":(literal)"+strings.Repeat("x", gitPathspecBatchByteLimit) {
		t.Fatalf("oversized first path should remain alone: %#v", got)
	}
	if len(batches[1]) != gitPathspecBatchCountLimit || len(batches[2]) != 1 {
		t.Fatalf("count batching = [%d %d], want [%d 1]", len(batches[1]), len(batches[2]), gitPathspecBatchCountLimit)
	}
	for _, batch := range batches[1:] {
		for _, pathspec := range batch {
			if !strings.HasPrefix(pathspec, ":(literal)data/file-") {
				t.Fatalf("path was not made literal: %q", pathspec)
			}
		}
	}
}

func TestIndexPathsCleanChecksOnlyRequestedTrackedPaths(t *testing.T) {
	repo := t.TempDir()
	indexGit(t, repo, "init", "-q")
	for name, content := range map[string]string{"file[1].bin": "selected", "file1.bin": "neighbor"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	indexGit(t, repo, "add", "--", ".")

	tracePath := filepath.Join(t.TempDir(), "git-trace")
	t.Setenv("GIT_TRACE", tracePath)
	if !IndexPathsClean(context.Background(), repo, []string{"file[1].bin"}) {
		t.Fatal("clean selected path reported dirty")
	}
	trace, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(trace), "git ls-files -v -z -- ':(literal)file[1].bin'") {
		t.Fatalf("selected flag lookup did not use a literal pathspec: %s", trace)
	}
	if IndexPathsClean(context.Background(), repo, []string{"missing.bin"}) {
		t.Fatal("missing path reported clean")
	}
	if IndexPathsClean(context.Background(), filepath.Join(repo, "missing-repo"), []string{"file[1].bin"}) {
		t.Fatal("git command failure reported clean")
	}
	if err := os.WriteFile(filepath.Join(repo, "file[1].bin"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if IndexPathsClean(context.Background(), repo, []string{"file[1].bin"}) {
		t.Fatal("modified selected path reported clean")
	}
	if !IndexPathsClean(context.Background(), repo, []string{"file1.bin"}) {
		t.Fatal("modified neighboring path affected selected-path check")
	}
	indexGit(t, repo, "update-index", "--skip-worktree", "--", "file1.bin")
	if IndexPathsClean(context.Background(), repo, []string{"file1.bin"}) {
		t.Fatal("skip-worktree path reported clean")
	}
}

func TestRefreshIndexUpdatesOnlyLiteralSelectedPath(t *testing.T) {
	repo := t.TempDir()
	indexGit(t, repo, "init", "-q")
	selected := filepath.Join(repo, "file[1].bin")
	neighbor := filepath.Join(repo, "file1.bin")
	if err := os.WriteFile(selected, []byte("selected before"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(neighbor, []byte("neighbor before"), 0o644); err != nil {
		t.Fatal(err)
	}
	indexGit(t, repo, "add", "--", ".")
	if err := os.WriteFile(selected, []byte("selected after"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(neighbor, []byte("neighbor after"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := RefreshIndex(context.Background(), repo, []string{"file[1].bin"}, nil); err != nil {
		t.Fatalf("RefreshIndex: %v", err)
	}
	if got := indexedBlob(t, repo, "file[1].bin"); got != "selected after" {
		t.Fatalf("selected index blob = %q", got)
	}
	if got := indexedBlob(t, repo, "file1.bin"); got != "neighbor before" {
		t.Fatalf("neighbor index blob = %q; refresh escaped literal path", got)
	}

	if err := RefreshIndex(context.Background(), filepath.Join(repo, "missing-repo"), []string{"file[1].bin"}, nil); err == nil || !strings.Contains(err.Error(), "failed to refresh git index") {
		t.Fatalf("missing repository error = %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := RefreshIndex(canceled, repo, []string{"file[1].bin"}, nil); err == nil {
		t.Fatal("canceled refresh succeeded")
	}
	if err := RefreshIndex(canceled, repo, nil, nil); err != nil {
		t.Fatalf("empty refresh should be a no-op: %v", err)
	}
}

func TestRefreshIndexCancelsRunningGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX Git test executable")
	}
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	t.Setenv("GIT_DRS_TEST_GIT_STARTED", started)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := "#!/bin/sh\n: > \"$GIT_DRS_TEST_GIT_STARTED\"\nexec sleep 5\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- RefreshIndex(ctx, dir, []string{"payload.bin"}, nil) }()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("refresh returned before Git started: %v", err)
		case <-timer.C:
			t.Fatal("Git did not start")
		case <-ticker.C:
		}
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("refresh returned %v after canceling Git", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Git refresh did not stop after cancellation")
	}
}

func TestNewCleanHandlerUsesSnapshotOfIndexedPointers(t *testing.T) {
	repo := t.TempDir()
	t.Chdir(repo)
	indexGit(t, repo, "init", "-q")
	payload := []byte("hydrated payload")
	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", sha256Bytes(payload), len(payload))
	if err := os.WriteFile(filepath.Join(repo, "data.bin"), []byte(pointer), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "ordinary.bin"), []byte("ordinary index data"), 0o644); err != nil {
		t.Fatal(err)
	}
	indexGit(t, repo, "add", "--", ".")
	if err := os.WriteFile(filepath.Join(repo, "data.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	paths := []string{"data.bin", "ordinary.bin"}
	t.Setenv(IndexRefreshEnv, "1")
	t.Setenv(IndexRefreshReceiptsEnv, writeIndexRefreshManifestTest(t, paths, nil))

	handler, err := NewCleanHandler(t.Context(), filepath.Join(repo, ".git", "lfs"), git.DRSObjectsPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewCleanHandler: %v", err)
	}
	var out bytes.Buffer
	if err := handler(t.Context(), FilterRequest{Command: "clean", Pathname: "data.bin"}, bytes.NewReader(payload), &out); err != nil {
		t.Fatalf("clean hydrated selected pointer: %v", err)
	}
	if out.String() != pointer {
		t.Fatalf("clean output = %q, want indexed pointer %q", out.String(), pointer)
	}
	out.Reset()
	if err := handler(t.Context(), FilterRequest{Command: "clean", Pathname: "ordinary.bin"}, strings.NewReader("ordinary index data"), &out); err == nil {
		t.Fatal("selected ordinary blob was accepted as an LFS pointer")
	}
	out.Reset()
	if err := handler(t.Context(), FilterRequest{Command: "clean", Pathname: "outside.bin"}, strings.NewReader("ordinary payload"), &out); err != nil {
		t.Fatalf("nonselected clean fallback: %v", err)
	}
}

func TestNewCleanHandlerRejectsInvalidRefreshManifest(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(IndexRefreshEnv, "1")
	t.Setenv(IndexRefreshReceiptsEnv, filepath.Join(t.TempDir(), "missing.json"))
	if _, err := NewCleanHandler(t.Context(), "", "", slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("NewCleanHandler accepted a missing manifest")
	}
}

func indexGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}

func indexedBlob(t *testing.T, repo, path string) string {
	t.Helper()
	cmd := exec.Command("git", "show", ":"+path)
	cmd.Dir = repo
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(output)
}

func sha256Bytes(payload []byte) string {
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum)
}
