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

// CloneFile reports that this platform cannot create copy-on-write clones.
func CloneFile(string, string, os.FileMode) error {
	return fmt.Errorf("%w: unsupported platform", ErrCloneUnsupported)
}

// CloneFileOverwrite reports that this platform cannot create
// copy-on-write clones.
func CloneFileOverwrite(string, string) error {
	return fmt.Errorf("%w: unsupported platform", ErrCloneUnsupported)
}
