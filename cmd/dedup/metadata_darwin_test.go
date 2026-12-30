package dedup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReportMarksCacheObjectWithExtendedAttributesIneligible(t *testing.T) {
	repo, objectsRoot := newRepo(t, "keep.dat", 0o644)
	requireCloneSupport(t, repo, objectsRoot)
	working := filepath.Join(repo, "data", "keep.dat")
	before, err := os.Stat(working)
	if err != nil {
		t.Fatal(err)
	}

	const attribute = "user.git-drs-test"
	if err := unix.Setxattr(cacheObject(objectsRoot), attribute, []byte("cache metadata"), 0); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := run(t.Context(), &out, reportSummaryMode, repo, ""); err != nil {
		t.Fatal(err)
	}
	want := "m data/keep.dat\n0 cloned, 0 duplicate, 1 modified, 0 missing\n"
	if got := out.String(); got != want {
		t.Fatalf("report = %q, want %q", got, want)
	}

	out.Reset()
	if err := run(t.Context(), &out, dedupMode, repo, ""); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(working)
	if err != nil || !os.SameFile(before, after) || !strings.Contains(out.String(), "Skipped: data/keep.dat") {
		t.Fatalf("dedup modified an ineligible file: %v, output %q", err, out.String())
	}
}
