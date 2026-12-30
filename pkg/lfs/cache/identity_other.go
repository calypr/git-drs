//go:build !darwin && !linux

package cache

import "os"

// ClonedFrom always reports distinct files on platforms without a way to
// inspect physical block mappings.
func ClonedFrom(_, _ string, _, _ os.FileInfo) bool {
	return false
}

// SameCloneDevice cannot confirm clone compatibility on other platforms.
func SameCloneDevice(_, _ os.FileInfo) bool {
	return false
}
