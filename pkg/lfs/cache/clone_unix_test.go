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
