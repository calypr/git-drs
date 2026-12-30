package lsfiles

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
	listings, err := collectBrowseListings(t.Context(), nil)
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

	listings, err := collectBrowseListings(t.Context(), []string{subdir, file})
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

	listings, err := collectBrowseListings(t.Context(), []string{path})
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

	withWorkingDirectory(t, dir)
	listings, err := collectBrowseListings(t.Context(), []string{file})
	if err != nil {
		t.Fatal(err)
	}
	if got := listings[0].entries[0].status; got != statusUntracked {
		t.Fatalf("status = %q, want %q", got, statusUntracked)
	}
}

func TestBrowseClassifiesTrackedFilesWithColon(t *testing.T) {
	dir := t.TempDir()
	withWorkingDirectory(t, dir)
	if output, err := exec.Command("git", "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v, %s", err, output)
	}
	writeBrowseFile(t, ".gitattributes", "*.bin filter=drs\n")
	writeBrowseFile(t, "pointer:one.bin", "version https://git-lfs.github.com/spec/v1\noid sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\nsize 12345\n")
	writeBrowseFile(t, "localized.bin", "full object content")
	writeBrowseFile(t, "large.bin", strings.Repeat("x", 128<<10))
	writeBrowseFile(t, "plain.txt", "untracked content")

	listings, err := collectBrowseListings(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []browseEntry{
		{name: "large.bin", status: statusLocalized},
		{name: "localized.bin", status: statusLocalized},
		{name: "plain.txt", status: statusUntracked},
		{name: "pointer:one.bin", status: statusPointer},
	}
	if got := listings[0].entries; !slices.Equal(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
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
