//go:build darwin || linux

package cache

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// TryCloneTemp stages a private copy-on-write clone on dir's volume. A nil
// result means the caller should use its ordinary byte-copy path. On success
// the caller owns the file descriptor and must call cleanup after closing it.
func TryCloneTemp(src *os.File, dir string) (*os.File, func()) {
	info, err := src.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	stagingDir, err := os.MkdirTemp(dir, ".git-drs-clone-*")
	if err != nil {
		return nil, nil
	}
	cleanup := func() { _ = os.RemoveAll(stagingDir) }
	clone, err := cloneRegularFile(src, filepath.Join(stagingDir, "payload"), info)
	if err != nil {
		cleanup()
		return nil, nil
	}
	return clone, cleanup
}

// TryCloneTempFromPath opens a worktree file without following a final symlink.
func TryCloneTempFromPath(path, dir string) (*os.File, func()) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil
	}
	src := os.NewFile(uintptr(fd), path)
	defer src.Close()
	return TryCloneTemp(src, dir)
}
