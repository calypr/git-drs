//go:build darwin || linux

package cache

import (
	"os"
	"syscall"
)

// sameFile reports whether two stat results describe the same on-disk file.
// Copy-on-write clones share their data but not their inode, so this identity
// check is only the cheap fast path; shareBlocks recognizes clones that this
// check misses.
func sameFile(a, b os.FileInfo) bool {
	aStat, aOK := a.Sys().(*syscall.Stat_t)
	bStat, bOK := b.Sys().(*syscall.Stat_t)
	if !aOK || !bOK {
		return false
	}
	return aStat.Dev == bStat.Dev && aStat.Ino == bStat.Ino
}

// ClonedFrom reports whether the working file already holds the same physical
// disk blocks as the cached object, which is what a copy-on-write clone is.
// Copy-on-write clones have distinct inodes, so the stat identity check is
// only a fast path; the physical block mapping comparison recognizes APFS
// clones and Btrfs/XFS reflinks. Detection is best-effort: when the file
// system or platform cannot expose block mappings the answer is false, which
// makes the caller re-clone the file, which is always safe.
func ClonedFrom(path, objectPath string, workingInfo, objectInfo os.FileInfo) (bool, error) {
	if sameFile(workingInfo, objectInfo) {
		return true, nil
	}
	if !workingInfo.Mode().IsRegular() || !objectInfo.Mode().IsRegular() {
		return false, nil
	}
	if workingInfo.Size() <= 0 || workingInfo.Size() != objectInfo.Size() {
		return false, nil
	}
	return shareBlocks(path, objectPath)
}
