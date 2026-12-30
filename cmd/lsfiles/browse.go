package lsfiles

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/calypr/git-drs/pkg/git"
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

func collectBrowseListings(ctx context.Context, paths []string) ([]browseListing, error) {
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
			status := browseStatus("")
			if info.Mode().IsRegular() {
				status = statusUntracked
			}
			listing.entries = []browseEntry{{name: path, status: status}}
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
				status = statusUntracked
			}
			listing.entries = append(listing.entries, browseEntry{name: entry.Name(), status: status})
		}
		listings = append(listings, listing)
	}

	classifyBrowseEntries(ctx, listings)
	return listings, nil
}

func classifyBrowseEntries(ctx context.Context, listings []browseListing) {
	root, err := git.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	entriesByPath := make(map[string][]*browseEntry)
	var paths []string
	for i := range listings {
		listing := &listings[i]
		for j := range listing.entries {
			entry := &listing.entries[j]
			if entry.status != statusUntracked {
				continue
			}
			path := entry.name
			if listing.directory {
				path = filepath.Join(listing.operand, path)
			}
			absolute, err := filepath.Abs(path)
			if err != nil {
				continue
			}
			relative, err := filepath.Rel(root, absolute)
			if err != nil || !filepath.IsLocal(relative) {
				absolute, err = filepath.EvalSymlinks(absolute)
				if err != nil {
					continue
				}
				relative, err = filepath.Rel(root, absolute)
				if err != nil || !filepath.IsLocal(relative) {
					continue
				}
			}
			relative = filepath.ToSlash(relative)
			if len(entriesByPath[relative]) == 0 {
				paths = append(paths, relative)
			}
			entriesByPath[relative] = append(entriesByPath[relative], entry)
		}
	}
	tracked, err := lfs.FilterLFSTrackedPaths(ctx, root, paths)
	if err != nil {
		return
	}
	for _, path := range tracked {
		status := browseFileStatus(filepath.Join(root, filepath.FromSlash(path)))
		for _, entry := range entriesByPath[path] {
			entry.status = status
		}
	}
}

func browseFileStatus(path string) browseStatus {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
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
