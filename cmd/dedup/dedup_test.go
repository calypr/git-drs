package dedup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/calypr/git-drs/pkg/lfs/cache"
)

const payload = "git-drs dedup payload\n"

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// newRepo creates a repository with one LFS-tracked path, its pointer
// committed, the payload present in the object cache, and the working file
// hydrated with a private copy of those bytes.
func newRepo(t *testing.T, name string, mode fs.FileMode) (repo, objectsRoot string) {
	t.Helper()
	repo = t.TempDir()
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "config", "user.email", "test@example.com")
	runGit(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.dat filter=drs diff=drs merge=drs -text\n"), 0o644); err != nil {
		t.Fatalf("write .gitattributes: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "data"), 0o755); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}

	sum := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(sum[:])
	pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + oid + "\nsize " + strconv.Itoa(len(payload)) + "\n"
	if err := os.WriteFile(filepath.Join(repo, "data", name), []byte(pointer), 0o644); err != nil {
		t.Fatalf("write pointer: %v", err)
	}
	runGit(t, repo, "add", "--", ".")
	runGit(t, repo, "commit", "-qm", "tracked payload")

	objectsRoot = filepath.Join(repo, ".git", "lfs", "objects")
	objectDir := filepath.Join(objectsRoot, oid[:2], oid[2:4])
	if err := os.MkdirAll(objectDir, 0o755); err != nil {
		t.Fatalf("mkdir object dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(objectDir, oid), []byte(payload), 0o644); err != nil {
		t.Fatalf("write object: %v", err)
	}

	hydrated := filepath.Join(repo, "data", name)
	if err := os.WriteFile(hydrated, []byte(payload), 0o600); err != nil {
		t.Fatalf("hydrate working file: %v", err)
	}
	if err := os.Chmod(hydrated, mode); err != nil {
		t.Fatalf("chmod working file: %v", err)
	}
	return repo, filepath.Join(repo, ".git", "lfs", "objects")
}

func chdir(t *testing.T, dir string) {
	t.Helper()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })
}

