//go:build darwin

package cache

import (
	"os"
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

// attrBitmapCommon selects the common attribute group.
const attrBitmapCommon = 0x0001

// attrCMNextExtFlags is ATTR_CMNEXT_EXT_FLAGS from <sys/attr.h>. Requesting
// it also returns the APFS object identifier of the file in the attribute
// stream.
const attrCMNextExtFlags = 0x00000200

// objectIDWordOffset is the offset, within the getattrlist buffer, of the
// 64-bit APFS object identifier. The buffer starts with an attrreference
// record (an int32 data offset and a uint32 length) followed by the
// extended-flags word and then the object identifier.
const objectIDWordOffset = 16

// shareBlocks reports whether two files are the same APFS object, which is
// what a copy-on-write clone is. APFS clones share one object identifier even
// though they have distinct inodes; an ordinary byte copy gets a fresh
// identifier. The identifier is sticky: it keeps matching after the clone's
// blocks diverge, so a clone that has been rewritten is still recognised as
// having come from the same object. File systems or volumes that cannot
// answer the query yield false.
func shareBlocks(pathA, pathB string) (bool, error) {
	idA, err := apfsObjectID(pathA)
	if err != nil {
		return false, nil
	}
	idB, err := apfsObjectID(pathB)
	if err != nil {
		return false, nil
	}
	return idA != 0 && idA == idB, nil
}

// apfsObjectID returns the APFS object identifier of path by requesting the
// extended-flags common attribute through getattrlist and reading the object
// identifier that follows it in the attribute stream.
func apfsObjectID(path string) (uint64, error) {
	pathBytes, err := unix.ByteSliceFromString(path)
	if err != nil {
		return 0, err
	}
	list := attrList{BitmapCount: 5, Common: attrBitmapCommon | attrCMNextExtFlags}
	buffer := make([]byte, 64)
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLIST,
		uintptr(unsafe.Pointer(&pathBytes[0])),
		uintptr(unsafe.Pointer(&list)),
		uintptr(unsafe.Pointer(&buffer[0])),
		uintptr(len(buffer)),
		0, 0)
	if errno != 0 {
		return 0, errno
	}
	if len(buffer) < objectIDWordOffset+8 {
		return 0, os.ErrInvalid
	}
	var id uint64
	for i := objectIDWordOffset; i < objectIDWordOffset+8; i++ {
		id = id<<8 | uint64(buffer[i])
	}
	return id, nil
}
