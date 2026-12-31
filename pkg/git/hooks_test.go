package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestHooksDir(t *testing.T) {
	// Create a temp repo
	tmpDir := t.TempDir()
	originalCwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get cwd: %v", err)
	}
	defer os.Chdir(originalCwd)

	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to chdir to tmpDir: %v", err)
	}

	cmd := exec.Command("git", "init")
	if err := cmd.Run(); err != nil {
		t.Fatalf("git init failed: %v", err)
	}

	// Create a subdirectory
	subDir := filepath.Join(tmpDir, "some", "sub", "dir")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatalf("failed to create subdir: %v", err)
	}

	// Change to subdirectory
	if err := os.Chdir(subDir); err != nil {
		t.Fatalf("failed to chdir to subdir: %v", err)
	}

	// Get hooks dir
	hooksDir, err := HooksDir(t.Context())
	if err != nil {
		t.Fatalf("HooksDir failed: %v", err)
	}

	expectedHooksDir := filepath.Join(tmpDir, ".git", "hooks")

	// Clean and resolve symlinks for macOS (/var -> /private/var)
	hooksDir, err = filepath.EvalSymlinks(hooksDir)
	if err != nil {
		t.Fatal(err)
	}
	expectedHooksDir, err = filepath.EvalSymlinks(expectedHooksDir)
	if err != nil {
		t.Fatal(err)
	}

	if hooksDir != expectedHooksDir {
		t.Errorf("expected hooks dir %s, got %s", expectedHooksDir, hooksDir)
	}
}
