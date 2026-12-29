package pull

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	gitcache "github.com/calypr/git-drs/pkg/gitrepo/cache"
	gitinventory "github.com/calypr/git-drs/pkg/gitrepo/inventory"
	gitpaths "github.com/calypr/git-drs/pkg/gitrepo/paths"
	gitpointer "github.com/calypr/git-drs/pkg/gitrepo/pointer"

	internalfilter "github.com/calypr/git-drs/pkg/gitrepo/filter"

	"github.com/calypr/git-drs/pkg/transfer/download"
	transferprogress "github.com/calypr/git-drs/pkg/transfer/progress"
	"github.com/calypr/syfon/client/hash"
)

func checkoutDownloadedFiles(ctx context.Context, files []pointerFile, progress *transferprogress.PullProgressRenderer, readOnly bool, objectsRoot string, downloads map[string]pullDownloadResult) ([]internalfilter.IndexRefreshReceipt, error) {
	worktreeRoot, err := gitpaths.WorktreeRoot(ctx)
	hasGitRoot := err == nil
	if err != nil {
		// Unit-level callers may provide an isolated checkout directory without
		// initializing Git. The command path always has an inventory from Git,
		// so this fallback preserves that helper's historical behavior.
		worktreeRoot, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("resolve checkout worktree root: %w", err)
		}
	}
	var indexedPointers map[string]gitinventory.IndexPointer
	if hasGitRoot {
		paths := make([]string, 0, len(files))
		for _, file := range files {
			if file.Name != "" {
				paths = append(paths, file.Name)
			}
		}
		indexedPointers, err = gitinventory.ReadIndexPointers(ctx, worktreeRoot, paths)
		if err != nil {
			return nil, fmt.Errorf("failed to inspect indexed checkout pointers: %w", err)
		}
	}
	receipts := make([]internalfilter.IndexRefreshReceipt, 0, len(files))
	for _, f := range files {
		if strings.TrimSpace(f.Name) == "" || strings.TrimSpace(f.Oid) == "" {
			continue
		}
		srcPath, err := gitcache.ObjectPath(objectsRoot, f.Oid)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve cached object for %s: %w", f.Oid, err)
		}
		freshDownload := downloads[f.Oid].verifyOnCheckout
		var state cachedObjectState
		if freshDownload {
			info, err := os.Stat(srcPath)
			if err != nil {
				return nil, fmt.Errorf("stat downloaded cache object for %s: %w", f.Oid, err)
			}
			if !info.Mode().IsRegular() || info.Size() != f.Size || download.IncompleteDownloadCheckpoint(srcPath, f.Size) {
				return nil, fmt.Errorf("downloaded cache object for %s is incomplete", f.Oid)
			}
			state = cachedObjectState{exists: true, info: info}
		} else {
			state, err = inspectCachedPointer(srcPath, f)
			if err != nil {
				return nil, fmt.Errorf("refusing to checkout invalid cached object for %s: %w", f.Oid, err)
			}
			if !state.complete {
				return nil, fmt.Errorf("refusing to checkout invalid cached object for %s", f.Oid)
			}
		}
		dstPath, err := gitpaths.SafeWorktreePath(worktreeRoot, f.Name)
		if err != nil {
			return nil, fmt.Errorf("refusing to checkout %s: %w", f.Name, err)
		}
		indexed, ok := indexedPointers[f.Name]
		if hasGitRoot && (!ok || !indexedCheckoutPointerMatches(indexed.Info, f)) {
			return nil, fmt.Errorf("refusing to checkout %s: indexed pointer differs from the selected pointer", f.Name)
		}
		if info, statErr := os.Lstat(dstPath); statErr == nil {
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("refusing to checkout over non-regular file %s", f.Name)
			}
			if info.Size() == f.Size {
				if expectedSHA := expectedPointerSHA256(f); expectedSHA != "" {
					progress.OnExistingFileVerificationStart(toPullFile(f))
					if verifyPointerAtPathWithProgress(dstPath, f, func(n int64) { progress.OnExistingFileProgress(f.Name, n) }) == nil {
						if after, statErr := os.Lstat(dstPath); statErr == nil && internalfilter.SameIndexRefreshFile(info, after) {
							if receipt, ok := internalfilter.NewIndexRefreshReceipt(f.Name, f.Oid, expectedSHA, f.Size, after); ok {
								receipts = append(receipts, receipt)
							}
						}
						continue
					}
				} else {
					same, compareErr := filesHaveSameContent(dstPath, srcPath)
					if compareErr != nil {
						return nil, fmt.Errorf("failed to verify existing checkout file %s: %w", f.Name, compareErr)
					}
					if same {
						continue
					}
				}
			}
			matchesPointer, pointerErr := checkoutFileMatchesPointer(dstPath, f)
			if pointerErr != nil {
				return nil, fmt.Errorf("failed to inspect checkout file %s: %w", f.Name, pointerErr)
			}
			if !matchesPointer {
				return nil, fmt.Errorf("refusing to overwrite modified checkout file %s", f.Name)
			}
		} else if !os.IsNotExist(statErr) {
			return nil, fmt.Errorf("failed to inspect checkout path %s: %w", f.Name, statErr)
		}
		progress.OnCheckoutStart(toPullFile(f))
		if dir := filepath.Dir(dstPath); dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("failed to create directory for %s: %w", f.Name, err)
			}
		}
		mode := os.FileMode(0o644)
		if info, statErr := os.Lstat(dstPath); statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("refusing to checkout through symlink %s", f.Name)
			}
			mode = info.Mode().Perm() | 0o200
		} else if !os.IsNotExist(statErr) {
			return nil, fmt.Errorf("failed to inspect checkout path %s: %w", f.Name, statErr)
		}
		if dstPath, err = gitpaths.SafeWorktreePath(worktreeRoot, f.Name); err != nil {
			return nil, fmt.Errorf("refusing to checkout %s: %w", f.Name, err)
		}
		if readOnly {
			mode = 0o444
		}
		src, err := os.Open(srcPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read cached object %s: %w", srcPath, err)
		}
		receipt, hasReceipt, err := replaceCheckoutFile(ctx, dstPath, src, f, mode, func(n int64) { progress.OnCheckoutProgress(f.Name, n) })
		if err != nil {
			return nil, fmt.Errorf("failed to checkout %s: %w", f.Name, err)
		}
		if freshDownload {
			state.complete = true
			rememberVerifiedCache(srcPath, f, state)
			delete(downloads, f.Oid)
		}
		if hasReceipt {
			receipts = append(receipts, receipt)
		}
	}
	return receipts, nil
}

