package cache

import (
	"encoding/binary"
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// attrList mirrors struct attrlist from <sys/attr.h>. BitmapCount is the
// number of attribute bit sets that follow; the group fields are bit masks
// selecting which attributes to return.
type attrList struct {
	BitmapCount uint16
	Reserved    uint16
	Common      uint32
	Vol         uint32
	Dir         uint32
	File        uint32
	Fork        uint32
}

const provenance = "com.apple.provenance\x00"

func cloneRegularFile(src *os.File, path string, info os.FileInfo) (*os.File, error) {
	// Keep the byte-copy behavior for source flags and user attributes.
	// macOS can attach its own provenance attribute even to new files.
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Flags != 0 {
		return nil, unix.ENOTSUP
	}
	fd := int(src.Fd())
	var attributes [len(provenance)]byte
	n, err := unix.Flistxattr(fd, attributes[:])
	if err != nil || (n != 0 && (n != len(attributes) || string(attributes[:]) != provenance)) {
		return nil, unix.ENOTSUP
	}

	if err := unix.Fclonefileat(fd, unix.AT_FDCWD, path, unix.CLONE_NOFOLLOW); err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR, 0)
}

func checkCloneMetadata(path string) error {
	var info unix.Stat_t
	if err := unix.Lstat(path, &info); err != nil {
		return err
	}
	if info.Flags != 0 {
		return ErrCloneMetadata
	}
	var attributes [len(provenance)]byte
	n, err := unix.Llistxattr(path, attributes[:])
	if err != nil || (n != 0 && (n != len(attributes) || string(attributes[:]) != provenance)) {
		return ErrCloneMetadata
	}

	// ATTR_CMN_EXTENDED_SECURITY returns an attrreference with a nonzero
	// length when the file has extended security data such as an ACL.
	const extendedSecurity, reportFullSize, noFollow = 0x00400000, 0x4, 0x1
	pathBytes, err := unix.ByteSliceFromString(path)
	if err != nil {
		return err
	}
	list := attrList{BitmapCount: 5, Common: extendedSecurity}
	var header [12]byte
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(&pathBytes[0])),
		uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&header[0])), uintptr(len(header)), reportFullSize|noFollow, 0)
	if errno != 0 {
		return fmt.Errorf("%w: %w", ErrCloneMetadata, errno)
	}
	if binary.NativeEndian.Uint32(header[8:]) != 0 {
		return ErrCloneMetadata
	}
	return nil
}

func cloneAccessTime(info *syscall.Stat_t) time.Time {
	return time.Unix(info.Atimespec.Unix())
}
