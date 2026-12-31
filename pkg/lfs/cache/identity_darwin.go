//go:build darwin

package cache

import (
	"encoding/binary"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// shareBlocks compares physical mappings instead of APFS clone ancestry,
// which survives rewrites that break block sharing.
func shareBlocks(pathA, pathB string, size int64) bool {
	a, err := os.Open(pathA)
	if err != nil {
		return false
	}
	defer a.Close()
	b, err := os.Open(pathB)
	if err != nil {
		return false
	}
	defer b.Close()

	for offset := int64(0); offset < size; {
		left := size - offset
		addrA, lengthA := physicalRange(a, offset, left)
		addrB, lengthB := physicalRange(b, offset, left)
		length := min(lengthA, lengthB, left)
		if length <= 0 || addrA < 0 || addrA != addrB {
			return false
		}
		offset += length
	}
	return true
}

func physicalRange(file *os.File, offset, length int64) (address, contiguous int64) {
	// struct log2phys is packed to four-byte alignment in sys/fcntl.h.
	var query [20]byte
	binary.NativeEndian.PutUint64(query[4:12], uint64(length))
	binary.NativeEndian.PutUint64(query[12:20], uint64(offset))
	_, _, errno := unix.Syscall(unix.SYS_FCNTL, file.Fd(), unix.F_LOG2PHYS_EXT, uintptr(unsafe.Pointer(&query[0])))
	if errno != 0 {
		return -1, 0
	}
	return int64(binary.NativeEndian.Uint64(query[12:20])), int64(binary.NativeEndian.Uint64(query[4:12]))
}

func cacheChangeTime(stat *syscall.Stat_t) int64 {
	return int64(stat.Ctimespec.Sec)*1e9 + int64(stat.Ctimespec.Nsec)
}
