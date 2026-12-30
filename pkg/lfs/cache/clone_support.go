package cache

import (
	"context"
	"errors"
	"os"
)

var (
	ErrCloneUnsupported        = errors.New("copy-on-write cloning is not supported")
	ErrCloneSourceMismatch     = errors.New("cached object differs from its pointer")
	ErrCloneDestinationChanged = errors.New("working copy changed during deduplication")
)

// CloneFile stages a clone beside path and replaces the existing regular file.
func CloneFile(path, src string, mode os.FileMode) error {
	return cloneFile(path, src, mode, nil)
}

// CloneVerifiedFile checks the staged bytes and the destination before replacement.
func CloneVerifiedFile(ctx context.Context, path, src string, info os.FileInfo, checksum string) error {
	return cloneFile(path, src, info.Mode().Perm(), func(staged string) error {
		matches, err := FileMatchesSHA256Context(ctx, staged, checksum)
		if err != nil {
			return err
		}
		if !matches {
			return ErrCloneSourceMismatch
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
