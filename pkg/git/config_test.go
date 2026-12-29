package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestGitConfigReadersPropagateCommandErrors(t *testing.T) {
	tmpDir := t.TempDir()
	originalCwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get cwd: %v", err)
	}
	defer os.Chdir(originalCwd)

	cmd := exec.Command("git", "init", tmpDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v: %s", err, out)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to chdir to temporary repository: %v", err)
	}

	const missingKey = "drs.test-config-reader-missing"
	if value, err := ConfigString(missingKey); err != nil || value != "" {
		t.Fatalf("missing string key = %q, %v; want empty value and nil error", value, err)
	}
	if values, err := ConfigStrings(missingKey); err != nil || len(values) != 0 {
		t.Fatalf("missing string keys = %v, %v; want no values and nil error", values, err)
	}
	if _, err := ConfigString("drs.remote.origin.storage_prefix"); err == nil {
		t.Fatal("String returned nil error for an invalid config key")
	}
	if _, err := ConfigStrings("drs.remote.origin.storage_prefix"); err == nil {
		t.Fatal("Strings returned nil error for an invalid config key")
	}

	configPath := filepath.Join(tmpDir, ".git", "config")
	file, err := os.OpenFile(configPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open Git config: %v", err)
	}
	if _, err := file.WriteString("\ninvalid_key = value\n"); err != nil {
		_ = file.Close()
		t.Fatalf("append malformed Git config: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close Git config: %v", err)
	}

	if _, err := ConfigString(missingKey); err == nil {
		t.Fatal("String returned nil error for malformed Git config")
	}
	if _, err := ConfigStrings(missingKey); err == nil {
		t.Fatal("Strings returned nil error for malformed Git config")
	}
}
