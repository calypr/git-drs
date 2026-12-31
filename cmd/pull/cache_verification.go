package pull

import (
	"os"

	"github.com/calypr/git-drs/pkg/lfs/cache"
)

func (file pointerFile) cacheObject() cache.Object {
	return cache.Object{OID: file.Oid, Size: file.Size, SHA256: file.SHA256, Placeholder: file.Placeholder}
}

func expectedPointerSHA256(file pointerFile) string {
	return file.cacheObject().ExpectedSHA256()
}

func rememberVerifiedPath(path string, file pointerFile) {
	if info, err := os.Stat(path); err == nil {
		file.cacheObject().RememberVerified(path, info)
	}
}
