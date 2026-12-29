package config

import (
	"os"
	"os/exec"
	"testing"
)

func TestRemoteBasicAuthRoundTrip(t *testing.T) {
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

	if err := SetRemoteBasicAuth("origin", "alice", "secret"); err != nil {
		t.Fatalf("SetRemoteBasicAuth failed: %v", err)
	}
	user, pass, err := GetRemoteBasicAuth("origin")
	if err != nil {
		t.Fatalf("GetRemoteBasicAuth failed: %v", err)
	}
	if user != "alice" {
		t.Fatalf("expected username alice, got %q", user)
	}
	if pass != "secret" {
		t.Fatalf("expected password secret, got %q", pass)
	}
}
