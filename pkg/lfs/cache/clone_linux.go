package cache

import (
	"os"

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
