package dedup

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/calypr/git-drs/pkg/git"
	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
)

// report renders per-file results and the run summary.
type report struct {
	w          io.Writer
	cloned     int
	skipped    int
	dedupBytes int64
}

func (r *report) record(path string, size int64, result outcome, err error) {
	if result == cloned {
		r.cloned++
		r.dedupBytes += size
		_, _ = fmt.Fprintf(r.w, "Success: %s (Size: %d)\n", path, size)
		return
	}
	r.skipped++
	reason := skipReason(result)
	if err != nil {
		reason = err.Error()
	}
	_, _ = fmt.Fprintf(r.w, "Skipped: %s (Size: %d): %s\n", path, size, reason)
}

func skipReason(result outcome) string {
	switch result {
	case missingObject:
		return "Git LFS object file does not exist"
	case altered:
		return "working copy differs from its pointer"
	case invalidCache:
		return "cached object differs from its pointer"
	case noChecksum:
		return "pointer has no payload checksum"
	case skipped:
		return "working copy is not a regular file"
	case unsafeMetadata:
		return cache.ErrCloneMetadata.Error()
	case unsupported:
		return "copy-on-write cloning is not supported"
	default:
		return "unknown outcome"
	}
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

func writeReport(ctx context.Context, stdout io.Writer, summary bool, root, objectsRoot string, files []lfs.LfsFileInfo) error {
	counts := make(map[reportMarker]int)
	for _, info := range files {
		marker, err := classify(ctx, root, objectsRoot, info)
		if err != nil {
			return fmt.Errorf("dedup: classify %s: %w", info.Name, err)
		}
		counts[marker]++
		_, _ = fmt.Fprintf(stdout, "%c %s\n", marker, info.Name)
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
	if errors.Is(err, git.ErrWorktreeSymlink) {
		return markerModified, nil
	}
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
	if !cache.SameCloneDevice(pair.workingInfo, pair.objectInfo) {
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
	if err := cache.CheckCloneSourceMetadata(pair.object); errors.Is(err, cache.ErrCloneMetadata) {
		return markerModified, nil
	} else if err != nil {
		return 0, err
	}
	if err := cache.CheckCloneDestinationMetadata(pair.working, pair.workingInfo); errors.Is(err, cache.ErrCloneMetadata) {
		return markerModified, nil
	} else if err != nil {
		return 0, err
	}
	return markerDuplicate, nil
}
