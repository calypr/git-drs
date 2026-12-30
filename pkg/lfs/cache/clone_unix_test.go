//go:build darwin || linux

package cache

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTryCloneTempSharesDataWithoutLinkingWrites(t *testing.T) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "original")
	content := bytes.Repeat([]byte("original data"), 8<<10)
	if err := os.WriteFile(sourcePath, content, 0o644); err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()

	// Distinguish a filesystem with no cloning support from a broken helper.
	srcInfo, err := source.Stat()
	if err != nil {
		t.Fatal(err)
	}
	probe, err := cloneRegularFile(source, filepath.Join(dir, "probe"), srcInfo)
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTTY) {
			t.Skipf("test volume does not support file cloning: %v", err)
		}
		t.Fatal(err)
	}
	probe.Close()

	clone, cleanup := TryCloneTemp(source, dir)
	if clone == nil {
		t.Fatal("file cloning was supported but the staging helper fell back")
	}
	defer cleanup()
	defer clone.Close()
	dstInfo, err := clone.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(srcInfo, dstInfo) || dstInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected a separate private staging file, got mode %v", dstInfo.Mode())
	}
	if _, err := clone.WriteAt([]byte("modified"), 0); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(sourcePath)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("writing the clone changed the source: %v", err)
	}
}

func TestCloneFileReplacesContentAndPreservesMode(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "object")
	destination := filepath.Join(dir, "working")
	payload := bytes.Repeat([]byte("object bytes"), 4096)
	if err := os.WriteFile(source, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(destination, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := CloneFile(destination, source, 0o755); err != nil {
		if errors.Is(err, ErrCloneUnsupported) {
			t.Skipf("test volume does not support file cloning: %v", err)
		}
		t.Fatal(err)
	}

	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("working file does not hold the object bytes: %d bytes", len(got))
	}
	info, err := os.Lstat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("expected the executable bit to survive, got %v", info.Mode())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected only the source and destination, got %v", entries)
	}
}

func TestCloneFileKeepsDestinationWhenSourceIsMissing(t *testing.T) {
	dir := t.TempDir()
	destination := filepath.Join(dir, "working")
	if err := os.WriteFile(destination, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := CloneFile(destination, filepath.Join(dir, "missing"), 0o644); err == nil {
		t.Fatal("expected a missing source to fail")
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "keep me" {
		t.Fatalf("destination was modified: %q", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("failed clone left files behind: %v", entries)
	}
}

func TestCloneFileRejectsSymlinkDestination(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "object")
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	if err := os.WriteFile(source, []byte("object bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("target bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}

	if err := CloneFile(link, source, 0o644); err == nil {
		t.Fatal("expected a symlink destination to be rejected")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "target bytes" {
		t.Fatalf("symlink target was modified: %q", got)
	}
}
