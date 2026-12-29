package inventory

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/calypr/git-drs/pkg/gitrepo/pointer"
)

func TestPointerInventoryForObjectsFindsHistoricalDeletedPointer(t *testing.T) {
	repo := t.TempDir()
	gitTestCommand(t, repo, "init", "-q")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "test")
	path := filepath.Join(repo, "data.bin")
	if err := os.WriteFile(path, []byte("version https://git-lfs.github.com/spec/v1\noid sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\nsize 12\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, repo, "add", "data.bin")
	gitTestCommand(t, repo, "commit", "-qm", "add pointer")
	first := gitTestCommand(t, repo, "rev-parse", "HEAD")
	gitTestCommand(t, repo, "rm", "-q", "data.bin")
	gitTestCommand(t, repo, "commit", "-qm", "delete pointer")
	second := gitTestCommand(t, repo, "rev-parse", "HEAD")

	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })

	files, err := PointerInventoryForObjects(context.Background(), []string{second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("expected historical pointer, got %+v", files)
	}
	if files["data.bin"].Oid != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("unexpected pointer: %+v", files)
	}

	files, err = PointerInventoryForObjects(context.Background(), []string{second}, []string{first})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("expected acknowledged history to be excluded, got %+v", files)
	}
}

func TestPointerInventoryForObjectsPreservesPathBytes(t *testing.T) {
	repo := t.TempDir()
	gitTestCommand(t, repo, "init", "-q")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "test")
	for i, name := range []string{" lead.bin", "line\nbreak.bin"} {
		id := strings.Repeat("a", 64)
		if i == 1 {
			id = strings.Repeat("b", 64)
		}
		if err := os.WriteFile(filepath.Join(repo, name), []byte("version https://git-lfs.github.com/spec/v1\noid sha256:"+id+"\nsize 12\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitTestCommand(t, repo, "add", name)
	}
	gitTestCommand(t, repo, "commit", "-qm", "add pointers")

	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })

	files, err := PointerInventoryForObjects(context.Background(), []string{"HEAD"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{" lead.bin", "line\nbreak.bin"} {
		if _, ok := files[name]; !ok {
			t.Fatalf("missing exact path %q in %+v", name, files)
		}
	}
}

func TestPointerInventoryForObjectsRetainsAliasPaths(t *testing.T) {
	repo := t.TempDir()
	gitTestCommand(t, repo, "init", "-q")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "test")
	oid := strings.Repeat("a", 64)
	pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + oid + "\nsize 7\n"
	for _, path := range []string{"a.bin", "nested/b.bin"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, path), []byte(pointer), 0o644); err != nil {
			t.Fatal(err)
		}
		gitTestCommand(t, repo, "add", "--", path)
	}
	gitTestCommand(t, repo, "commit", "-qm", "add pointer aliases")

	replacementOID := strings.Repeat("b", 64)
	replacement := strings.Replace(pointer, oid, replacementOID, 1)
	for _, path := range []string{"a.bin", "nested/b.bin"} {
		if err := os.WriteFile(filepath.Join(repo, path), []byte(replacement), 0o644); err != nil {
			t.Fatal(err)
		}
		gitTestCommand(t, repo, "add", "--", path)
	}
	gitTestCommand(t, repo, "commit", "-qm", "replace both aliases")

	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })

	files, err := PointerInventoryForObjects(context.Background(), []string{"HEAD"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, checksum := range []string{oid, replacementOID} {
		aliases := make(map[string]bool)
		for _, info := range files {
			if info.Oid == checksum {
				aliases[info.Name] = true
			}
		}
		if len(aliases) != 2 || !aliases["a.bin"] || !aliases["nested/b.bin"] {
			t.Fatalf("historical alias paths for %s = %v", checksum, aliases)
		}
	}
}

func gitTestCommand(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPointerInventoryAndIndexShareSizeLimit(t *testing.T) {
	repo := t.TempDir()
	t.Chdir(repo)
	gitTestCommand(t, repo, "init", "-q")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "test")
	payload := pointer.FormatLFS(strings.Repeat("a", 64), 12)
	for path, size := range map[string]int{"limit.bin": int(pointer.MaxFileBytes), "oversize.bin": int(pointer.MaxFileBytes) + 1} {
		contents := payload + strings.Repeat("\n", size-len(payload))
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
		gitTestCommand(t, repo, "add", path)
	}
	gitTestCommand(t, repo, "commit", "-qm", "add pointers")

	index, err := ReadIndexPointers(t.Context(), repo, []string{"limit.bin", "oversize.bin"})
	if err != nil {
		t.Fatal(err)
	}
	history, err := PointerInventoryForObjects(t.Context(), []string{"HEAD"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index["limit.bin"]; !ok || len(index) != 1 {
		t.Fatalf("unexpected index pointers: %v", index)
	}
	if _, ok := history["limit.bin"]; !ok || len(history) != 1 {
		t.Fatalf("unexpected history pointers: %v", history)
	}
}
