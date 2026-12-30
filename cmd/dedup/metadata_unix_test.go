//go:build darwin || linux

package dedup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/calypr/git-drs/pkg/lfs/cache"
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

func TestProbeRejectsCacheOnAnotherFilesystem(t *testing.T) {
	repo, objectsRoot := newRepo(t, "keep.dat", 0o644)
	requireCloneSupport(t, repo, objectsRoot)
	worktree, err := os.Stat(repo)
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.Stat("/dev")
	if err != nil || cache.SameCloneDevice(worktree, other) {
		t.Skip("no suitable second filesystem")
	}
	// The cache does not have to exist for its volume to be checked.
	runGit(t, repo, "config", "lfs.storage", filepath.Join("/dev", "git-drs-test-"+filepath.Base(repo)))
	var out bytes.Buffer
	err = run(t.Context(), &out, probeMode, repo, "")
	if !errors.Is(err, cache.ErrCloneUnsupported) || !strings.Contains(err.Error(), "different filesystems") || out.Len() != 0 {
		t.Fatalf("probe = %q, error = %v, want a cross-filesystem error", out.String(), err)
	}
}
