//go:build linux

package cache

import (
	"os"
	"slices"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The layout and flags come from linux/fiemap.h and linux/fs.h.
const (
	fiemapRequest = 0xc020660b
	fiemapLast    = 0x0001
	fiemapShared  = 0x2000
)

type fiemapExtent struct {
	logical, physical, length uint64
	reserved64                [2]uint64
	flags                     uint32
	reserved                  [3]uint32
}

type fiemap struct {
	start, length                  uint64
	flags, mapped, count, reserved uint32
	extents                        [64]fiemapExtent
}

type blockRange struct{ logical, physical, length uint64 }

func shareBlocks(pathA, pathB string, _ int64) bool {
	a := sharedBlocks(pathA)
	return len(a) > 0 && slices.Equal(a, sharedBlocks(pathB))
}

func sharedBlocks(path string) []blockRange {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()

	var blocks []blockRange
	var start uint64
	for {
		query := fiemap{start: start, length: ^uint64(0) - start}
		query.count = uint32(len(query.extents))
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, file.Fd(), fiemapRequest, uintptr(unsafe.Pointer(&query)))
		if errno != 0 || query.mapped == 0 || query.mapped > query.count {
			return nil
		}
		for _, extent := range query.extents[:query.mapped] {
			if extent.flags&fiemapShared == 0 || extent.physical == 0 || extent.length == 0 {
				return nil
			}
			blocks = append(blocks, blockRange{extent.logical, extent.physical, extent.length})
			if extent.flags&fiemapLast != 0 {
				return blocks
			}
		}
		last := blocks[len(blocks)-1]
		next := last.logical + last.length
		if next <= start {
			return nil
		}
		start = next
	}
}

func cacheChangeTime(stat *syscall.Stat_t) int64 {
	return int64(stat.Ctim.Sec)*1e9 + int64(stat.Ctim.Nsec)
}
