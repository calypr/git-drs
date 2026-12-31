package pull

import (
	"fmt"
	"os"

	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

func (file pointerFile) pointer() pointer.Pointer {
	return pointer.Pointer{Oid: file.Oid, Size: file.Size, SHA256: file.SHA256, Placeholder: file.Placeholder}
}

func (file pointerFile) cacheObject() (cache.Object, error) {
	object, err := cache.ObjectFromPointer(file.pointer())
	if err != nil {
		return cache.Object{}, fmt.Errorf("invalid pointer for %s: %w", file.Name, err)
	}
	return object, nil
}

func expectedPointerSHA256(file pointerFile) string {
	checksum, _ := file.pointer().ExpectedSHA256()
	return checksum
}

func rememberVerifiedPath(path string, file pointerFile) {
	object, err := file.cacheObject()
	if err != nil {
		return
	}
	if info, err := os.Stat(path); err == nil {
		object.RememberVerified(path, info)
	}
}
