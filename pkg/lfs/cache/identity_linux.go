//go:build linux

package cache

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// fiemapExtent mirrors struct fiemap_extent from <linux/fiemap.h>.
type fiemapExtent struct {
	Physical                                   uint64
	Length                                     uint64
	Logical                                    uint64
	Flags                                      uint32
	Reserved                                   uint32
	Reserved5, Reserved6, Reserved7, Reserved8 uint64
}

// fiemapExtentSize is the size of struct fiemap_extent in bytes.
const fiemapExtentSize = unsafe.Sizeof(fiemapExtent{})

// fiemapExtentLast is the FIEMAP_EXTENT_LAST terminator bit.
const fiemapExtentLast = 0x2000

// fs_IOC_fiemap is the FS_IOC_FIEMAP ioctl request number, which equals
// _IOWR('f', 11, struct fiemap) with a 48-byte fiemap header on every Linux
// architecture.
const fs_IOC_fiemap = 0xC030660B

// fiemapQuery is the buffer layout for the FS_IOC_FIEMAP ioctl: a 48-byte
// struct fiemap header followed by fiemap_extent entries. The ioctl writes
// the extent count and entry offsets into the header.
type fiemapQuery struct {
	LogicalStart  uint64
	LogicalLength uint64
	Flags         uint32
	Reserved      uint32
	ExtentCount   uint64
	Reserved2     uint64
	ExtentOffset  uint64
}

// shareBlocks reports whether two files map their whole contents onto the
// same physical disk blocks, extent by extent. Btrfs and XFS copy-on-write
// reflinks of the same data report identical physical offsets; an ordinary
// byte copy reports different ones. File systems or volumes that cannot
// answer the query yield false.
func shareBlocks(pathA, pathB string) (bool, error) {
	extentsA, err := fiemapExtents(pathA)
	if err != nil {
		return false, nil
	}
	extentsB, err := fiemapExtents(pathB)
	if err != nil {
		return false, nil
	}
	if len(extentsA) == 0 || len(extentsA) != len(extentsB) {
		return false, nil
	}
	for i := range extentsA {
		if extentsA[i] != extentsB[i] {
			return false, nil
		}
	}
	return true, nil
}

// fiemapExtents walks a file and returns the physical offset of every extent
// covering the file.
func fiemapExtents(path string) ([]uint64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if size <= 0 {
		return nil, nil
	}

	// Start with room for a reasonable number of extents and grow while the
	// file system reports more extents than fit.
	capacity := 64
	for {
		buffer := make([]byte, int(unsafe.Sizeof(fiemapQuery{}))+capacity*int(fiemapExtentSize))
		header := (*fiemapQuery)(unsafe.Pointer(&buffer[0]))
		header.LogicalStart = 0
		header.LogicalLength = uint64(size)
		header.ExtentOffset = uint64(unsafe.Sizeof(fiemapQuery{}))
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, file.Fd(), fs_IOC_fiemap, uintptr(unsafe.Pointer(&buffer[0])))
		if errno != 0 {
			return nil, errno
		}
		if header.ExtentCount == 0 || header.ExtentOffset < uint64(unsafe.Sizeof(fiemapQuery{})) {
			return nil, os.ErrInvalid
		}

		var offsets []uint64
		for i := uint64(0); i < header.ExtentCount; i++ {
			start := header.ExtentOffset + i*uint64(fiemapExtentSize)
			if start+uint64(fiemapExtentSize) > uint64(len(buffer)) {
				break
			}
			extent := (*fiemapExtent)(unsafe.Pointer(&buffer[start]))
			if extent.Length == 0 {
				return nil, os.ErrInvalid
			}
			offsets = append(offsets, extent.Physical)
			if extent.Flags&fiemapExtentLast != 0 {
				return offsets, nil
			}
		}

		// Without FIEMAP_EXTENT_LAST the file system reported more extents
		// than fit, so retry with a larger buffer.
		if capacity >= 1<<20 {
			return nil, os.ErrInvalid
		}
		capacity *= 2
	}
}
