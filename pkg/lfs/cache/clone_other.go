//go:build !darwin && !linux

package cache

import "os"

// TryCloneTemp requests the platform copy-on-write optimization when available.
func TryCloneTemp(_ *os.File, _ string) (*os.File, func()) {
	return nil, nil
}

// TryCloneTempFromPath requests a clone of a worktree file when available.
func TryCloneTempFromPath(_, _ string) (*os.File, func()) {
	return nil, nil
}
