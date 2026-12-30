package lsfiles

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

// browseStatus marks the Git-LFS state of a listed file entry.
type browseStatus string

const (
	statusUntracked browseStatus = "x" // not LFS-tracked
	statusPointer   browseStatus = "-" // content is an LFS pointer; full object not local
	statusLocalized browseStatus = "*" // LFS-tracked and the full object is present
)

type browseEntry struct {
	name   string
	status browseStatus
}

type browseListing struct {
	operand   string
	directory bool
	entries   []browseEntry
}

func collectBrowseListings(paths []string) ([]browseListing, error) {
	if len(paths) == 0 {
		paths = []string{"."}
	}

	listings := make([]browseListing, 0, len(paths))
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", path, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			targetInfo, err := os.Stat(path)
			if err == nil && targetInfo.IsDir() {
				info = targetInfo
			}
		}

		listing := browseListing{operand: path, directory: info.IsDir()}
		if !info.IsDir() {
			listing.entries = []browseEntry{{name: path, status: browseFileStatus(path)}}
			listings = append(listings, listing)
			continue
		}

		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, fmt.Errorf("read directory %s: %w", path, err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			status := browseStatus("")
			if entry.Type().IsRegular() {
				status = browseFileStatus(filepath.Join(path, entry.Name()))
			}
			listing.entries = append(listing.entries, browseEntry{name: entry.Name(), status: status})
		}
		listings = append(listings, listing)
	}

	return listings, nil
}

// isTrackedFile is a seam for tests; it reports whether git tracks the path
// through the LFS filter.
var isTrackedFile = lfs.IsLFSTracked

// browseFileStatus reports the Git-LFS state of a regular file:
// "x" when the file is not LFS-tracked, "-" when its content is an LFS
// pointer, and "*" when it is LFS-tracked with the full object present.
func browseFileStatus(path string) browseStatus {
	tracked, err := isTrackedFile(path)
	if err != nil || !tracked {
		return statusUntracked
	}
	file, err := os.Open(path)
	if err != nil {
		return statusUntracked
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return statusUntracked
	}
	if stat.Size() > pointer.MaxFileBytes {
		return statusLocalized
	}
	payload, err := io.ReadAll(io.LimitReader(file, pointer.MaxFileBytes+1))
	if err != nil {
		return statusUntracked
	}
	if int64(len(payload)) > pointer.MaxFileBytes {
		return statusLocalized
	}
	if _, ok := pointer.Parse(string(payload)); ok {
		return statusPointer
	}
	return statusLocalized
}
