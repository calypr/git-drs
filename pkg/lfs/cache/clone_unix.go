//go:build darwin || linux

package cache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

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
	src, err := openCloneSource(path)
	if err != nil {
		return nil, nil
	}
	defer src.Close()
	return TryCloneTemp(src, dir)
}

func openCloneSource(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func cloneFile(path, src string, mode os.FileMode, check func(string) error) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}

	source, err := openCloneSource(src)
	if err != nil {
		return err
	}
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
		if err := preserveCloneMetadata(path, staged, info); err != nil {
			return err
		}
	}
	if check != nil {
		mode |= info.Mode() & (os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	}
	if err := os.Chmod(staged, mode); err != nil {
		return fmt.Errorf("set clone mode: %w", err)
	}
	return os.Rename(staged, path)
}

// CheckCloneDestinationMetadata rejects files whose metadata dedup cannot preserve.
func CheckCloneDestinationMetadata(path string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return ErrCloneMetadata
	}
	return checkCloneMetadata(path)
}

func preserveCloneMetadata(path, staged string, info os.FileInfo) error {
	if err := CheckCloneDestinationMetadata(path, info); err != nil {
		return err
	}
	if err := checkCloneMetadata(staged); err != nil {
		return err
	}
	original := info.Sys().(*syscall.Stat_t)
	var clone unix.Stat_t
	if err := unix.Lstat(staged, &clone); err != nil {
		return err
	}
	if clone.Uid != original.Uid || clone.Gid != original.Gid {
		if err := os.Chown(staged, int(original.Uid), int(original.Gid)); err != nil {
			return fmt.Errorf("%w: %w", ErrCloneMetadata, err)
		}
	}
	if err := os.Chtimes(staged, cloneAccessTime(original), info.ModTime()); err != nil {
		return fmt.Errorf("%w: %w", ErrCloneMetadata, err)
	}
	return nil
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
