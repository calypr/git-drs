package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"strings"

	"github.com/calypr/git-drs/pkg/gitrepo/pointer"
)

// FileMatchesPointer reports whether path contains a complete payload for the
// supplied pointer. SHA-256 pointers are checked against their OID; DRS
// pointers and placeholder OIDs use their optional sha256 extension and
// otherwise fall back to the size recorded by the pointer.
func FileMatchesPointer(path string, pointerData []byte) (bool, error) {
	pointer, ok := pointer.Parse(string(pointerData))
	if !ok {
		return false, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if info.IsDir() || info.Size() != pointer.Size {
		return false, nil
	}
	want := pointer.SHA256
	if pointer.OidType == "sha256" && !pointer.Placeholder {
		want = pointer.Oid
	}
	if want == "" {
		return true, nil
	}
	return FileMatchesSHA256(path, want)
}

// FileMatchesSHA256 reports whether path contains the requested SHA-256 bytes.
func FileMatchesSHA256(path, oid string) (bool, error) {
	return FileMatchesSHA256Context(context.Background(), path, oid)
}

// FileMatchesSHA256Context stops hashing when ctx is canceled.
func FileMatchesSHA256Context(ctx context.Context, path, oid string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	want := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(oid), "sha256:"))
	if len(want) != sha256.Size*2 {
		return false, nil
	}
	if _, err := hex.DecodeString(want); err != nil {
		return false, nil
	}

	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()

	hasher := sha256.New()
	if _, err := io.Copy(hasher, cancellableHashReader{ctx: ctx, Reader: file}); err != nil {
		return false, err
	}
	return hex.EncodeToString(hasher.Sum(nil)) == want, nil
}

type cancellableHashReader struct {
	ctx context.Context
	io.Reader
}

func (r cancellableHashReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
