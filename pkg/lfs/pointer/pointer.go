// Package pointer handles Git LFS and Git-DRS pointer formats.
package pointer

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	MaxFileBytes      int64 = 64 << 10
	PlaceholderMarker       = "ext-0-gitdrsplaceholder sha256:"
)

var sha256OID = regexp.MustCompile(`(?i)^[a-f0-9]{64}$`)

func IsSHA256(oid string) bool { return sha256OID.MatchString(oid) }

func FormatLFS(oid string, size int64) string {
	return fmt.Sprintf("%s\noid sha256:%s\nsize %d\n", standardLFSPointerVersion, oid, size)
}

func FormatDRS(uri, checksum string, size int64) (string, error) {
	uri = strings.TrimSpace(uri)
	if !strings.HasPrefix(strings.ToLower(uri), "drs://") {
		return "", fmt.Errorf("DRS URI %q must start with drs://", uri)
	}
	content := fmt.Sprintf("version https://calypr.github.io/spec/v1\noid drs:%s\nsize %d\n", uri[len("drs:"):], size)
	if checksum != "" {
		content += fmt.Sprintf("sha256 %s\n", strings.ToLower(checksum))
	}
	return content, nil
}

type Pointer struct {
	Version     string
	OidType     string
	Oid         string
	Size        int64
	SHA256      string
	Placeholder bool
}

// ExpectedSHA256 resolves the checksum represented by the pointer.
func (p Pointer) ExpectedSHA256() (string, error) {
	checksum := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(p.SHA256)), "sha256:")
	if p.Placeholder || IsDRSURI(p.Oid) {
		return checksum, nil
	}
	oid := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(p.Oid)), "sha256:")
	if oid != "" && checksum != "" && checksum != oid {
		return "", fmt.Errorf("pointer checksum %s conflicts with SHA-256 object ID %s", checksum, oid)
	}
	if oid != "" {
		return oid, nil
	}
	return checksum, nil
}

func Parse(content string) (Pointer, bool) {
	var p Pointer
	var placeholderOID string
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "version ") {
			p.Version = strings.TrimSpace(strings.TrimPrefix(line, "version "))
			continue
		}
		if strings.HasPrefix(line, "oid ") {
			oidSpec := strings.TrimSpace(strings.TrimPrefix(line, "oid "))
			parts := strings.SplitN(oidSpec, ":", 2)
			if len(parts) != 2 {
				return Pointer{}, false
			}
			p.OidType = strings.TrimSpace(parts[0])
			p.Oid = strings.TrimSpace(parts[1])
			continue
		}
		if strings.HasPrefix(line, "size ") {
			szStr := strings.TrimSpace(strings.TrimPrefix(line, "size "))
			sz, err := strconv.ParseInt(szStr, 10, 64)
			if err != nil || sz < 0 {
				return Pointer{}, false
			}
			p.Size = sz
			continue
		}
		if strings.HasPrefix(line, "sha256 ") {
			p.SHA256 = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "sha256 ")))
			if !IsSHA256(p.SHA256) {
				return Pointer{}, false
			}
		}
		if value, ok := strings.CutPrefix(line, PlaceholderMarker); ok {
			placeholderOID = value
		}
	}

	if p.Version == "" || p.OidType == "" || p.Oid == "" {
		return Pointer{}, false
	}
	switch strings.ToLower(p.OidType) {
	case "sha256":
		p.OidType = "sha256"
		if p.Version != "https://git-lfs.github.com/spec/v1" {
			return Pointer{}, false
		}
		if !IsSHA256(p.Oid) {
			return Pointer{}, false
		}
		p.Oid = strings.ToLower(p.Oid)
	case "drs":
		p.OidType = "drs"
		if p.Version != "https://calypr.github.io/spec/v1" || !strings.HasPrefix(p.Oid, "//") {
			return Pointer{}, false
		}
	default:
		return Pointer{}, false
	}
	p.Placeholder = placeholderOID != "" && placeholderOID == p.Oid

	return p, true
}

// Identity returns the object ID and size of a supported Git LFS or DRS pointer.
func Identity(data []byte) (oid string, size int64, ok bool) {
	pointer, ok := Parse(string(data))
	if !ok {
		return "", 0, false
	}
	return pointer.Oid, pointer.Size, true
}

func IsPlaceholder(data []byte) bool {
	pointer, ok := Parse(string(data))
	return ok && pointer.Placeholder
}
