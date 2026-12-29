package precommit

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/calypr/git-drs/pkg/gitrepo/pointer"
)

func TestStagedBlobLookupUsesLiteralColonPrefixedPath(t *testing.T) {
	repo := setupGitRepo(t)
	oldwd := mustChdir(t, repo)
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	const largeName = "0:big.bin"
	const largeSize = 2 << 20
	if err := os.WriteFile(filepath.Join(repo, largeName), bytes.Repeat([]byte{'x'}, largeSize), 0o644); err != nil {
		t.Fatal(err)
	}
	pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("a", 64) + "\nsize 7\n"
	if err := os.WriteFile(filepath.Join(repo, "big.bin"), []byte(pointer), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", "--", largeName, "big.bin")

	size, err := stagedBlobSize(context.Background(), largeName)
	if err != nil || size != largeSize {
		t.Fatalf("staged size for %q = %d, %v; want %d", largeName, size, err, largeSize)
	}
	if oid, isPointer, err := stagedLFSOID(context.Background(), largeName); err != nil || isPointer {
		t.Fatalf("staged file selected sibling pointer: oid=%q isPointer=%v err=%v", oid, isPointer, err)
	}
}

func TestTypeChangeFromSymlinkWarnsForStagedRegularFile(t *testing.T) {
	repo := setupGitRepo(t)
	oldwd := mustChdir(t, repo)
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	path := filepath.Join(repo, "data.bin")
	if err := os.Symlink("old-target", path); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", "data.bin")
	gitCmd(t, repo, "commit", "-m", "add symlink")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("oversized plain data"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", "data.bin")

	changes, err := stagedChanges(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	files, err := collectOversizedPlainGitStagedFiles(context.Background(), changes, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "data.bin" || files[0].Size != int64(len("oversized plain data")) {
		t.Fatalf("type change omitted from warning: changes=%+v files=%+v", changes, files)
	}
}

func TestCollectOversizedPlainGitStagedFiles(t *testing.T) {
	repo := setupGitRepo(t)
	oldwd := mustChdir(t, repo)
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	plainPath := filepath.Join(repo, "data", "large.bin")
	if err := os.MkdirAll(filepath.Dir(plainPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(plainPath, []byte("plain oversized payload"), 0o644); err != nil {
		t.Fatalf("write plain file: %v", err)
	}
	gitCmd(t, repo, "add", "data/large.bin")

	pointerPath := filepath.Join(repo, "data", "pointer.bin")
	lfsPointer := strings.Join([]string{
		"version https://git-lfs.github.com/spec/v1",
		"oid sha256:deadbeef",
		"size 999",
		"",
	}, "\n")
	if err := os.WriteFile(pointerPath, []byte(lfsPointer), 0o644); err != nil {
		t.Fatalf("write pointer file: %v", err)
	}
	gitCmd(t, repo, "add", "data/pointer.bin")

	changes, err := stagedChanges(context.Background())
	if err != nil {
		t.Fatalf("stagedChanges: %v", err)
	}
	files, err := collectOversizedPlainGitStagedFiles(context.Background(), changes, 1)
	if err != nil {
		t.Fatalf("collectOversizedPlainGitStagedFiles: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 oversized plain file, got %d: %+v", len(files), files)
	}
	if files[0].Path != "data/large.bin" {
		t.Fatalf("unexpected oversized file path: %+v", files[0])
	}
}

func TestRunAbortsWhenOversizedPlainGitCommitIsRejected(t *testing.T) {
	repo := setupGitRepo(t)
	oldwd := mustChdir(t, repo)
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	path := filepath.Join(repo, "data", "large.bin")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("plain oversized payload"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	gitCmd(t, repo, "add", "data/large.bin")

	oldThreshold := directCommitWarningThresholdBytes
	oldPrompt := confirmOversizedDirectGitCommit
	t.Cleanup(func() {
		directCommitWarningThresholdBytes = oldThreshold
		confirmOversizedDirectGitCommit = oldPrompt
	})
	directCommitWarningThresholdBytes = 1
	confirmOversizedDirectGitCommit = func(files []OversizedStagedFile) (bool, error) {
		if len(files) != 1 || files[0].Path != "data/large.bin" {
			t.Fatalf("unexpected prompt files: %+v", files)
		}
		return false, nil
	}

	err := run(context.Background())
	if err == nil {
		t.Fatal("expected run to abort when oversized file warning is rejected")
	}
	if !strings.Contains(err.Error(), "commit aborted") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunWarnsForOversizedFileWithNewlineInPath(t *testing.T) {
	repo := setupGitRepo(t)
	oldwd := mustChdir(t, repo)
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	path := "large\nfile.bin"
	if err := os.WriteFile(filepath.Join(repo, path), []byte("plain oversized payload"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	gitCmd(t, repo, "add", "--", path)

	oldThreshold := directCommitWarningThresholdBytes
	oldPrompt := confirmOversizedDirectGitCommit
	t.Cleanup(func() {
		directCommitWarningThresholdBytes = oldThreshold
		confirmOversizedDirectGitCommit = oldPrompt
	})
	directCommitWarningThresholdBytes = 1
	called := false
	confirmOversizedDirectGitCommit = func(files []OversizedStagedFile) (bool, error) {
		called = true
		if len(files) != 1 || files[0].Path != path {
			t.Fatalf("unexpected warning files: %+v", files)
		}
		return false, nil
	}

	err := run(context.Background())
	if !called || err == nil || !strings.Contains(err.Error(), "commit aborted") {
		t.Fatalf("expected warning to abort commit for %q, called=%v err=%v", path, called, err)
	}
}

func TestRunWarnsForActualOversizedStagedBlob(t *testing.T) {
	repo := setupGitRepo(t)
	oldwd := mustChdir(t, repo)
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	path := "large\nfile.bin"
	file, err := os.Create(filepath.Join(repo, path))
	if err != nil {
		t.Fatalf("create file: %v", err)
	}
	if err := file.Truncate(defaultDirectCommitWarningThreshold + 1); err != nil {
		_ = file.Close()
		t.Fatalf("truncate file: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close file: %v", err)
	}
	gitCmd(t, repo, "add", "--", path)

	oldPrompt := confirmOversizedDirectGitCommit
	t.Cleanup(func() { confirmOversizedDirectGitCommit = oldPrompt })
	called := false
	confirmOversizedDirectGitCommit = func(files []OversizedStagedFile) (bool, error) {
		called = true
		if len(files) != 1 || files[0].Path != path || files[0].Size <= defaultDirectCommitWarningThreshold {
			t.Fatalf("unexpected warning files: %+v", files)
		}
		return false, nil
	}

	err = run(context.Background())
	if !called || err == nil || !strings.Contains(err.Error(), "commit aborted") {
		t.Fatalf("expected warning to abort oversized commit, called=%v err=%v", called, err)
	}
}

func TestRunAcceptsPlainBlobAtPointerReadLimit(t *testing.T) {
	repo := setupGitRepo(t)
	oldwd := mustChdir(t, repo)
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	path := "single-line.bin"
	if err := os.WriteFile(filepath.Join(repo, path), bytes.Repeat([]byte{'x'}, int(pointer.MaxFileBytes)), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	gitCmd(t, repo, "add", "--", path)
	if err := run(context.Background()); err != nil {
		t.Fatalf("plain staged blob should pass: %v", err)
	}
}

func TestStagedChangesPreservesRenamedPathWithNewline(t *testing.T) {
	repo := setupGitRepo(t)
	oldwd := mustChdir(t, repo)
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	oldPath := "old.bin"
	newPath := "new\nname.bin"
	if err := os.WriteFile(filepath.Join(repo, oldPath), []byte("pointer content"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	gitCmd(t, repo, "add", "--", oldPath)
	gitCmd(t, repo, "commit", "-m", "add file")
	if err := os.Rename(filepath.Join(repo, oldPath), filepath.Join(repo, newPath)); err != nil {
		t.Fatalf("rename file: %v", err)
	}
	gitCmd(t, repo, "add", "-A")

	changes, err := stagedChanges(context.Background())
	if err != nil {
		t.Fatalf("stagedChanges: %v", err)
	}
	if len(changes) != 1 || changes[0] != (Change{Kind: KindRename, OldPath: oldPath, NewPath: newPath}) {
		t.Fatalf("unexpected staged changes: %+v", changes)
	}
}

func setupGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitCmd(t, dir, "init")
	gitCmd(t, dir, "config", "user.email", "test@example.com")
	gitCmd(t, dir, "config", "user.name", "Test User")
	return dir
}

func mustChdir(t *testing.T, dir string) string {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir(%s): %v", dir, err)
	}
	return old
}

func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v (%s)", strings.Join(args, " "), err, string(out))
	}
}
