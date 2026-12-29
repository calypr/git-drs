package addurl

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWritePointerFileRejectsFilesystemCollision(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "A.bam")
	firstOID := strings.Repeat("a", 64)
	if err := writePointerFile(destination, firstOID, 1); err != nil {
		t.Fatal(err)
	}
	if err := writePointerFile(destination, strings.Repeat("b", 64), 2); err == nil {
		t.Fatal("expected existing destination to be rejected")
	}
	pointer, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pointer), firstOID) {
		t.Fatalf("existing pointer was overwritten: %s", pointer)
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

func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v (%s)", strings.Join(args, " "), err, string(out))
	}
}
