package dedup

import (
	"fmt"
	"io"
	"sort"

	"github.com/calypr/git-drs/pkg/lfs"
)

// sortedPaths returns the tracked paths in a stable order so that repeated runs
// and test output agree.
func sortedPaths(tracked map[string]lfs.LfsFileInfo) []string {
	paths := make([]string, 0, len(tracked))
	for path := range tracked {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

// report renders per-file results and the run summary.
type report struct {
	w          io.Writer
	cloned     int
	skipped    int
	dedupBytes int64
}

func newReport(w io.Writer) *report {
	return &report{w: w}
}

func (r *report) record(kind outcome, path string, size int64, reason string) {
	if reason == "" {
		if kind == cloned {
			r.cloned++
			r.dedupBytes += size
		}
		_, _ = fmt.Fprintf(r.w, "Success: %s (Size: %d)\n", path, size)
		return
	}
	r.skipped++
	_, _ = fmt.Fprintf(r.w, "Skipped: %s (Size: %d): %s\n", path, size, reason)
}

func (r *report) write() {
	files := "files"
	if r.cloned == 1 {
		files = "file"
	}
	_, _ = fmt.Fprintf(r.w, "\nFinished successfully.\n  De-duplicated  size: %d bytes\n  count: %d %s, skipped: %d\n",
		r.dedupBytes, r.cloned, files, r.skipped)
}
