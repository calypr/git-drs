package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

const downloadLockSuffix = ".git-drs-smudge.lock"

// LockDownload coordinates writers of an object in the shared LFS cache.
func LockDownload(ctx context.Context, cachePath string) (*flock.Flock, error) {
	return lockDownload(ctx, cachePath, true)
}

// TryLockDownload returns a nil lock if another process owns the destination.
func TryLockDownload(ctx context.Context, cachePath string) (*flock.Flock, error) {
	return lockDownload(ctx, cachePath, false)
}

// WaitForRecovery waits for an existing cache writer when a remote is
// unavailable. A cache miss with no writer does not create a download lock.
func (o Object) WaitForRecovery(ctx context.Context, path string, previous ObjectState) (ObjectState, error) {
	if _, err := os.Lstat(path + downloadLockSuffix); errors.Is(err, os.ErrNotExist) {
		return o.InspectAndRecover(ctx, path)
	} else if err != nil {
		return ObjectState{}, err
	}
	lock, err := LockDownload(ctx, path)
	if err != nil {
		return ObjectState{}, err
	}
	defer lock.Close()
	return o.InspectAndRecoverLocked(ctx, path, previous)
}

func lockDownload(ctx context.Context, cachePath string, wait bool) (*flock.Flock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return nil, fmt.Errorf("create download cache directory: %w", err)
	}
	lock := flock.New(cachePath + downloadLockSuffix)
	var acquired bool
	var err error
	if wait {
		acquired, err = lock.TryLockContext(ctx, 100*time.Millisecond)
	} else {
		acquired, err = lock.TryLock()
	}
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = lock.Close()
		return nil, err
	}
	if !acquired {
		_ = lock.Close()
		return nil, nil
	}
	return lock, nil
}
