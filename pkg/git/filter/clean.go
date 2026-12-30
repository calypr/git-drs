package filter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/calypr/git-drs/pkg/git"
	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	gitpointer "github.com/calypr/git-drs/pkg/lfs/pointer"

	"github.com/calypr/git-drs/pkg/drs/record"

	drsapi "github.com/calypr/syfon/apigen/drs"
)

const IndexRefreshEnv = "GIT_DRS_INDEX_REFRESH"

func writeDrsMap(objectsRoot, pathname string, oid string, size int64) error {
	name := filepath.Base(pathname)
	drsObj := &drsapi.DrsObject{
		Name: &name,
		Size: size,
		Checksums: []drsapi.Checksum{
			{Type: "sha256", Checksum: oid},
		},
	}
	if existing, err := record.ReadObject(objectsRoot, oid); err == nil && existing != nil {
		drsObj = existing
		drsObj.Name = &name
		drsObj.Size = size
		drsObj.Checksums = []drsapi.Checksum{
			{Type: "sha256", Checksum: oid},
		}
	}
	return record.WriteObject(objectsRoot, drsObj, oid)
}

func CleanContent(ctx context.Context, lfsRoot, pathname string, content io.Reader, dst io.Writer, logger *slog.Logger) (retErr error) {
	objectsRoot, err := git.ResolveDRSObjectsDir(ctx)
	if err != nil {
		return fmt.Errorf("clean: resolve DRS object store: %w", err)
	}
	return CleanContentWithRoots(ctx, lfsRoot, objectsRoot, pathname, content, dst, logger)
}

func CleanContentWithRoots(ctx context.Context, lfsRoot, drsObjectsRoot, pathname string, content io.Reader, dst io.Writer, logger *slog.Logger) (retErr error) {
	if os.Getenv(IndexRefreshEnv) == "1" {
		paths, receipts, err := readIndexRefreshManifest()
		if err != nil {
			return fmt.Errorf("clean: load index refresh manifest: %w", err)
		}
		refreshPath, err := normalizeIndexRefreshPath(pathname)
		if err != nil {
			return fmt.Errorf("clean: %w", err)
		}
		if _, selected := paths[refreshPath]; selected {
			return cleanIndexedPointerForRefresh(ctx, lfsRoot, pathname, content, dst, receipts)
		}
	}
	return cleanContent(ctx, lfsRoot, drsObjectsRoot, pathname, content, dst, logger)
}

// NewCleanHandler snapshots the selected index pointers once for a Git filter
// process. Git holds the index lock during add, and the clean handler still
// checks the worktree bytes or receipt for every request.
func NewCleanHandler(ctx context.Context, lfsRoot, drsObjectsRoot string, logger *slog.Logger) (CleanFunc, error) {
	var paths map[string]struct{}
	var receipts map[string]IndexRefreshReceipt
	var pointers map[string]lfs.IndexPointer
	if os.Getenv(IndexRefreshEnv) == "1" {
		var err error
		paths, receipts, err = readIndexRefreshManifest()
		if err != nil {
			return nil, fmt.Errorf("clean: load index refresh manifest: %w", err)
		}
		root, err := git.WorktreeRoot(ctx)
		if err != nil {
			return nil, fmt.Errorf("clean: resolve index refresh worktree: %w", err)
		}
		pointers, err = lfs.ReadIndexPointers(ctx, root, slices.Collect(maps.Keys(paths)))
		if err != nil {
			return nil, fmt.Errorf("clean: load indexed pointers: %w", err)
		}
	}
	return func(ctx context.Context, req FilterRequest, content io.Reader, dst io.Writer) error {
		path := req.Pathname
		if paths != nil {
			refreshPath, err := normalizeIndexRefreshPath(path)
			if err != nil {
				return err
			}
			if _, selected := paths[refreshPath]; selected {
				indexed, ok := pointers[refreshPath]
				if !ok {
					return fmt.Errorf("refresh index: %s is not an indexed DRS pointer", refreshPath)
				}
				return cleanRefreshPointer(lfsRoot, refreshPath, content, dst, []byte(indexed.Content), receipts, hashIndexedRefreshContent)
			}
		}
		return cleanContent(ctx, lfsRoot, drsObjectsRoot, path, content, dst, logger)
	}, nil
}

