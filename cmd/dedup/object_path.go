package dedup

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

// cachedObjectPath returns the fanout path of a cached LFS object for a
// pointer OID. The working tree is inspected directly rather than through
// cache.ObjectPath: plain sha256 pointers map one-to-one onto the standard
// Git LFS layout <objectsRoot>/<oid[:2]>/<oid[2:4]>/<oid>, while DRS URI
// pointers are verified by content hash without consulting the object store.
func cachedObjectPath(objectsRoot, oid string) (string, error) {
	oid = strings.TrimSpace(oid)
	if pointer.IsSHA256(oid) {
		return filepath.Join(objectsRoot, oid[:2], oid[2:4], oid), nil
	}
	return "", fmt.Errorf("error: %s is not a valid sha256 hash", oid)
}
