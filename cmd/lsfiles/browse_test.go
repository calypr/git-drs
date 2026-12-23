package lsfiles

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/calypr/git-drs/internal/lfs"
)

func TestCollectBrowseListingsDefaultShowsVisibleFilesAndDirectories(t *testing.T) {
	dir := t.TempDir()
	writeBrowseFile(t, filepath.Join(dir, "visible.txt"), "content")
	writeBrowseFile(t, filepath.Join(dir, ".hidden"), "hidden")
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeBrowseFile(t, filepath.Join(dir, "subdir", "inside.txt"), "content")

	withWorkingDirectory(t, dir)
	listings, err := collectBrowseListings(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listings) != 1 {
		t.Fatalf("got %d listings, want 1", len(listings))
	}
	if got, want := browseEntryNames(listings[0].entries), []string{"subdir", "visible.txt"}; !slices.Equal(got, want) {
		t.Fatalf("visible entries = %v, want %v", got, want)
	}
}

func TestCollectBrowseListingsPathOperands(t *testing.T) {
	dir := t.TempDir()
	subdir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeBrowseFile(t, filepath.Join(subdir, "inside.txt"), "content")
	file := filepath.Join(dir, "file.txt")
	writeBrowseFile(t, file, "content")

	listings, err := collectBrowseListings([]string{subdir, file})
	if err != nil {
		t.Fatal(err)
	}
	if len(listings) != 2 {
		t.Fatalf("got %d listings, want 2", len(listings))
	}
	if got, want := browseEntryNames(listings[0].entries), []string{"inside.txt"}; !slices.Equal(got, want) {
		t.Fatalf("directory operand entries = %v, want %v", got, want)
	}
	if got, want := browseEntryNames(listings[1].entries), []string{file}; !slices.Equal(got, want) {
		t.Fatalf("file operand entry = %v, want %v", got, want)
	}
}

func TestCollectBrowseListingsExplicitBrokenSymlink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken-link")
	if err := os.Symlink("missing-target", path); err != nil {
		t.Skipf("create symlink: %v", err)
	}

	listings, err := collectBrowseListings([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := browseEntryNames(listings[0].entries), []string{path}; !slices.Equal(got, want) {
		t.Fatalf("broken symlink operand = %v, want %v", got, want)
	}
}

func TestBrowseFileStatusOutsideGitRepo(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "plain.txt")
	writeBrowseFile(t, file, "content")

	if got := browseFileStatus(file); got != statusUntracked {
		t.Fatalf("status = %q, want %q", got, statusUntracked)
	}
}

func TestBrowseFileStatusPointerAndLocalized(t *testing.T) {
	dir := t.TempDir()
	pointer := filepath.Join(dir, "pointer.bin")
	writeBrowseFile(t, pointer, "version https://git-lfs.github.com/spec/v1\noid sha256:8e4b4a2f0a1a4a1e9d3f6f2b1a0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c\nsize 12345\n")
	localized := filepath.Join(dir, "localized.bin")
	writeBrowseFile(t, localized, "full object content")

	isTrackedFile = func(string) (bool, error) { return true, nil }
	t.Cleanup(func() { isTrackedFile = lfs.IsLFSTracked })

	if got := browseFileStatus(pointer); got != statusPointer {
		t.Fatalf("pointer status = %q, want %q", got, statusPointer)
	}
	if got := browseFileStatus(localized); got != statusLocalized {
		t.Fatalf("localized status = %q, want %q", got, statusLocalized)
	}
}

func browseEntryNames(entries []browseEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.name)
	}
	return names
}

func withWorkingDirectory(t *testing.T, dir string) {
	t.Helper()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(previous); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})
}

func writeBrowseFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}