func cleanContent(ctx context.Context, lfsRoot, drsObjectsRoot, pathname string, content io.Reader, dst io.Writer, logger *slog.Logger) (retErr error) {
	objDir := filepath.Join(lfsRoot, "objects")
	if err := os.MkdirAll(objDir, 0o755); err != nil {
		return fmt.Errorf("clean: mkdir LFS objects: %w", err)
	}

	tmp, cleanup := cache.TryCloneTempFromPath(pathname, objDir)
	cloned := tmp != nil
	if cloned {
		defer cleanup()
	} else {
		var err error
		tmp, err = os.CreateTemp(objDir, "git-drs-clean-*")
		if err != nil {
			return fmt.Errorf("clean: create temp file: %w", err)
		}
	}
	tmpPath := tmp.Name()
	defer func() {
		if _, statErr := os.Stat(tmpPath); statErr == nil {
			if rmErr := os.Remove(tmpPath); rmErr != nil && retErr == nil {
				retErr = fmt.Errorf("clean: remove temp file: %w", rmErr)
			}
		}
	}()

	h := sha256.New()
	var stage io.Writer = tmp
	if cloned {
		stage = &cleanCloneWriter{file: tmp}
	}
	written, err := io.Copy(stage, io.TeeReader(content, h))
	if err != nil {
		tmp.Close()
		return fmt.Errorf("clean: write temp file: %w", err)
	}
	if cloned {
		if err := tmp.Truncate(written); err != nil {
			tmp.Close()
			return fmt.Errorf("clean: set staged file size: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("clean: close temp file: %w", err)
	}
	size := written
	oid := hex.EncodeToString(h.Sum(nil))

	// A DRS pointer can use the durable DRS URI as its oid rather than the
	// payload checksum. When Git asks the clean filter to inspect a hydrated
	// file, preserve that indexed pointer if its recorded checksum proves the
	// worktree payload is unchanged. Otherwise hydration would turn the URI
	// pointer into a SHA256 LFS pointer and appear as a staged modification.
	if pointer, ok := matchingIndexedDRSPointer(pathname, oid, size, lfsRoot); ok {
		if _, err := dst.Write(pointer); err != nil {
			return fmt.Errorf("clean: write indexed DRS pointer: %w", err)
		}
		logger.Debug("clean: restored indexed DRS pointer for hydrated content", "pathname", pathname, "oid", oid, "size", size)
		return nil
	}

	if size > 0 && size < 2048 {
		if data, readErr := os.ReadFile(tmpPath); readErr == nil {
			if pointerOID, pointerSize, ok := gitpointer.Identity(data); ok {
				if _, err := dst.Write(data); err != nil {
					return fmt.Errorf("clean: write existing pointer: %w", err)
				}
				// DRS URI pointers already carry their durable lookup identity. The
				// SHA256-keyed sidecar map is only applicable to SHA256 pointers.
				if !gitpointer.IsDRSURI(pointerOID) && !gitpointer.IsPlaceholder(data) {
					if mapErr := writeDrsMap(drsObjectsRoot, pathname, pointerOID, pointerSize); mapErr != nil {
						logger.Warn("clean: failed to write DRS map entry for existing pointer", "pathname", pathname, "error", mapErr)
					}
				}
				logger.Debug("clean: passed through existing LFS pointer", "pathname", pathname, "oid", pointerOID, "size", pointerSize)
				return nil
			}
		}
	}

	cachePath, err := cache.ObjectPath(objDir, oid)
	if err != nil {
		return fmt.Errorf("clean: resolve cache path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return fmt.Errorf("clean: mkdir for cache path: %w", err)
	}
	if err := os.Rename(tmpPath, cachePath); err != nil {
		return fmt.Errorf("clean: move to cache: %w", err)
	}

	logger.Debug("clean: stored LFS object", "pathname", pathname, "oid", oid, "size", size)

	pointer := gitpointer.FormatLFS(oid, size)
	if _, err := io.WriteString(dst, pointer); err != nil {
		return fmt.Errorf("clean: write pointer: %w", err)
	}

	if mapErr := writeDrsMap(drsObjectsRoot, pathname, oid, size); mapErr != nil {
		logger.Warn("clean: failed to write DRS map entry", "pathname", pathname, "error", mapErr)
	}

	return nil
}

// The Git filter stream is authoritative. Preserve the clone's shared blocks
// for its matching prefix and write stream bytes once they differ.
type cleanCloneWriter struct {
	file    *os.File
	offset  int64
	scratch []byte
	changed bool
}

func (w *cleanCloneWriter) Write(p []byte) (int, error) {
	if !w.changed {
		w.scratch = slices.Grow(w.scratch[:0], len(p))[:len(p)]
		n, err := w.file.ReadAt(w.scratch, w.offset)
		if err != nil && err != io.EOF {
			return 0, err
		}
		if n == len(p) && bytes.Equal(p, w.scratch) {
			w.offset += int64(n)
			return n, nil
		}
		w.changed = true
	}
	n, err := w.file.WriteAt(p, w.offset)
	w.offset += int64(n)
	return n, err
}

func cleanIndexedPointerForRefresh(ctx context.Context, lfsRoot, pathname string, content io.Reader, dst io.Writer, receipts map[string]IndexRefreshReceipt) error {
	return cleanIndexedPointerForRefreshWithHasher(ctx, lfsRoot, pathname, content, dst, receipts, hashIndexedRefreshContent)
}

func cleanIndexedPointerForRefreshWithHasher(ctx context.Context, lfsRoot, pathname string, content io.Reader, dst io.Writer, receipts map[string]IndexRefreshReceipt, hashContent func(io.Reader) (int64, string, error)) error {
	pathname = filepath.ToSlash(filepath.Clean(pathname))
	if pathname == "." || pathname == ".." || strings.HasPrefix(pathname, "../") {
		return fmt.Errorf("refresh index: invalid path %q", pathname)
	}
	pointer, err := exec.CommandContext(ctx, "git", "show", ":"+pathname).Output()
	if err != nil {
		return fmt.Errorf("refresh index: read indexed pointer for %s: %w", pathname, err)
	}
	return cleanRefreshPointer(lfsRoot, pathname, content, dst, pointer, receipts, hashContent)
}

func cleanRefreshPointer(lfsRoot, pathname string, content io.Reader, dst io.Writer, pointer []byte, receipts map[string]IndexRefreshReceipt, hashContent func(io.Reader) (int64, string, error)) error {
	pointerOID, pointerSize, ok := gitpointer.Identity(pointer)
	if !ok {
		return fmt.Errorf("refresh index: %s is not an indexed DRS pointer", pathname)
	}
	if receipt, ok := matchingIndexRefreshReceipt(receipts, pathname, pointerOID, pointerSize, pointer); ok {
		before, err := os.Lstat(pathname)
		if err == nil && receipt.Matches(pathname, before) {
			size, copyErr := io.Copy(io.Discard, content)
			if copyErr != nil {
				return fmt.Errorf("refresh index: read %s: %w", pathname, copyErr)
			}
			after, statErr := os.Lstat(pathname)
			if statErr != nil || !receipt.Matches(pathname, after) || size != receipt.Size {
				return fmt.Errorf("refresh index: %s changed during checkout index refresh", pathname)
			}
			if _, err := dst.Write(pointer); err != nil {
				return fmt.Errorf("refresh index: write pointer for %s: %w", pathname, err)
			}
			return nil
		}
	}
	size, actual, err := hashContent(content)
	if err != nil {
		return fmt.Errorf("refresh index: read %s: %w", pathname, err)
	}
	if size != pointerSize {
		return fmt.Errorf("refresh index: %s changed size during checkout", pathname)
	}
	if gitpointer.IsDRSURI(pointerOID) || gitpointer.IsPlaceholder(pointer) {
		if declared := indexedPointerSHA256(pointer); declared == "" || declared != actual {
			cachedOID, ok := cachedObjectOID(pointerOID, size, lfsRoot)
			if !ok || cachedOID != actual {
				return fmt.Errorf("refresh index: %s changed after checkout", pathname)
			}
		}
	} else if !strings.EqualFold(pointerOID, actual) {
		return fmt.Errorf("refresh index: %s changed after checkout", pathname)
	}
	if _, err := dst.Write(pointer); err != nil {
		return fmt.Errorf("refresh index: write pointer for %s: %w", pathname, err)
	}
	return nil
}

func hashIndexedRefreshContent(content io.Reader) (int64, string, error) {
	h := sha256.New()
	size, err := io.Copy(h, content)
	if err != nil {
		return 0, "", err
	}
	return size, hex.EncodeToString(h.Sum(nil)), nil
}

func matchingIndexRefreshReceipt(receipts map[string]IndexRefreshReceipt, pathname, pointerOID string, pointerSize int64, pointer []byte) (IndexRefreshReceipt, bool) {
	receipt, ok := receipts[pathname]
	if !ok || receipt.OID != pointerOID || receipt.Size != pointerSize {
		return IndexRefreshReceipt{}, false
	}
	if pointerSHA256 := indexedPointerSHA256(pointer); pointerSHA256 != "" && !strings.EqualFold(pointerSHA256, receipt.SHA256) {
		return IndexRefreshReceipt{}, false
	}
	if !gitpointer.IsDRSURI(pointerOID) && !gitpointer.IsPlaceholder(pointer) && !strings.EqualFold(pointerOID, receipt.SHA256) {
		return IndexRefreshReceipt{}, false
	}
	return receipt, true
}

func indexedPointerSHA256(pointer []byte) string {
	for _, line := range strings.Split(string(pointer), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.EqualFold(fields[0], "sha256") {
			return strings.TrimPrefix(strings.ToLower(fields[1]), "sha256:")
		}
	}
	return ""
}

func matchingIndexedDRSPointer(pathname, contentOID string, size int64, lfsRoot string) ([]byte, bool) {
	pathname = filepath.ToSlash(filepath.Clean(pathname))
	if pathname == "." || pathname == ".." || strings.HasPrefix(pathname, "../") {
		return nil, false
	}
	cmd := exec.Command("git", "show", ":"+pathname)
	pointer, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	indexed, ok := gitpointer.Parse(string(pointer))
	if !ok || (!gitpointer.IsDRSURI(indexed.Oid) && !indexed.Placeholder) || indexed.Size != size {
		return nil, false
	}
	for _, line := range strings.Split(string(pointer), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.EqualFold(fields[0], "sha256") {
			checksum := strings.TrimPrefix(strings.ToLower(fields[1]), "sha256:")
			if checksum == contentOID {
				return pointer, true
			}
		}
		if len(fields) == 2 && fields[0] == "size" {
			// Reject malformed sizes even if a future pointer parser becomes
			// more permissive.
			if parsed, err := strconv.ParseInt(fields[1], 10, 64); err != nil || parsed != size {
				break
			}
		}
	}
	// Cache comparison also supports DRS services that omit SHA-256.
	if cachedOID, ok := cachedObjectOID(indexed.Oid, size, lfsRoot); ok && cachedOID == contentOID {
		return pointer, true
	}
	return nil, false
}

func cachedObjectOID(pointerOID string, size int64, lfsRoot string) (string, bool) {
	cachePath, err := cache.ObjectPath(filepath.Join(lfsRoot, "objects"), pointerOID)
	if err != nil {
		return "", false
	}
	f, err := os.Open(cachePath)
	if err != nil {
		return "", false
	}
	defer f.Close()
	h := sha256.New()
	written, err := io.Copy(h, f)
	if err != nil || written != size {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}