// verifiedHydratedWorktreeReceipts identifies selected paths that already hold
// the payload named by their pointer. It only accepts paths with a trusted
// SHA-256 (from the pointer or its DRS metadata), and it verifies that the
// indexed pointer still matches before allowing an index refresh.
func verifiedHydratedWorktreeReceipts(ctx context.Context, worktreeRoot string, files []pointerFile) (map[string]internalfilter.IndexRefreshReceipt, error) {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		if file.Name != "" && expectedPointerSHA256(file) != "" {
			paths = append(paths, file.Name)
		}
	}
	receipts := make(map[string]internalfilter.IndexRefreshReceipt, len(paths))
	if len(paths) == 0 {
		return receipts, nil
	}
	indexed, err := gitinventory.ReadIndexPointers(ctx, worktreeRoot, paths)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect indexed checkout pointers: %w", err)
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		expected := expectedPointerSHA256(file)
		if expected == "" || (!file.Placeholder && !gitpointer.IsDRSURI(file.Oid) && !strings.EqualFold(hash.NormalizeChecksum(file.Oid), expected)) {
			continue
		}
		indexPointer, ok := indexed[file.Name]
		if !ok || !indexedCheckoutPointerMatches(indexPointer.Info, file) {
			continue
		}
		worktreePath, err := gitpaths.SafeWorktreePath(worktreeRoot, file.Name)
		if err != nil {
			continue
		}
		before, err := os.Lstat(worktreePath)
		if err != nil || !before.Mode().IsRegular() || before.Size() != file.Size {
			continue
		}
		matches, err := gitcache.FileMatchesSHA256Context(ctx, worktreePath, expected)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || !matches {
			continue
		}
		after, err := os.Lstat(worktreePath)
		if err != nil || !internalfilter.SameIndexRefreshFile(before, after) {
			continue
		}
		receipt, ok := internalfilter.NewIndexRefreshReceipt(file.Name, file.Oid, expected, file.Size, after)
		if ok {
			receipts[file.Name] = receipt
		}
	}
	return receipts, nil
}

