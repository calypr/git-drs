//go:build darwin || linux

package cache

import (
	"os"
	"syscall"
)

// ClonedFrom checks platform clone identity. The caller verifies that both
// files still contain the expected bytes before using this result.
func ClonedFrom(path, objectPath string, workingInfo, objectInfo os.FileInfo) bool {
	if os.SameFile(workingInfo, objectInfo) {
		return true
	}
	if !workingInfo.Mode().IsRegular() || !objectInfo.Mode().IsRegular() {
		return false
	}
	if workingInfo.Size() <= 0 || workingInfo.Size() != objectInfo.Size() {
		return false
	}
	a, aOK := workingInfo.Sys().(*syscall.Stat_t)
	b, bOK := objectInfo.Sys().(*syscall.Stat_t)
	if !aOK || !bOK || a.Dev != b.Dev {
		return false
	}
	return shareBlocks(path, objectPath)
}
