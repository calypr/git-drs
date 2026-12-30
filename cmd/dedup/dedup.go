package dedup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

// outcome describes what dedup decided about one working file.
type outcome int

const (
	// cloned means the working file is now a copy-on-write clone of its object.
	cloned outcome = iota
	// missingObject means the cache holds no object for the pointer.
	missingObject
	// altered means the working file no longer matches its pointer.
	altered
	// skippedOutcome means the file was intentionally left alone.
	skippedOutcome
	// unsupported means the platform or file cannot host a clone.
	unsupported
)

func (o outcome) String() string {
	switch o {
	case cloned:
		return "cloned"
	case missingObject:
		return "Git LFS object file does not exist"
	case altered:
		return "working copy differs from its pointer"
	case skippedOutcome:
		return "skipped"
	case unsupported:
		return "copy-on-write cloning is not supported"
	default:
		return "skipped"
	}
}

// dedupFile re-creates one working file as a clone of its cached LFS object.
// Cloning is cheap, so every eligible file is cloned even if it already is a
// clone (the way git-lfs dedup behaves); --report is where already-cloned
// files are identified. The returned outcome describes a skip; a non-nil
// error is reported as a failure and aborts nothing else.
func dedupFile(ctx context.Context, root, objectsRoot string, info lfs.LfsFileInfo) (outcome, error) {
	oid := strings.TrimSpace(info.Oid)
	if oid == "" {
		return missingObject, nil
	}
	objectPath, err := cachedObjectPath(objectsRoot, oid)
	if err != nil {
		return missingObject, err
	}
	objectInfo, err := os.Stat(objectPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return missingObject, nil
		}
		return 0, err
	}

	path := filepath.Join(root, filepath.FromSlash(info.Name))
	workingInfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return missingObject, nil
		}
		return 0, err
	}
	if !workingInfo.Mode().IsRegular() {
		// Symlinks and other special files are not payload containers.
		return skippedOutcome, nil
	}
	if workingInfo.Size() != info.Size || workingInfo.Size() != objectInfo.Size() {
		return altered, nil
	}
	if !pointer.IsDRSURI(oid) {
		// A DRS URI pointer names the object without a payload checksum, so the
		// size match above is the only verification available for those.
		match, err := cache.FileMatchesSHA256Context(ctx, path, oid)
		if err != nil {
			return 0, err
		}
		if !match {
			return altered, nil
		}
	}
	if err := cache.CloneFileOverwrite(path, objectPath); err != nil {
		if errors.Is(err, cache.ErrCloneUnsupported) {
			return unsupported, nil
		}
		return 0, fmt.Errorf("clone: %w", err)
	}
	return cloned, nil
}
