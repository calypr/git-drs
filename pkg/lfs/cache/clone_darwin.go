package cache

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func cloneRegularFile(src *os.File, path string, info os.FileInfo) (*os.File, error) {
	// Keep the byte-copy behavior for source flags and user attributes.
	// macOS can attach its own provenance attribute even to new files.
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Flags != 0 {
		return nil, unix.ENOTSUP
	}
	fd := int(src.Fd())
	const provenance = "com.apple.provenance\x00"
	var attributes [len(provenance)]byte
	n, err := unix.Flistxattr(fd, attributes[:])
	if err != nil || (n != 0 && (n != len(attributes) || string(attributes[:]) != provenance)) {
		return nil, unix.ENOTSUP
	}

	if err := unix.Fclonefileat(fd, unix.AT_FDCWD, path, unix.CLONE_NOOWNERCOPY); err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR, 0)
}
