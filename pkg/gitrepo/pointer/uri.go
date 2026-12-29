package pointer

import "strings"

// IsDRSURI reports whether uri is a canonical DRS URI or the //authority/path
// form stored internally after parsing a git-drs pointer's "oid drs:" line.
func IsDRSURI(uri string) bool {
	uri = strings.TrimSpace(uri)
	return strings.HasPrefix(strings.ToLower(uri), "drs://") || strings.HasPrefix(uri, "//")
}

// NormalizeDRSURI expands the URI form stored in Git pointers.
func NormalizeDRSURI(uri string) string {
	uri = strings.TrimSpace(uri)
	if strings.HasPrefix(uri, "//") {
		return "drs:" + uri
	}
	if len(uri) >= len("drs://") && strings.EqualFold(uri[:len("drs://")], "drs://") {
		return "drs://" + uri[len("drs://"):]
	}
	return uri
}
