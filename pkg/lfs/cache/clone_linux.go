package cache

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func cloneRegularFile(src *os.File, path string, _ os.FileInfo) (*os.File, error) {
	dst, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())); err != nil {
		_ = dst.Close()
		return nil, err
	}
	return dst, nil
}

// CheckCloneSourceMetadata allows Linux reflinks to use sources with metadata.
func CheckCloneSourceMetadata(string) error {
	return nil
}

func checkCloneMetadata(path string) error {
	size, err := unix.Llistxattr(path, nil)
	if err != nil && !errors.Is(err, unix.ENOTSUP) {
		return fmt.Errorf("%w: %w", ErrCloneMetadata, err)
	}
	if size > 0 {
		return ErrCloneMetadata
	}
	return nil
}

func cloneAccessTime(info *syscall.Stat_t) time.Time {
	return time.Unix(info.Atim.Unix())
}
