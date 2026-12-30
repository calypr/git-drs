//go:build darwin || linux

package dedup

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDedupPreservesWorkingFileWithExtendedAttributes(t *testing.T) {
	repo, objectsRoot := newRepo(t, "keep.dat", 0o644)
	requireCloneSupport(t, repo, objectsRoot)
	working := filepath.Join(repo, "data", "keep.dat")
	const name = "user.git-drs-test"
	value := []byte("preserve me")
	if err := unix.Setxattr(working, name, value, 0); errors.Is(err, unix.ENOTSUP) {
		t.Skipf("extended attributes unavailable: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(t.Context(), &out, reportOnlyMode, repo, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "m data/keep.dat" {
		t.Fatalf("report = %q, want an ineligible file", got)
	}
	out.Reset()
	if err := run(t.Context(), &out, dedupMode, repo, ""); err != nil {
		t.Fatal(err)
	}
	var got [32]byte
	size, err := unix.Getxattr(working, name, got[:])
	if err != nil || !bytes.Equal(got[:size], value) || !strings.Contains(out.String(), "cannot preserve working file metadata") {
		t.Fatalf("dedup output = %q, attribute size = %d, error = %v", out.String(), size, err)
	}
}