type checkoutProgressWriter struct {
	ctx        context.Context
	dst        io.Writer
	onProgress func(int64)
	bytes      int64
	reported   int64
}

func (w *checkoutProgressWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.dst.Write(p)
	w.bytes += int64(n)
	if w.onProgress != nil && w.bytes-w.reported >= 64<<20 {
		w.onProgress(w.bytes)
		w.reported = w.bytes
	}
	return n, err
}

func replaceCheckoutFile(ctx context.Context, dstPath string, src io.ReadCloser, pointer pointerFile, mode os.FileMode, onProgress func(int64)) (internalfilter.IndexRefreshReceipt, bool, error) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	defer func() {
		if src != nil {
			_ = src.Close()
		}
	}()
	stage, err := os.CreateTemp(filepath.Dir(dstPath), ".git-drs-checkout-*")
	if err != nil {
		return internalfilter.IndexRefreshReceipt{}, false, err
	}
	stagePath := stage.Name()
	defer os.Remove(stagePath)
	hasher := sha256.New()
	writer := &checkoutProgressWriter{ctx: ctx, dst: io.MultiWriter(stage, hasher), onProgress: onProgress}
	copied, err := io.Copy(writer, src)
	if err != nil {
		stage.Close()
		return internalfilter.IndexRefreshReceipt{}, false, err
	}
	if onProgress != nil {
		onProgress(copied)
	}
	if err := stage.Close(); err != nil {
		return internalfilter.IndexRefreshReceipt{}, false, err
	}
	if err := src.Close(); err != nil {
		return internalfilter.IndexRefreshReceipt{}, false, err
	}
	src = nil
	if pointer.Size >= 0 && copied != pointer.Size {
		return internalfilter.IndexRefreshReceipt{}, false, fmt.Errorf("checkout size mismatch: expected %d, got %d", pointer.Size, copied)
	}
	actual := hex.EncodeToString(hasher.Sum(nil))
	if !pointer.Placeholder && strings.TrimSpace(pointer.Oid) != "" && !gitpointer.IsDRSURI(pointer.Oid) && !strings.EqualFold(hash.NormalizeChecksum(pointer.Oid), actual) {
		return internalfilter.IndexRefreshReceipt{}, false, fmt.Errorf("checkout sha256 mismatch: expected %s, got %s", pointer.Oid, actual)
	}
	if pointer.SHA256 != "" && !strings.EqualFold(pointer.SHA256, actual) {
		return internalfilter.IndexRefreshReceipt{}, false, fmt.Errorf("checkout sha256 mismatch: expected %s, got %s", pointer.SHA256, actual)
	}
	if err := os.Chmod(stagePath, mode); err != nil {
		return internalfilter.IndexRefreshReceipt{}, false, err
	}
	stagedInfo, err := os.Lstat(stagePath)
	if err != nil {
		return internalfilter.IndexRefreshReceipt{}, false, err
	}
	if err := checkCheckoutDestination(dstPath, stagePath, pointer); err != nil {
		return internalfilter.IndexRefreshReceipt{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return internalfilter.IndexRefreshReceipt{}, false, err
	}
	if err := os.Rename(stagePath, dstPath); err != nil {
		return internalfilter.IndexRefreshReceipt{}, false, err
	}
	checkedOutInfo, err := os.Lstat(dstPath)
	if err != nil {
		return internalfilter.IndexRefreshReceipt{}, false, nil
	}
	if !internalfilter.SameIndexRefreshFile(stagedInfo, checkedOutInfo) {
		return internalfilter.IndexRefreshReceipt{}, false, nil
	}
	receipt, ok := internalfilter.NewIndexRefreshReceipt(pointer.Name, pointer.Oid, actual, copied, checkedOutInfo)
	if !ok {
		return internalfilter.IndexRefreshReceipt{}, false, nil
	}
	return receipt, true, nil
}

// checkCheckoutDestination permits a missing path, the pointer that pull is
// hydrating, or bytes identical to the verified staged payload. Any other
// existing content may be a user's edit and must not be replaced.
func checkCheckoutDestination(dstPath, payloadPath string, pointer pointerFile) error {
	info, err := os.Lstat(dstPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to overwrite non-regular checkout path %s", dstPath)
	}
	if payloadPath != "" && info.Size() == pointer.Size {
		same, compareErr := filesHaveSameContent(dstPath, payloadPath)
		if compareErr != nil {
			return compareErr
		}
		if same {
			return nil
		}
	}
	matches, err := checkoutFileMatchesPointer(dstPath, pointer)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("refusing to overwrite modified checkout file %s", dstPath)
	}
	return nil
}

