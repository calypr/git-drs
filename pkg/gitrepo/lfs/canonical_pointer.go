package lfs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

const standardLFSPointerVersion = "version https://git-lfs.github.com/spec/v1"

// ParseCanonicalPointer accepts canonical three-line Git-LFS SHA-256 pointers.
// It returns false without an error for content that has no pointer header.
func ParseCanonicalPointer(content []byte) (oid string, size int64, ok bool, err error) {
	if !bytes.HasPrefix(content, []byte("version ")) {
		return "", 0, false, nil
	}
	text := string(content)
	if strings.ContainsRune(text, '\r') {
		return "", 0, false, errors.New("Git-LFS pointer must use canonical LF line endings")
	}
	if !strings.HasPrefix(text, standardLFSPointerVersion+"\n") {
		return "", 0, false, errors.New("unsupported or malformed Git-LFS pointer version")
	}
	text = strings.TrimSuffix(text, "\n")
	lines := strings.Split(text, "\n")
	if len(lines) != 3 || lines[0] != standardLFSPointerVersion || !strings.HasPrefix(lines[1], "oid sha256:") || !strings.HasPrefix(lines[2], "size ") {
		return "", 0, false, errors.New("only three-line Git-LFS SHA-256 pointers are supported; extensions, placeholders, and DRS-URI pointers are unsupported")
	}
	oidHex := strings.TrimPrefix(lines[1], "oid sha256:")
	if len(oidHex) != sha256.Size*2 {
		return "", 0, false, errors.New("Git-LFS pointer OID must be a full SHA-256 hash")
	}
	if _, err := hex.DecodeString(oidHex); err != nil {
		return "", 0, false, errors.New("Git-LFS pointer OID must be hexadecimal")
	}
	sizeText := strings.TrimPrefix(lines[2], "size ")
	if sizeText == "" || strings.HasPrefix(sizeText, "+") || strings.HasPrefix(sizeText, "-") {
		return "", 0, false, errors.New("Git-LFS pointer size must be a nonnegative decimal integer")
	}
	size, err = strconv.ParseInt(sizeText, 10, 64)
	if err != nil || size < 0 || strconv.FormatInt(size, 10) != sizeText {
		return "", 0, false, errors.New("Git-LFS pointer size must be a nonnegative decimal integer")
	}
	return strings.ToLower(oidHex), size, true, nil
}