func TestDedupFileClonesWorkingCopyAndPreservesMode(t *testing.T) {
	repo, _ := newRepo(t, "keep.dat", 0o755)
	chdir(t, repo)

	before, err := os.Stat(filepath.Join(repo, "data", "keep.dat"))
	if err != nil {
		t.Fatalf("stat working file: %v", err)
	}

	var out bytes.Buffer
	if err := run(context.Background(), &out, false); err != nil {
		t.Fatalf("dedup: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Success: data/keep.dat") {
		t.Fatalf("expected the working file to be reported as cloned:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "count: 1 file") {
		t.Fatalf("expected one de-duplicated file:\n%s", out.String())
	}

	after, err := os.Stat(filepath.Join(repo, "data", "keep.dat"))
	if err != nil {
		t.Fatalf("stat working file after dedup: %v", err)
	}
	if after.Mode().Perm() != 0o755 {
		t.Fatalf("expected the executable bit to survive, got %v", after.Mode())
	}
	if after.Size() != before.Size() {
		t.Fatalf("expected unchanged size, got %d want %d", after.Size(), before.Size())
	}
	contents, err := os.ReadFile(filepath.Join(repo, "data", "keep.dat"))
	if err != nil {
		t.Fatalf("read working file after dedup: %v", err)
	}
	if string(contents) != payload {
		t.Fatalf("working file no longer holds the payload: %q", contents)
	}
}

func TestDedupFileSkipsAlteredWorkingCopy(t *testing.T) {
	repo, _ := newRepo(t, "altered.dat", 0o644)
	chdir(t, repo)
	path := filepath.Join(repo, "data", "altered.dat")
	if err := os.WriteFile(path, []byte(strings.ToUpper(payload)), 0o644); err != nil {
		t.Fatalf("alter working file: %v", err)
	}

	var out bytes.Buffer
	if err := run(context.Background(), &out, false); err != nil {
		t.Fatalf("dedup should tolerate an altered working copy: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "working copy differs from its pointer") {
		t.Fatalf("expected an altered-file report:\n%s", out.String())
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read working file: %v", err)
	}
	if string(contents) != strings.ToUpper(payload) {
		t.Fatalf("altered working file was overwritten: %q", contents)
	}
}

func TestDedupFileSkipsMissingObject(t *testing.T) {
	repo, objectsRoot := newRepo(t, "missing.dat", 0o644)
	chdir(t, repo)
	entries, err := os.ReadDir(filepath.Join(objectsRoot))
	if err != nil {
		t.Fatalf("read objects root: %v", err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(objectsRoot, entry.Name())); err != nil {
			t.Fatalf("remove object: %v", err)
		}
	}

	var out bytes.Buffer
	if err := run(context.Background(), &out, false); err != nil {
		t.Fatalf("dedup should skip a missing object: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Git LFS object file does not exist") {
		t.Fatalf("expected a missing-object report:\n%s", out.String())
	}
}

// TestDedupFileClonesTheCachedObject checks the clone itself: after a run the
// working file must hold the object bytes, no staging file may be left behind,
// and re-running must not clone the file a second time.
func TestDedupFileClonesTheCachedObject(t *testing.T) {
	repo, objectsRoot := newRepo(t, "clone.dat", 0o644)
	chdir(t, repo)

	var out bytes.Buffer
	if err := run(context.Background(), &out, false); err != nil {
		t.Fatalf("dedup: %v\n%s", err, out.String())
	}
	contents, err := os.ReadFile(cacheObject(objectsRoot))
	if err != nil {
		t.Fatalf("read cache object: %v", err)
	}
	hydrated, err := os.ReadFile(filepath.Join(repo, "data", "clone.dat"))
	if err != nil {
		t.Fatalf("read working file: %v", err)
	}
	if !bytes.Equal(contents, hydrated) {
		t.Fatalf("working file does not match the cached object: %q vs %q", hydrated, contents)
	}
	entries, err := os.ReadDir(filepath.Join(repo, "data"))
	if err != nil {
		t.Fatalf("read data directory: %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".git-drs-dedup-") {
			t.Fatalf("dedup left a staging file behind: %s", entry.Name())
		}
	}

	out.Reset()
	if err := run(context.Background(), &out, false); err != nil {
		t.Fatalf("second dedup run: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "count: 0 files") && !strings.Contains(out.String(), "skipped: 0") {
		t.Fatalf("expected the second run to leave the checkout alone:\n%s", out.String())
	}
}

func TestDedupIgnoresUntrackedAndUnmanagedFiles(t *testing.T) {
	repo, _ := newRepo(t, "tracked.dat", 0o644)
	chdir(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "data", "stray.txt"), []byte("not tracked"), 0o644); err != nil {
		t.Fatalf("write stray file: %v", err)
	}

	var out bytes.Buffer
	if err := run(context.Background(), &out, false); err != nil {
		t.Fatalf("dedup: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "stray.txt") {
		t.Fatalf("untracked files must not be reported:\n%s", out.String())
	}
}

func TestProbeSupportReportsCloningAvailability(t *testing.T) {
	repo := t.TempDir()
	err := probeSupport(repo)
	if err != nil {
		if !errors.Is(err, cache.ErrCloneUnsupported) {
			t.Fatalf("expected an unsupported-platform error, got %v", err)
		}
		return
	}
	entries, err := os.ReadDir(repo)
	if err != nil {
		t.Fatalf("read probe directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("probe left files behind: %v", entries)
	}
}

func TestRunTestModeLeavesCheckoutUntouched(t *testing.T) {
	repo, _ := newRepo(t, "keep.dat", 0o644)
	chdir(t, repo)

	var out bytes.Buffer
	err := run(context.Background(), &out, true)
	if err != nil && !errors.Is(err, cache.ErrCloneUnsupported) {
		t.Fatalf("--test: %v\n%s", err, out.String())
	}
	if err == nil && !strings.Contains(out.String(), "OK:") {
		t.Fatalf("expected a support confirmation:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(repo, "data", "keep.dat")); err != nil {
		t.Fatalf("working file must survive --test: %v", err)
	}
}

// cacheObject returns the cache object path written for the fixture payload.
func cacheObject(objectsRoot string) string {
	sum := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(sum[:])
	return filepath.Join(objectsRoot, oid[:2], oid[2:4], oid)
}
