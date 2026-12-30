package dedup

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

type outcome string

const (
	eligible      outcome = ""
	cloned        outcome = "cloned"
	missingObject outcome = "Git LFS object file does not exist"
	altered       outcome = "working copy differs from its pointer"
	invalidCache  outcome = "cached object differs from its pointer"
	noChecksum    outcome = "pointer has no payload checksum"
	skipped       outcome = "working copy is not a regular file"
	unsupported   outcome = "copy-on-write cloning is not supported"
)

type filePair struct {
	working, object         string
	workingInfo, objectInfo os.FileInfo
	checksum                string
}

func inspectFile(ctx context.Context, root, objectsRoot string, info lfs.LfsFileInfo) (filePair, outcome, error) {
	oid := info.Oid
	object, err := cache.ObjectPath(objectsRoot, oid)
	if err != nil {
		return filePair{}, missingObject, err
	}
	objectInfo, err := os.Lstat(object)
	if errors.Is(err, os.ErrNotExist) {
		return filePair{}, missingObject, nil
	}
	if err != nil {
		return filePair{}, "", err
	}
	working := filepath.Join(root, filepath.FromSlash(info.Name))
	workingInfo, err := os.Lstat(working)
	if errors.Is(err, os.ErrNotExist) {
		return filePair{}, skipped, nil
	}
	if err != nil {
		return filePair{}, "", err
	}
	if !workingInfo.Mode().IsRegular() {
		return filePair{}, skipped, nil
	}
	if !objectInfo.Mode().IsRegular() || objectInfo.Size() != info.Size {
		return filePair{}, invalidCache, nil
	}
	if workingInfo.Size() != info.Size {
		return filePair{}, altered, nil
	}
	checksum := info.SHA256
	if pointer.IsSHA256(oid) && !info.Placeholder {
		checksum = oid
	}
	if checksum == "" {
		return filePair{}, noChecksum, nil
	}
	matches, err := cache.FileMatchesSHA256Context(ctx, working, checksum)
	if err != nil {
		return filePair{}, "", err
	}
	if !matches {
		return filePair{}, altered, nil
	}
	return filePair{working, object, workingInfo, objectInfo, checksum}, eligible, nil
}

func dedupFile(ctx context.Context, root, objectsRoot string, info lfs.LfsFileInfo) (outcome, error) {
	pair, result, err := inspectFile(ctx, root, objectsRoot, info)
	if result != eligible || err != nil {
		return result, err
	}
	err = cache.CloneVerifiedFile(ctx, pair.working, pair.object, pair.workingInfo, pair.checksum)
	switch {
	case err == nil:
		return cloned, nil
	case errors.Is(err, cache.ErrCloneUnsupported):
		return unsupported, nil
	case errors.Is(err, cache.ErrCloneSourceMismatch):
		return invalidCache, nil
	default:
		return "", err
	}
}