func checkoutFileMatchesPointer(path string, file pointerFile) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() > gitpointer.MaxFileBytes {
		return false, nil
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	return checkoutPointerBytesMatch(content, file), nil
}

func checkoutPointerBytesMatch(content []byte, file pointerFile) bool {
	oid, size, ok := gitpointer.Identity(content)
	if !ok || size != file.Size || gitpointer.IsPlaceholder(content) != file.Placeholder {
		return false
	}
	wantOID := strings.TrimSpace(file.Oid)
	if gitpointer.IsDRSURI(wantOID) {
		if gitpointer.NormalizeDRSURI(oid) != gitpointer.NormalizeDRSURI(wantOID) {
			return false
		}
	} else if !strings.EqualFold(hash.NormalizeChecksum(oid), hash.NormalizeChecksum(wantOID)) {
		return false
	}
	if wantSHA := expectedPointerSHA256(file); wantSHA != "" {
		for _, line := range strings.Split(string(content), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && strings.EqualFold(fields[0], "sha256") && !strings.EqualFold(hash.NormalizeChecksum(fields[1]), hash.NormalizeChecksum(wantSHA)) {
				return false
			}
		}
	}
	return true
}

func indexedCheckoutPointerMatches(info gitinventory.LfsFileInfo, file pointerFile) bool {
	if info.Size != file.Size || info.Placeholder != file.Placeholder {
		return false
	}
	if gitpointer.IsDRSURI(info.Oid) || gitpointer.IsDRSURI(file.Oid) {
		if gitpointer.NormalizeDRSURI(info.Oid) != gitpointer.NormalizeDRSURI(file.Oid) {
			return false
		}
	} else if !strings.EqualFold(hash.NormalizeChecksum(info.Oid), hash.NormalizeChecksum(file.Oid)) {
		return false
	}
	if info.SHA256 != "" && !strings.EqualFold(hash.NormalizeChecksum(info.SHA256), hash.NormalizeChecksum(file.SHA256)) {
		return false
	}
	return true
}

func filesHaveSameContent(firstPath, secondPath string) (bool, error) {
	first, err := os.Open(firstPath)
	if err != nil {
		return false, err
	}
	defer first.Close()
	second, err := os.Open(secondPath)
	if err != nil {
		return false, err
	}
	defer second.Close()
	firstBuf := make([]byte, 64<<10)
	secondBuf := make([]byte, len(firstBuf))
	for {
		firstN, firstErr := first.Read(firstBuf)
		secondN, secondErr := second.Read(secondBuf)
		if firstN != secondN || !bytes.Equal(firstBuf[:firstN], secondBuf[:secondN]) {
			return false, nil
		}
		if firstErr == io.EOF || secondErr == io.EOF {
			return firstErr == io.EOF && secondErr == io.EOF, nil
		}
		if firstErr != nil {
			return false, firstErr
		}
		if secondErr != nil {
			return false, secondErr
		}
	}
}

func alreadyHydratedInGit(ctx context.Context, files []pointerFile, worktreeRoot string) bool {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		path, err := gitpaths.SafeWorktreePath(worktreeRoot, file.Name)
		if err != nil {
			return false
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
			return false
		}
		if info.Size() <= 2048 {
			content, err := os.ReadFile(path)
			if err != nil {
				return false
			}
			if _, _, pointer := gitpointer.Identity(content); pointer {
				return false
			}
		}
		paths = append(paths, file.Name)
	}
	if len(paths) == 0 {
		return false
	}
	return internalfilter.IndexPathsClean(ctx, worktreeRoot, paths)
}

func refreshGitIndexForHydratedFiles(ctx context.Context, worktreeRoot string, files []pointerFile, receipts []internalfilter.IndexRefreshReceipt) error {
	paths := make([]string, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		if file.Name == "" {
			continue
		}
		if _, ok := seen[file.Name]; !ok {
			paths = append(paths, file.Name)
			seen[file.Name] = struct{}{}
		}
	}
	return internalfilter.RefreshIndex(ctx, worktreeRoot, paths, receipts)
}
