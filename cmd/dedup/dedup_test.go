package dedup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

func cloneSupport(t *testing.T, repo, objectsRoot string) error {
	t.Helper()
	file, err := os.CreateTemp(filepath.Join(repo, "data"), ".clone-probe-*")
	if err != nil {
		t.Fatal(err)
	}
	path := file.Name()
	t.Cleanup(func() { _ = os.Remove(path) })
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return cache.CloneFile(path, cacheObject(objectsRoot), 0o600)
}

func requireCloneSupport(t *testing.T, repo, objectsRoot string) {
	t.Helper()
	if err := cloneSupport(t, repo, objectsRoot); err != nil {
		if errors.Is(err, cache.ErrCloneUnsupported) {
			t.Skipf("test volume does not support file cloning: %v", err)
		}
		t.Fatalf("check clone support: %v", err)
	}
}

func TestDedupFileClonesWorkingCopyAndPreservesMode(t *testing.T) {
	repo, objectsRoot := newRepo(t, "keep.dat", 0o755)
	requireCloneSupport(t, repo, objectsRoot)
	chdir(t, repo)

	before, err := os.Stat(filepath.Join(repo, "data", "keep.dat"))
	if err != nil {
		t.Fatalf("stat working file: %v", err)
	}

	var out bytes.Buffer
	if err := run(context.Background(), &out, dedupMode, repo, ""); err != nil {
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

func TestDedupFileSkipsUnsupportedClone(t *testing.T) {
	repo, objectsRoot := newRepo(t, "keep.dat", 0o755)
	err := cloneSupport(t, repo, objectsRoot)
	if err == nil {
		t.Skip("test volume supports file cloning")
	}
	if !errors.Is(err, cache.ErrCloneUnsupported) {
		t.Fatalf("check clone support: %v", err)
	}
	chdir(t, repo)

	path := filepath.Join(repo, "data", "keep.dat")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(context.Background(), &out, dedupMode, repo, ""); err != nil {
		t.Fatalf("dedup: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Skipped: data/keep.dat") ||
		!strings.Contains(out.String(), "copy-on-write cloning is not supported") {
		t.Fatalf("expected an unsupported-clone report:\n%s", out.String())
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || after.Mode().Perm() != before.Mode().Perm() || string(contents) != payload {
		t.Fatal("unsupported clone changed the working file")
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
	if err := run(context.Background(), &out, dedupMode, repo, ""); err != nil {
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

func TestDedupDRSURIPointerChecksum(t *testing.T) {
	for _, test := range []struct {
		name     string
		checksum string
		want     string
	}{
		{name: "verified", checksum: fmt.Sprintf("sha256 %x\n", sha256.Sum256([]byte(payload))), want: "Success: data/keep.dat"},
		{name: "missing checksum", want: "pointer has no payload checksum"},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo, objectsRoot := newRepo(t, "keep.dat", 0o644)
			if test.checksum != "" {
				requireCloneSupport(t, repo, objectsRoot)
			}
			const uri = "drs://example.org/object"
			working := filepath.Join(repo, "data", "keep.dat")
			pointer := fmt.Sprintf("version https://calypr.github.io/spec/v1\noid %s\nsize %d\n%s", uri, len(payload), test.checksum)
			if err := os.WriteFile(working, []byte(pointer), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, repo, "add", "--", "data/keep.dat")
			if err := os.WriteFile(working, []byte(payload), 0o644); err != nil {
				t.Fatal(err)
			}
			object, err := cache.ObjectPath(objectsRoot, uri)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(object), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(object, []byte(payload), 0o644); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(working)
			if err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			if err := run(t.Context(), &out, dedupMode, repo, ""); err != nil || !strings.Contains(out.String(), test.want) {
				t.Fatalf("dedup = %q, error = %v, want %q", out.String(), err, test.want)
			}
			after, err := os.Stat(working)
			if err != nil {
				t.Fatal(err)
			}
			if replaced := !os.SameFile(before, after); replaced != (test.checksum != "") {
				t.Fatalf("working file replaced = %v with checksum %q", replaced, test.checksum)
			}
		})
	}
}

func TestDedupPreservesValidWorkingFileWithCorruptCache(t *testing.T) {
	repo, objectsRoot := newRepo(t, "keep.dat", 0o644)
	requireCloneSupport(t, repo, objectsRoot)
	bad := bytes.Repeat([]byte{'b'}, len(payload))
	if err := os.WriteFile(cacheObject(objectsRoot), bad, 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(t.Context(), &out, dedupMode, repo, ""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(repo, "data", "keep.dat"))
	if err != nil || string(data) != payload || !strings.Contains(out.String(), "cached object differs from its pointer") {
		t.Fatalf("working file = %q, read error = %v, dedup output = %q", data, err, out.String())
	}
}

func TestDedupRejectsSymlinkedParent(t *testing.T) {
	repo, objectsRoot := newRepo(t, "keep.dat", 0o644)
	requireCloneSupport(t, repo, objectsRoot)
	outside := t.TempDir()
	target := filepath.Join(outside, "keep.dat")
	if err := os.WriteFile(target, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(repo, "data")
	if err := os.Rename(data, data+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, data); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(t.Context(), &out, dedupMode, repo, ""); err == nil || !strings.Contains(err.Error(), "symlink component") {
		t.Fatalf("expected symlink rejection, got %v, %q", err, out.String())
	}
	after, err := os.Stat(target)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("outside file was replaced: %v", err)
	}
}

func TestReportRecognizesEditedClone(t *testing.T) {
	repo, objectsRoot := newRepo(t, "keep.dat", 0o644)
	requireCloneSupport(t, repo, objectsRoot)
	working := filepath.Join(repo, "data", "keep.dat")
	if err := cache.CloneFile(working, cacheObject(objectsRoot), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(working, bytes.Repeat([]byte{'b'}, len(payload)), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(t.Context(), &out, reportOnlyMode, repo, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "m data/keep.dat" {
		t.Fatalf("report = %q, want a modified file", got)
	}
}

func TestDedupHandlesLongFilename(t *testing.T) {
	name := strings.Repeat("a", 240) + ".dat"
	repo, objectsRoot := newRepo(t, name, 0o644)
	requireCloneSupport(t, repo, objectsRoot)
	var out bytes.Buffer
	if err := run(t.Context(), &out, dedupMode, repo, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Success: data/"+name) {
		t.Fatalf("dedup output = %q", out.String())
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
	if err := run(context.Background(), &out, dedupMode, repo, ""); err != nil {
		t.Fatalf("dedup should skip a missing object: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Git LFS object file does not exist") {
		t.Fatalf("expected a missing-object report:\n%s", out.String())
	}
}

func TestDedupIgnoresUntrackedAndUnmanagedFiles(t *testing.T) {
	repo, _ := newRepo(t, "tracked.dat", 0o644)
	chdir(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "data", "stray.txt"), []byte("not tracked"), 0o644); err != nil {
		t.Fatalf("write stray file: %v", err)
	}

	var out bytes.Buffer
	if err := run(context.Background(), &out, dedupMode, repo, ""); err != nil {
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
	err := run(context.Background(), &out, probeMode, repo, "")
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

// reportRepo builds a repository with three tracked files: one duplicate
// (working copy matches the pointer), one modified, and one whose cache
// object was removed.
func reportRepo(t *testing.T) (repo, objectsRoot string) {
	t.Helper()
	repo, objectsRoot = newRepo(t, "dup.dat", 0o644)

	// modified.dat: committed pointer, cached object, altered working copy.
	modified := "modified.dat"
	sum := sha256.Sum256([]byte("modified payload\n"))
	modifiedOID := hex.EncodeToString(sum[:])
	pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + modifiedOID + "\nsize 17\n"
	if err := os.WriteFile(filepath.Join(repo, "data", modified), []byte(pointer), 0o644); err != nil {
		t.Fatalf("write modified pointer: %v", err)
	}
	modifiedDir := filepath.Join(objectsRoot, modifiedOID[:2], modifiedOID[2:4])
	if err := os.MkdirAll(modifiedDir, 0o755); err != nil {
		t.Fatalf("mkdir modified object dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modifiedDir, modifiedOID), []byte("modified payload\n"), 0o644); err != nil {
		t.Fatalf("write modified object: %v", err)
	}

	// missing.dat: committed pointer, no cache object.
	missing := "missing.dat"
	missingOID := strings.Repeat("e", 64)
	pointer = "version https://git-lfs.github.com/spec/v1\noid sha256:" + missingOID + "\nsize 22\n"
	if err := os.WriteFile(filepath.Join(repo, "data", missing), []byte(pointer), 0o644); err != nil {
		t.Fatalf("write missing pointer: %v", err)
	}

	// Commit the pointers without re-adding anything: the working copies of
	// already-tracked files are hydrated payloads, and staging them again
	// would replace the committed pointers with payloads in the index.
	runGit(t, repo, "add", "--", filepath.Join("data", modified), filepath.Join("data", missing))
	runGit(t, repo, "commit", "-qm", "report fixtures")

	// Hydrate working copies only after committing, mirroring newRepo.
	if err := os.WriteFile(filepath.Join(repo, "data", modified), []byte("altered payload!!\n"), 0o644); err != nil {
		t.Fatalf("write modified working file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "data", missing), []byte(payload), 0o644); err != nil {
		t.Fatalf("write missing working file: %v", err)
	}
	return repo, objectsRoot
}

func TestReportClassifiesTrackedFiles(t *testing.T) {
	repo, _ := reportRepo(t)
	chdir(t, repo)

	var out bytes.Buffer
	if err := run(context.Background(), &out, reportOnlyMode, repo, ""); err != nil {
		if errors.Is(err, cache.ErrCloneUnsupported) {
			t.Skipf("test volume does not support file cloning: %v", err)
		}
		t.Fatalf("report: %v\n%s", err, out.String())
	}
	lines := strings.FieldsFunc(strings.TrimSpace(out.String()), func(r rune) bool { return r == '\n' })
	want := map[string]reportMarker{
		"data/dup.dat":      markerDuplicate,
		"data/modified.dat": markerModified,
		"data/missing.dat":  markerMissing,
	}
	if len(lines) != len(want) {
		t.Fatalf("expected %d report lines, got %d:\n%s", len(want), len(lines), out.String())
	}
	for _, line := range lines {
		marker, path, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("malformed report line %q", line)
		}
		expected, ok := want[path]
		if !ok {
			t.Fatalf("unexpected report line %q", line)
		}
		if marker != string(expected) {
			t.Fatalf("line %q: got marker %q, want %q", line, marker, expected)
		}
	}
}

func TestReportContinuesAfterTrackedPathBecomesSymlink(t *testing.T) {
	repo, _ := reportRepo(t)
	path := filepath.Join(repo, "data", "dup.dat")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("modified.dat", path); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(t.Context(), &out, reportSummaryMode, repo, ""); errors.Is(err, cache.ErrCloneUnsupported) {
		t.Skipf("test volume does not support file cloning: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	want := "m data/dup.dat\n? data/missing.dat\nm data/modified.dat\n0 cloned, 0 duplicate, 2 modified, 1 missing\n"
	if got := out.String(); got != want {
		t.Fatalf("report = %q, want %q", got, want)
	}
}

func TestReportSummaryCounts(t *testing.T) {
	repo, _ := reportRepo(t)
	chdir(t, repo)

	var out bytes.Buffer
	if err := run(context.Background(), &out, reportSummaryMode, repo, ""); err != nil {
		if errors.Is(err, cache.ErrCloneUnsupported) {
			t.Skipf("test volume does not support file cloning: %v", err)
		}
		t.Fatalf("report --summary: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "1 duplicate, 1 modified, 1 missing") {
		t.Fatalf("expected per-marker counts:\n%s", out.String())
	}
}

func TestReportSummaryRequiresReport(t *testing.T) {
	Cmd.Flags().Set("summary", "true")
	Cmd.Flags().Set("report", "false")
	t.Cleanup(func() {
		_ = Cmd.Flags().Set("summary", "false")
		_ = Cmd.Flags().Set("report", "false")
	})

	var out bytes.Buffer
	Cmd.SetOut(&out)
	Cmd.SetArgs(nil)
	err := Cmd.RunE(Cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "--summary requires --report") {
		t.Fatalf("expected a usage error, got %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected no output, got %q", out.String())
	}
}

func TestReportWinsOverTest(t *testing.T) {
	repo, _ := reportRepo(t)
	chdir(t, repo)

	var out bytes.Buffer
	cmd := *Cmd
	cmd.SetContext(t.Context())
	cmd.SetOut(&out)
	previousTest, previousReport := testMode, reportMode
	testMode, reportMode = true, true
	t.Cleanup(func() { testMode, reportMode = previousTest, previousReport })
	if err := cmd.RunE(&cmd, nil); err != nil {
		if errors.Is(err, cache.ErrCloneUnsupported) {
			t.Skipf("test volume does not support file cloning: %v", err)
		}
		t.Fatalf("report: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "OK:") {
		t.Fatalf("--report must not print the --test confirmation:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "data/dup.dat") {
		t.Fatalf("expected tracked files in the report:\n%s", out.String())
	}
}

func TestReportLeavesCheckoutUntouched(t *testing.T) {
	repo, _ := reportRepo(t)
	chdir(t, repo)

	before, err := os.ReadFile(filepath.Join(repo, "data", "dup.dat"))
	if err != nil {
		t.Fatalf("read working file: %v", err)
	}
	rootEntries := directoryNames(t, repo)
	dataDir := filepath.Join(repo, "data")
	dataEntries := directoryNames(t, dataDir)
	var out bytes.Buffer
	if err := run(context.Background(), &out, reportOnlyMode, repo, ""); err != nil {
		if errors.Is(err, cache.ErrCloneUnsupported) {
			t.Skipf("test volume does not support file cloning: %v", err)
		}
		t.Fatalf("report: %v\n%s", err, out.String())
	}
	after, err := os.ReadFile(filepath.Join(repo, "data", "dup.dat"))
	if err != nil {
		t.Fatalf("read working file: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("--report modified a working file")
	}
	if got := directoryNames(t, repo); !slices.Equal(got, rootEntries) {
		t.Fatalf("report changed worktree root entries: got %v, want %v", got, rootEntries)
	}
	if got := directoryNames(t, dataDir); !slices.Equal(got, dataEntries) {
		t.Fatalf("report changed data directory entries: got %v, want %v", got, dataEntries)
	}
}

func directoryNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	return names
}

func scopedRepo(t *testing.T) (repo, objectsRoot string) {
	t.Helper()
	repo = t.TempDir()
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "config", "user.email", "test@example.com")
	runGit(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.dat filter=drs diff=drs merge=drs -text\n"), 0o644); err != nil {
		t.Fatalf("write .gitattributes: %v", err)
	}
	paths := []string{
		filepath.Join("data", "keep.dat"),
		filepath.Join("data", "nested", "deep.dat"),
		filepath.Join("other", "top.dat"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Join(repo, filepath.Dir(path)), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		sum := sha256.Sum256([]byte(payload))
		oid := hex.EncodeToString(sum[:])
		pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + oid + "\nsize " + strconv.Itoa(len(payload)) + "\n"
		if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(path)), []byte(pointer), 0o644); err != nil {
			t.Fatalf("write pointer %s: %v", path, err)
		}
	}
	runGit(t, repo, "add", "--", ".")
	runGit(t, repo, "commit", "-qm", "scoped fixtures")

	objectsRoot = filepath.Join(repo, ".git", "lfs", "objects")
	sum := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(sum[:])
	objectDir := filepath.Join(objectsRoot, oid[:2], oid[2:4])
	if err := os.MkdirAll(objectDir, 0o755); err != nil {
		t.Fatalf("mkdir object dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(objectDir, oid), []byte(payload), 0o644); err != nil {
		t.Fatalf("write object: %v", err)
	}
	for _, path := range paths {
		hydrated := filepath.Join(repo, filepath.FromSlash(path))
		if err := os.WriteFile(hydrated, []byte(payload), 0o600); err != nil {
			t.Fatalf("hydrate %s: %v", path, err)
		}
		if err := os.Chmod(hydrated, 0o644); err != nil {
			t.Fatalf("chmod %s: %v", path, err)
		}
	}
	return repo, objectsRoot
}

func reportMarkers(out string) []string {
	var markers []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		marker, _, _ := strings.Cut(line, " ")
		markers = append(markers, marker)
	}
	return markers
}

func TestReportScopedToDirectory(t *testing.T) {
	repo, _ := scopedRepo(t)
	chdir(t, repo)

	var out bytes.Buffer
	if err := run(context.Background(), &out, reportOnlyMode, repo, "data"); err != nil {
		if errors.Is(err, cache.ErrCloneUnsupported) {
			t.Skipf("test volume does not support file cloning: %v", err)
		}
		t.Fatalf("report: %v\n%s", err, out.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 scoped report lines, got %d:\n%s", len(lines), out.String())
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "d data/") {
			t.Fatalf("unexpected scoped report line %q", line)
		}
	}
	if !strings.Contains(out.String(), "data/nested/deep.dat") {
		t.Fatalf("scoped report should include nested files:\n%s", out.String())
	}
	if strings.Contains(out.String(), "other/top.dat") {
		t.Fatalf("scoped report leaked files outside the scope:\n%s", out.String())
	}
}

func TestReportScopedToNestedDirectory(t *testing.T) {
	repo, _ := scopedRepo(t)
	chdir(t, repo)

	var out bytes.Buffer
	if err := run(context.Background(), &out, reportOnlyMode, repo, "data/nested"); err != nil {
		if errors.Is(err, cache.ErrCloneUnsupported) {
			t.Skipf("test volume does not support file cloning: %v", err)
		}
		t.Fatalf("report: %v\n%s", err, out.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 || lines[0] != "d data/nested/deep.dat" {
		t.Fatalf("expected only the nested file, got:\n%s", out.String())
	}
}

func TestReportScopedSummaryCounts(t *testing.T) {
	repo, _ := scopedRepo(t)
	chdir(t, repo)

	var out bytes.Buffer
	if err := run(context.Background(), &out, reportSummaryMode, repo, "data"); err != nil {
		if errors.Is(err, cache.ErrCloneUnsupported) {
			t.Skipf("test volume does not support file cloning: %v", err)
		}
		t.Fatalf("report --summary: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "2 duplicate") {
		t.Fatalf("expected scoped duplicate counts:\n%s", out.String())
	}
}

func TestDedupScopedClonesOnlyScopedFiles(t *testing.T) {
	repo, objectsRoot := scopedRepo(t)
	requireCloneSupport(t, repo, objectsRoot)
	chdir(t, repo)

	var out bytes.Buffer
	if err := run(context.Background(), &out, dedupMode, repo, "data"); err != nil {
		t.Fatalf("scoped dedup: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Success: data/keep.dat") || !strings.Contains(out.String(), "Success: data/nested/deep.dat") {
		t.Fatalf("expected scoped files to be cloned:\n%s", out.String())
	}
	if strings.Contains(out.String(), "other/top.dat") {
		t.Fatalf("scoped dedup touched files outside the scope:\n%s", out.String())
	}

	// The out-of-scope working file must remain untouched content-wise and
	// must not have been replaced by a clone of the cache object. Content is
	// the reliable check: a private copy and a clone of the object are
	// byte-identical here, but a clone would have re-staged the file.
	objectContents, err := os.ReadFile(cacheObject(objectsRoot))
	if err != nil {
		t.Fatalf("read cache object: %v", err)
	}
	topContents, err := os.ReadFile(filepath.Join(repo, "other", "top.dat"))
	if err != nil {
		t.Fatalf("read other/top.dat: %v", err)
	}
	if !bytes.Equal(objectContents, topContents) {
		t.Fatal("other/top.dat changed despite being outside the scope")
	}
	for _, path := range []string{filepath.Join("data", "keep.dat"), filepath.Join("data", "nested", "deep.dat")} {
		contents, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(path)))
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !bytes.Equal(contents, objectContents) {
			t.Fatalf("%s does not match the cached object", path)
		}
	}
}

func TestResolveScopeRejectsInvalidPaths(t *testing.T) {
	repo, _ := scopedRepo(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	chdir(t, repo)

	for _, argument := range []string{"..", filepath.Join("..", "elsewhere")} {
		if _, err := resolveScope(repo, argument); err == nil {
			t.Fatalf("resolveScope(%q): expected an error", argument)
		}
	}
	if _, err := resolveScope(repo, "missing-dir"); err == nil {
		t.Fatal("resolveScope(missing-dir): expected an error")
	}

	scope, err := resolveScope(repo, "data/nested")
	if err != nil {
		t.Fatalf("resolveScope(data/nested): %v", err)
	}
	if scope != "data/nested" {
		t.Fatalf("resolveScope(data/nested) = %q", scope)
	}

	// Absolute paths resolve to the same repo-relative scope.
	abs := filepath.Join(repo, "data")
	scope, err = resolveScope(repo, abs)
	if err != nil {
		t.Fatalf("resolveScope(absolute): %v", err)
	}
	if scope != "data" {
		t.Fatalf("resolveScope(absolute) = %q", scope)
	}
}

func TestResolveScopeRejectsPathOutsideRepository(t *testing.T) {
	repo, _ := scopedRepo(t)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}

	if _, err := resolveScope(repo, outside); err == nil {
		t.Fatal("resolveScope(outside repo): expected an error")
	}
}

func TestDedupReclonesExistingClone(t *testing.T) {
	const mode = 0o755
	repo, objectsRoot := newRepo(t, "clone.dat", mode)
	requireCloneSupport(t, repo, objectsRoot)

	dir := filepath.Join(repo, "data")
	workingPath := filepath.Join(dir, "clone.dat")
	before := directoryNames(t, dir)
	var out bytes.Buffer
	for attempt := 1; attempt <= 2; attempt++ {
		out.Reset()
		if err := run(t.Context(), &out, dedupMode, repo, ""); err != nil {
			t.Fatalf("dedup run %d: %v\n%s", attempt, err, out.String())
		}
		if !strings.Contains(out.String(), "Success: data/clone.dat") {
			t.Fatalf("dedup run %d must clone the file:\n%s", attempt, out.String())
		}
		info, err := os.Stat(workingPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != mode {
			t.Fatalf("dedup run %d: mode = %v, want %v", attempt, got, os.FileMode(mode))
		}
		for _, path := range []string{workingPath, cacheObject(objectsRoot)} {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != payload {
				t.Fatalf("dedup run %d: %s = %q, want %q", attempt, path, data, payload)
			}
		}
		if got := directoryNames(t, dir); !slices.Equal(got, before) {
			t.Fatalf("dedup run %d changed directory entries: got %v, want %v", attempt, got, before)
		}
	}

	out.Reset()
	if err := run(t.Context(), &out, reportOnlyMode, repo, ""); err != nil {
		t.Fatalf("report after clone: %v\n%s", err, out.String())
	}
	if got := strings.TrimSpace(out.String()); got != "c data/clone.dat" {
		t.Fatalf("report after clone = %q, want the clone marker", got)
	}
}
