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
	return SameCloneDevice(workingInfo, objectInfo) && shareBlocks(path, objectPath, workingInfo.Size())
}

// SameCloneDevice reports whether the files are on the same filesystem.
func SameCloneDevice(a, b os.FileInfo) bool {
	aStat, aOK := a.Sys().(*syscall.Stat_t)
	bStat, bOK := b.Sys().(*syscall.Stat_t)
	return aOK && bOK && aStat.Dev == bStat.Dev
}
