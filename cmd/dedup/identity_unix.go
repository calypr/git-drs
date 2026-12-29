//go:build darwin || linux

package dedup

import (
	"os"
	"syscall"
)

// sameFile reports whether two stat results describe the same on-disk file.
// Copy-on-write clones share their data but not their inode, so this identity
// check is only a cheap way to recognise a working file that already is the
// cached object rather than a copy of it.
func sameFile(a, b os.FileInfo) bool {
	aStat, aOK := a.Sys().(*syscall.Stat_t)
	bStat, bOK := b.Sys().(*syscall.Stat_t)
	if !aOK || !bOK {
		return false
	}
	return aStat.Dev == bStat.Dev && aStat.Ino == bStat.Ino
}
