//go:build !darwin && !linux

package dedup

import "os"

// sameFile always reports distinct files on platforms without a stat identity.
func sameFile(_, _ os.FileInfo) bool {
	return false
}
