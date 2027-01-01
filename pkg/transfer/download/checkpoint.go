package download

import (
	"context"
	"os"

	"github.com/calypr/git-drs/pkg/lfs/cache"
)

type resumableDownloadKey struct{}

func WithResumableDownload(ctx context.Context) context.Context {
	return context.WithValue(ctx, resumableDownloadKey{}, true)
}

func isResumableDownload(ctx context.Context) bool {
	return ctx.Value(resumableDownloadKey{}) == true
}

func resumableOffset(path string, expectedSize int64) int64 {
	if !cache.IncompleteDownloadCheckpoint(path, expectedSize) {
		return 0
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 0 || info.Size() >= expectedSize {
		return 0
	}
	return info.Size()
}
