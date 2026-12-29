package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/calypr/git-drs/pkg/gitrepo/pointer"
)

// ObjectPath returns the Git LFS fanout path for an object ID.
//
// The cache layout remains SHA256-shaped for compatibility with existing LFS
// object storage. Git LFS pointers pass their sha256 object IDs through
// unchanged, while git-drs DRS URI pointers are assigned a deterministic local
// cache key derived from the normalized DRS URI.
func ObjectPath(basePath string, oid string) (string, error) {
	cacheKey, err := cacheKeyForOID(oid)
	if err != nil {
		return "", err
	}

	return filepath.Join(basePath, cacheKey[:2], cacheKey[2:4], cacheKey), nil
}

func cacheKeyForOID(oid string) (string, error) {
	oid = strings.TrimSpace(oid)
	oid = strings.TrimPrefix(oid, "sha256:")
	if pointer.IsSHA256(oid) {
		return strings.ToLower(oid), nil
	}

	if pointer.IsDRSURI(oid) {
		sum := sha256.Sum256([]byte("git-drs-anvil-ref:v1\n" + pointer.NormalizeDRSURI(oid)))
		return hex.EncodeToString(sum[:]), nil
	}

	return "", fmt.Errorf("error: %s is not a valid sha256 hash or DRS URI", oid)
}
