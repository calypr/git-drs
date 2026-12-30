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

// CloneFile replaces path with a copy-on-write clone of src, preserving the
// permission bits of the file already at path. The clone is staged next to the
// destination and renamed into place, so a failed clone leaves the original
// file untouched.
func CloneFile(path, src string, mode os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer source.Close()
	sourceInfo, err := source.Stat()
	if err != nil {
		return err
	}
	if !sourceInfo.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}

	staged, err := stageClone(source, sourceInfo, path)
	if err != nil {
		return err
	}
	if err := os.Chmod(staged, mode); err != nil {
		_ = os.Remove(staged)
		return fmt.Errorf("set clone mode: %w", err)
	}
	if err := os.Rename(staged, path); err != nil {
		_ = os.Remove(staged)
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

// CloneFileOverwrite replaces path with a copy-on-write clone of src,
// preserving the permission bits of the file already at path. The clone is
// staged next to the destination and renamed into place, so a failed clone
// leaves the original file untouched. Cloning is cheap, so callers that only
// need the file deduplicated can use this without first checking whether it
// already is a clone.
func CloneFileOverwrite(path, src string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer source.Close()
	sourceInfo, err := source.Stat()
	if err != nil {
		return err
	}
	if !sourceInfo.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}

	staged, err := stageClone(source, sourceInfo, path)
	if err != nil {
		return err
	}
	if err := os.Chmod(staged, info.Mode().Perm()); err != nil {
		_ = os.Remove(staged)
		return fmt.Errorf("set clone mode: %w", err)
	}
	if err := os.Rename(staged, path); err != nil {
		_ = os.Remove(staged)
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

// stageClone creates a copy-on-write clone of source at a temporary path in the
// directory holding path. The macOS clone syscall refuses an existing target,
// so the staging name is retried until a free one is found.
func stageClone(source *os.File, sourceInfo os.FileInfo, path string) (string, error) {
	dir := filepath.Dir(path)
	prefix := filepath.Base(path) + ".git-drs-dedup-"
	var lastErr error
	for range 8 {
		staged, err := os.CreateTemp(dir, prefix+"*")
		if err != nil {
			return "", err
		}
		name := staged.Name()
		if err := staged.Close(); err != nil {
			_ = os.Remove(name)
			return "", err
		}
		if err := os.Remove(name); err != nil {
			return "", err
		}
		clone, err := cloneRegularFile(source, name, sourceInfo)
		if err == nil {
			if err := clone.Close(); err != nil {
				_ = os.Remove(name)
				return "", err
			}
			return name, nil
		}
		_ = os.Remove(name)
		if errors.Is(err, unix.EEXIST) {
			lastErr = err
			continue
		}
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTTY) {
			return "", fmt.Errorf("%w: %w", ErrCloneUnsupported, err)
		}
		return "", err
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("stage clone of %s: no free staging name", path)
}
