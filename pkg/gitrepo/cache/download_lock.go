package cache

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

// LockDownload coordinates writers of an object in the shared LFS cache.
func LockDownload(ctx context.Context, cachePath string) (*flock.Flock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return nil, fmt.Errorf("create download cache directory: %w", err)
	}
	lock := flock.New(cachePath + ".git-drs-smudge.lock")
	if _, err := lock.TryLockContext(ctx, 100*time.Millisecond); err != nil {
		_ = lock.Close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}
