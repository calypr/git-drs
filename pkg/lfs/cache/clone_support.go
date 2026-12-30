package cache

import (
	"context"
	"errors"
	"os"

	"github.com/calypr/git-drs/pkg/git"
)

var (
	ErrCloneUnsupported        = errors.New("copy-on-write cloning is not supported")
	ErrCloneSourceMismatch     = errors.New("cached object differs from its pointer")
	ErrCloneMetadata           = errors.New("cannot preserve working file metadata")
	ErrCloneDestinationChanged = errors.New("working copy changed during deduplication")
)

// CloneFile stages a clone beside path and replaces the existing regular file.
func CloneFile(path, src string, mode os.FileMode) error {
	return cloneFile(path, src, mode, nil)
}

// CloneVerifiedFile checks the staged bytes and the destination before replacement.
func CloneVerifiedFile(ctx context.Context, root, name, src string, info os.FileInfo, checksum string) error {
	path, err := git.SafeWorktreePath(root, name)
	if err != nil {
		return err
	}
	return cloneFile(path, src, info.Mode().Perm(), func(staged string) error {
		matches, err := FileMatchesSHA256Context(ctx, staged, checksum)
		if err != nil {
			return err
		}
		if !matches {
			return ErrCloneSourceMismatch
		}
		if _, err := git.SafeWorktreePath(root, name); err != nil {
			return err
		}
		current, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return ErrCloneDestinationChanged
		}
		if err != nil {
			return err
		}
		if !os.SameFile(info, current) || current.Size() != info.Size() ||
			current.ModTime() != info.ModTime() || current.Mode() != info.Mode() {
			return ErrCloneDestinationChanged
		}
		return nil
	})
}
