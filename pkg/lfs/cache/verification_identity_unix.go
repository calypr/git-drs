//go:build darwin || linux

package cache

import (
	"os"
	"syscall"
)

func cacheFileIdentity(info os.FileInfo) (device, inode uint64, changedNS int64) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0
	}
	return uint64(stat.Dev), uint64(stat.Ino), cacheChangeTime(stat)
}
