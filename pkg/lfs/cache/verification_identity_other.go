//go:build !darwin && !linux

package cache

import "os"

func cacheFileIdentity(os.FileInfo) (uint64, uint64, int64) { return 0, 0, 0 }
