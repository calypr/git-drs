//go:build darwin || linux

package cache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// TryCloneTemp stages a private copy-on-write clone on dir's volume. A nil
// result means the caller should use its ordinary byte-copy path. On success
// the caller owns the file descriptor and must call cleanup after closing it.
func TryCloneTemp(src *os.File, dir string) (*os.File, func()) {
	clone, cleanup, err := stageClone(src, dir)
	if err != nil {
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

func cloneFile(path, src string, mode os.FileMode, check func(string) error) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}

	fd, err := unix.Open(src, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	source := os.NewFile(uintptr(fd), src)
	defer source.Close()

	clone, cleanup, err := stageClone(source, filepath.Dir(path))
	if err != nil {
		return err
	}
	defer cleanup()
	staged := clone.Name()
	if err := clone.Close(); err != nil {
		return err
	}
	if check != nil {
		if err := check(staged); err != nil {
			return err
		}
	}
	if err := os.Chmod(staged, mode); err != nil {
		return fmt.Errorf("set clone mode: %w", err)
	}
	return os.Rename(staged, path)
}

func stageClone(source *os.File, dir string) (*os.File, func(), error) {
	info, err := source.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", source.Name())
	}
	stagingDir, err := os.MkdirTemp(dir, ".git-drs-clone-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(stagingDir) }
	clone, err := cloneRegularFile(source, filepath.Join(stagingDir, "payload"), info)
	if err != nil {
		cleanup()
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTTY) {
			err = fmt.Errorf("%w: %w", ErrCloneUnsupported, err)
		}
		return nil, nil, err
	}
	return clone, cleanup, nil
}
