package filter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

type SmudgeDownloadFunc func(ctx context.Context, oid, cachePath string) error

// SmudgeDownloadLoader returns nil when there is no download source. It runs
// on a cache miss before the filter takes a download lock.
type SmudgeDownloadLoader func(context.Context) (SmudgeDownloadFunc, error)

// ErrSmudgeDownloadUnavailable leaves the pointer in the checkout when no
// downloader can be initialized for a cache miss.
var ErrSmudgeDownloadUnavailable = errors.New("smudge downloader unavailable")

// SmudgeCheckout passes skipped input through unchanged, even on a cache hit.
func SmudgeCheckout(ctx context.Context, objectsRoot, pathname string, ptr io.Reader, dst io.Writer, logger *slog.Logger, load SmudgeDownloadLoader) error {
	if ShouldSkipSmudge() {
		return writeSmudgePassthrough(nil, ptr, dst)
	}
	return smudgeContentWithObjectsRoot(ctx, objectsRoot, pathname, ptr, dst, logger, load)
}

func SmudgeContent(ctx context.Context, pathname string, ptr io.Reader, dst io.Writer, logger *slog.Logger, download SmudgeDownloadFunc) error {
	ptrBytes, tooLarge, err := readSmudgePointer(ptr)
	if err != nil {
		return fmt.Errorf("smudge: read pointer: %w", err)
	}
	if tooLarge {
		return writeSmudgePassthrough(ptrBytes, ptr, dst)
	}
	if _, _, ok := pointer.Identity(ptrBytes); !ok {
		return smudgeContentBytes(ctx, "", pathname, ptrBytes, dst, logger, nil)
	}
	objectsRoot, err := cache.ResolveObjectsRoot(ctx)
	if err != nil {
		return fmt.Errorf("smudge: resolve LFS objects root: %w", err)
	}
	return smudgeContentBytes(ctx, objectsRoot, pathname, ptrBytes, dst, logger, func(context.Context) (SmudgeDownloadFunc, error) {
		return download, nil
	})
}

func SmudgeContentWithObjectsRoot(ctx context.Context, objectsRoot, pathname string, ptr io.Reader, dst io.Writer, logger *slog.Logger, download SmudgeDownloadFunc) error {
	return smudgeContentWithObjectsRoot(ctx, objectsRoot, pathname, ptr, dst, logger, func(context.Context) (SmudgeDownloadFunc, error) {
		return download, nil
	})
}

func smudgeContentWithObjectsRoot(ctx context.Context, objectsRoot, pathname string, ptr io.Reader, dst io.Writer, logger *slog.Logger, load SmudgeDownloadLoader) error {
	ptrBytes, tooLarge, err := readSmudgePointer(ptr)
	if err != nil {
		return fmt.Errorf("smudge: read pointer: %w", err)
	}
	if tooLarge {
		return writeSmudgePassthrough(ptrBytes, ptr, dst)
	}
	return smudgeContentBytes(ctx, objectsRoot, pathname, ptrBytes, dst, logger, load)
}

func readSmudgePointer(ptr io.Reader) ([]byte, bool, error) {
	limited := &io.LimitedReader{R: ptr, N: pointer.MaxFileBytes + 1}
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, false, err
	}
	return data, int64(len(data)) > pointer.MaxFileBytes, nil
}

func writeSmudgePassthrough(prefix []byte, remainder io.Reader, dst io.Writer) error {
	if _, err := io.Copy(dst, bytes.NewReader(prefix)); err != nil {
		return fmt.Errorf("smudge: passthrough write: %w", err)
	}
	if _, err := io.Copy(dst, remainder); err != nil {
		return fmt.Errorf("smudge: passthrough write: %w", err)
	}
	return nil
}

func smudgeContentBytes(ctx context.Context, objectsRoot, pathname string, ptrBytes []byte, dst io.Writer, logger *slog.Logger, load SmudgeDownloadLoader) error {
	parsed, ok := pointer.Parse(string(ptrBytes))
	if !ok {
		_, err := dst.Write(ptrBytes)
		if err != nil {
			return fmt.Errorf("smudge: passthrough write: %w", err)
		}
		return nil
	}

	oid, size := parsed.Oid, parsed.Size
	object, err := cache.ObjectFromPointer(parsed)
	if err != nil {
		return fmt.Errorf("smudge: validate pointer: %w", err)
	}

	if logger != nil {
		logger.Debug("smudge", "pathname", pathname, "oid", oid, "size", size)
	}

	cachePath, err := cache.ObjectPath(objectsRoot, oid)
	if err != nil {
		return fmt.Errorf("smudge: resolve cache path: %w", err)
	}

	state, validateErr := object.InspectAndRecover(ctx, cachePath)
	if validateErr == nil && state.Complete {
		return copyObjectToWriter(cachePath, dst)
	}
	if validateErr != nil {
		return fmt.Errorf("smudge: validate cache: %w", validateErr)
	}

	writePointer := func() error {
		if logger != nil {
			logger.Debug("smudge: no downloader configured, writing pointer", "oid", oid)
		}
		_, err := dst.Write(ptrBytes)
		return err
	}
	if load == nil {
		return writePointer()
	}
	download, err := load(ctx)
	if errors.Is(err, ErrSmudgeDownloadUnavailable) {
		return writePointer()
	}
	if err != nil {
		return fmt.Errorf("smudge: prepare downloader for oid %s: %w", oid, err)
	}
	if download == nil {
		return writePointer()
	}

	lock, err := cache.LockDownload(ctx, cachePath)
	if err != nil {
		return fmt.Errorf("smudge: acquire cache lock: %w", err)
	}
	defer lock.Close()
	if state, err := object.InspectAndRecoverLocked(ctx, cachePath, state); err == nil && state.Complete {
		return copyObjectToWriter(cachePath, dst)
	} else if err != nil {
		return fmt.Errorf("smudge: validate cache: %w", err)
	}

	if err := object.PrepareDownload(cachePath); err != nil {
		return fmt.Errorf("smudge: prepare download: %w", err)
	}

	if err := download(ctx, oid, cache.StagePath(cachePath)); err != nil {
		if errors.Is(err, ErrSmudgeDownloadUnavailable) {
			return writePointer()
		}
		return fmt.Errorf("smudge: download oid %s: %w", oid, err)
	}
	if err := object.Publish(ctx, cachePath, nil); err != nil {
		return fmt.Errorf("smudge: publish downloaded cache: %w", err)
	}

	if err := copyObjectToWriter(cachePath, dst); err != nil {
		return fmt.Errorf("smudge: open downloaded file: %w", err)
	}

	return nil
}

func copyObjectToWriter(path string, dst io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = io.Copy(dst, f)
	return err
}
