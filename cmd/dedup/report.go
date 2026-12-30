package dedup

import (
	"context"
	"fmt"
	"io"
	"sort"

	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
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

func (r *report) record(path string, size int64, reason string) {
	if reason == "" {
		r.cloned++
		r.dedupBytes += size
		_, _ = fmt.Fprintf(r.w, "Success: %s (Size: %d)\n", path, size)
		return
	}
	r.skipped++
	_, _ = fmt.Fprintf(r.w, "Skipped: %s (Size: %d): %s\n", path, size, reason)
}

func (r *report) write(failed int) {
	files := "files"
	if r.cloned == 1 {
		files = "file"
	}
	status := "Finished successfully."
	if failed > 0 {
		status = fmt.Sprintf("Finished with %d error(s).", failed)
	}
	_, _ = fmt.Fprintf(r.w, "\n%s\n  De-duplicated  size: %d bytes\n  count: %d %s, skipped: %d\n",
		status, r.dedupBytes, r.cloned, files, r.skipped)
}

// reportMarker identifies the --report status of one tracked file.
type reportMarker byte

const (
	// markerCloned means the working file is already a clone of its cache object.
	markerCloned reportMarker = 'c'
	// markerDuplicate means the working file matches its pointer and cache
	// object, so it is a candidate for deduplication.
	markerDuplicate reportMarker = 'd'
	// markerModified means the working file cannot be safely deduplicated.
	markerModified reportMarker = 'm'
	// markerMissing means the cache holds no object for the file.
	markerMissing reportMarker = '?'
)

// runReport scans the checkout and prints a "<marker> <path>" line per tracked
// file without touching any working file. When summary is true it also prints
// per-marker counts. Clone support is probed first so an unsupported platform
// fails the same way --test fails, without listing files.
func runReport(ctx context.Context, stdout io.Writer, summary bool, root, scope string) error {
	if err := probeSupport(root); err != nil {
		return err
	}

	objectsRoot, err := cache.ResolveObjectsRootIn(ctx, root)
	if err != nil {
		return fmt.Errorf("dedup: resolve LFS objects root: %w", err)
	}
	tracked, err := inventoryTrackedFiles(ctx, root, scope)
	if err != nil {
		return fmt.Errorf("dedup: inventory tracked files: %w", err)
	}
	if len(tracked) == 0 {
		_, _ = fmt.Fprintln(stdout, "No Git LFS files are tracked in this checkout.")
		return nil
	}

	counts := make(map[reportMarker]int)
	for _, path := range sortedPaths(tracked) {
		marker, err := classify(ctx, root, objectsRoot, tracked[path])
		if err != nil {
			return fmt.Errorf("dedup: classify %s: %w", path, err)
		}
		counts[marker]++
		_, _ = fmt.Fprintf(stdout, "%c %s\n", marker, path)
	}
	if summary {
		_, _ = fmt.Fprintf(stdout, "%d cloned, %d duplicate, %d modified, %d missing\n",
			counts[markerCloned], counts[markerDuplicate], counts[markerModified], counts[markerMissing])
	}
	return nil
}

// classify decides the --report marker for one tracked file without touching
// the working tree.
func classify(ctx context.Context, root, objectsRoot string, info lfs.LfsFileInfo) (reportMarker, error) {
	pair, result, err := inspectFile(ctx, root, objectsRoot, info)
	if err != nil {
		return 0, err
	}
	switch result {
	case missingObject:
		return markerMissing, nil
	case eligible:
	default:
		return markerModified, nil
	}
	matches, err := cache.FileMatchesSHA256Context(ctx, pair.object, pair.checksum)
	if err != nil {
		return 0, err
	}
	if !matches {
		return markerModified, nil
	}
	if cache.ClonedFrom(pair.working, pair.object, pair.workingInfo, pair.objectInfo) {
		return markerCloned, nil
	}
	return markerDuplicate, nil
}
