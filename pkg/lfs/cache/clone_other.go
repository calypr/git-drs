//go:build !darwin && !linux

package cache

import (
	"fmt"
	"os"
)

// TryCloneTemp requests the platform copy-on-write optimization when available.
func TryCloneTemp(_ *os.File, _ string) (*os.File, func()) {
	return nil, nil
}

// TryCloneTempFromPath requests a clone of a worktree file when available.
func TryCloneTempFromPath(_, _ string) (*os.File, func()) {
	return nil, nil
}

func cloneFile(string, string, os.FileMode, func(string) error) error {
	return fmt.Errorf("%w: unsupported platform", ErrCloneUnsupported)
}

// CheckCloneDestinationMetadata reports that the platform cannot clone files.
func CheckCloneDestinationMetadata(string, os.FileInfo) error {
	return ErrCloneUnsupported
}

// CheckCloneSourceMetadata reports that the platform cannot clone files.
func CheckCloneSourceMetadata(string) error {
	return ErrCloneUnsupported
}
