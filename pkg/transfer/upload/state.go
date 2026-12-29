package upload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"

	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/calypr/syfon/client/hash"
	"github.com/gofrs/flock"
)

func pendingPushUploadPath(rt *pushRuntime, oid string) (string, error) {
	if rt == nil || strings.TrimSpace(rt.DRSObjectsRoot) == "" {
		return "", fmt.Errorf("DRS objects root is required for pending upload state")
	}
	oid = record.NormalizeOid(oid)
	if oid == "" {
		return "", fmt.Errorf("empty oid for pending upload state")
	}
	endpoint := ""
	if rt.API != nil {
		endpoint = strings.TrimRight(strings.TrimSpace(rt.API.Endpoint), "/")
	}
	identity := strings.Join([]string{
		endpoint,
		strings.TrimSpace(rt.Scope.Organization),
		strings.TrimSpace(rt.Scope.Project),
		strings.TrimSpace(rt.Scope.Bucket),
		strings.TrimSpace(rt.Scope.StoragePref),
		oid,
	}, "\x00")
	sum := sha256.Sum256([]byte(identity))
	return filepath.Join(filepath.Dir(rt.DRSObjectsRoot), "push-pending", hex.EncodeToString(sum[:])), nil
}

func uploadedPushReceiptPath(rt *pushRuntime, oid string, file lfs.LfsFileInfo, obj *drsapi.DrsObject) (string, error) {
	checksum := uploadChecksumForCandidate(file, obj)
	if checksum == "" {
		return "", nil
	}
	pending, err := pendingPushUploadPath(rt, oid)
	if err != nil {
		return "", err
	}
	target := uploadKeyFromObject(obj, rt.Scope.Bucket, rt.Scope.StoragePref)
	identity := fmt.Sprintf("%s\x00%s\x00%d\x00%s", target, checksum, file.Size, obj.Id)
	return fmt.Sprintf("%s.uploaded-%x", pending, sha256.Sum256([]byte(identity))), nil
}

func hasPendingPushUpload(rt *pushRuntime, oid string) (bool, error) {
	if rt == nil || strings.TrimSpace(rt.DRSObjectsRoot) == "" {
		return false, nil
	}
	path, err := pendingPushUploadPath(rt, oid)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func markPendingPushUpload(rt *pushRuntime, oid string) error {
	path, err := pendingPushUploadPath(rt, oid)
	if err != nil {
		return err
	}
	return writePushMarker(path)
}

func writePushMarker(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	marker, err := os.CreateTemp(dir, ".git-drs-push-*")
	if err != nil {
		return err
	}
	temporary := marker.Name()
	defer os.Remove(temporary)
	if err := marker.Sync(); err != nil {
		_ = marker.Close()
		return err
	}
	if err := marker.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	return syncPushMarkerDirectory(dir)
}

func clearPendingPushUpload(rt *pushRuntime, oid string) error {
	if rt == nil || strings.TrimSpace(rt.DRSObjectsRoot) == "" {
		return nil
	}
	path, err := pendingPushUploadPath(rt, oid)
	if err != nil {
		return err
	}
	if err := os.Remove(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	return syncPushMarkerDirectory(filepath.Dir(path))
}

func syncPushMarkerDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func uploadSourcePaths(ctx context.Context, objectsRoot, worktreeRoot, oid string, size int64, worktreePaths []string) ([]string, error) {
	oid = record.NormalizeOid(oid)
	cachePath, cacheErr := cache.ObjectPath(objectsRoot, oid)
	paths := make([]string, 0, len(worktreePaths)+1)
	var failures []error
	if cacheErr != nil {
		failures = append(failures, fmt.Errorf("resolve LFS object path: %w", cacheErr))
	} else {
		paths = append(paths, cachePath)
	}
	for _, path := range worktreePaths {
		if path != "" && !filepath.IsAbs(path) && worktreeRoot != "" {
			path = filepath.Join(worktreeRoot, filepath.FromSlash(path))
		}
		if path != cachePath {
			paths = append(paths, path)
		}
	}

	sources := paths[:0]
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info, err := os.Lstat(path)
		switch {
		case err != nil:
			failures = append(failures, err)
		case !info.Mode().IsRegular():
			failures = append(failures, fmt.Errorf("upload source %s is not a regular file", path))
		case info.Size() != size:
			failures = append(failures, fmt.Errorf("upload source %s has %d bytes, expected %d", path, info.Size(), size))
		default:
			sources = append(sources, path)
		}
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("no valid local payload for oid %s: %w", oid, errors.Join(failures...))
	}
	return sources, nil
}

type contextUploadReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextUploadReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

type verifiedUploadSnapshot struct {
	path     string
	checksum string
	lock     *flock.Flock
}

func prepareUploadSnapshot(ctx context.Context, rt *pushRuntime, candidate uploadCandidate) (_ *verifiedUploadSnapshot, retErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	drsObject := candidate.obj
	if drsObject == nil {
		return nil, fmt.Errorf("DRS object is required for upload oid %s", candidate.oid)
	}
	if rt.Backend == nil {
		return nil, fmt.Errorf("upload backend is required")
	}
	if !candidate.file.Placeholder {
		pointerOID := record.NormalizeOid(candidate.file.Oid)
		declaredSHA256 := objectSHA256(drsObject)
		if len(pointerOID) == sha256.Size*2 && declaredSHA256 != "" && declaredSHA256 != pointerOID {
			return nil, fmt.Errorf("DRS metadata SHA-256 %s conflicts with tracked payload SHA-256 %s for oid %s", declaredSHA256, pointerOID, candidate.oid)
		}
	}
	expectedSHA256 := uploadChecksumForCandidate(candidate.file, drsObject)
	snapshotPath, err := verifiedUploadSnapshotPath(rt, candidate, expectedSHA256)
	if err != nil {
		return nil, err
	}
	lockPath, err := verifiedUploadSnapshotLockPath(snapshotPath)
	if err != nil {
		return nil, err
	}
	lockDir := filepath.Dir(lockPath)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("create verified upload staging directory: %w", err)
	}
	if err := os.Chmod(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("secure verified upload staging directory: %w", err)
	}
	stageLock := flock.New(lockPath)
	locked, err := stageLock.TryLockContext(ctx, 100*time.Millisecond)
	if err != nil {
		_ = stageLock.Close()
		return nil, fmt.Errorf("lock verified upload snapshot: %w", err)
	}
	if !locked {
		_ = stageLock.Close()
		return nil, fmt.Errorf("lock verified upload snapshot: %w", ctx.Err())
	}
	defer func() {
		if retErr != nil {
			_ = stageLock.Close()
		}
	}()
	checksum := hash.NormalizeChecksum(expectedSHA256)
	if err := stageVerifiedUploadSource(ctx, candidate.sources, snapshotPath, checksum, drsObject.Size); err != nil {
		return nil, err
	}
	return &verifiedUploadSnapshot{path: snapshotPath, checksum: checksum, lock: stageLock}, nil
}

func verifiedUploadSnapshotPath(rt *pushRuntime, candidate uploadCandidate, expectedSHA256 string) (string, error) {
	if rt == nil || strings.TrimSpace(rt.DRSObjectsRoot) == "" {
		return "", fmt.Errorf("DRS objects root is required for verified upload staging")
	}
	checksum := hash.NormalizeChecksum(expectedSHA256)
	if checksum == "" && !candidate.file.Placeholder {
		return "", fmt.Errorf("a valid SHA-256 is required to upload oid %s", candidate.oid)
	}
	if checksum != "" && len(checksum) != sha256.Size*2 {
		return "", fmt.Errorf("a valid SHA-256 is required to upload oid %s", candidate.oid)
	}
	if candidate.obj == nil {
		return "", fmt.Errorf("DRS object is required for upload oid %s", candidate.oid)
	}
	if candidate.obj.Size < 0 {
		return "", fmt.Errorf("DRS object %s has invalid negative size %d", candidate.obj.Id, candidate.obj.Size)
	}
	identity := strings.Join([]string{
		pushEndpoint(rt),
		strings.TrimSpace(rt.Scope.Organization),
		strings.TrimSpace(rt.Scope.Project),
		strings.TrimSpace(rt.Scope.Bucket),
		strings.TrimSpace(rt.Scope.StoragePref),
		record.NormalizeOid(candidate.oid),
		strings.TrimSpace(candidate.obj.Id),
		uploadKeyFromObject(candidate.obj, rt.Scope.Bucket, rt.Scope.StoragePref),
		checksum,
		fmt.Sprint(candidate.obj.Size),
	}, "\x00")
	sum := sha256.Sum256([]byte(identity))
	return filepath.Join(filepath.Dir(rt.DRSObjectsRoot), "push-staging", hex.EncodeToString(sum[:])+".payload"), nil
}

func verifyUploadSnapshot(ctx context.Context, path, checksum string, size int64) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("verified upload snapshot %s is not a regular file", path)
	}
	if info.Size() != size {
		return false, nil
	}
	if checksum == "" {
		return true, nil
	}
	matches, err := cache.FileMatchesSHA256Context(ctx, path, checksum)
	if err != nil {
		return false, err
	}
	return matches, nil
}

func stageVerifiedUploadSource(ctx context.Context, sources []string, snapshot, checksum string, expectedSize int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, statErr := os.Lstat(snapshot); statErr == nil {
		matches, verifyErr := verifyUploadSnapshot(ctx, snapshot, checksum, expectedSize)
		if verifyErr != nil {
			return fmt.Errorf("verify retained upload snapshot %s: %w", snapshot, verifyErr)
		}
		if matches {
			return nil
		}
		if err := os.Remove(snapshot); err != nil {
			return fmt.Errorf("remove invalid retained upload snapshot %s: %w", snapshot, err)
		}
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("inspect retained upload snapshot %s: %w", snapshot, statErr)
	}

	var failures []error
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := copyVerifiedUploadSource(ctx, source, snapshot, checksum, expectedSize); err != nil {
			failures = append(failures, err)
			continue
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(failures) == 0 {
		return fmt.Errorf("no upload source is available for snapshot %s", snapshot)
	}
	return errors.Join(failures...)
}

func copyVerifiedUploadSource(ctx context.Context, source, snapshot, checksum string, expectedSize int64) error {
	info, err := os.Lstat(source)
	if err != nil {
		return fmt.Errorf("inspect upload source %s: %w", source, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("upload source %s is not a regular file", source)
	}

	src, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open upload source %s: %w", source, err)
	}
	defer src.Close()
	info, err = src.Stat()
	if err != nil {
		return fmt.Errorf("stat upload source %s: %w", source, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("upload source %s is not a regular file", source)
	}

	if info.Size() != expectedSize {
		return fmt.Errorf("upload source %s has %d bytes, but DRS metadata declares %d", source, info.Size(), expectedSize)
	}

	dir := filepath.Dir(snapshot)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create verified upload staging directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("secure verified upload staging directory: %w", err)
	}
	temporary, err := os.CreateTemp(dir, ".git-drs-upload-stage-*")
	if err != nil {
		return fmt.Errorf("create verified upload snapshot: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("secure verified upload snapshot: %w", err)
	}
	digest := sha256.New()
	bytesCopied, copyErr := io.Copy(io.MultiWriter(temporary, digest), contextUploadReader{ctx: ctx, r: src})
	if copyErr != nil {
		_ = temporary.Close()
		return fmt.Errorf("stage upload source %s: %w", source, copyErr)
	}
	actualChecksum := hex.EncodeToString(digest.Sum(nil))
	if checksum != "" && actualChecksum != checksum {
		_ = temporary.Close()
		return fmt.Errorf("upload source %s changed or does not match SHA-256 %s (got %s)", source, checksum, actualChecksum)
	}
	if bytesCopied != expectedSize {
		_ = temporary.Close()
		return fmt.Errorf("upload source %s has %d bytes, but DRS metadata declares %d", source, bytesCopied, expectedSize)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("sync verified upload snapshot: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close verified upload snapshot: %w", err)
	}
	if err := os.Rename(temporaryPath, snapshot); err != nil {
		return fmt.Errorf("publish verified upload snapshot %s: %w", snapshot, err)
	}
	if err := syncPushMarkerDirectory(dir); err != nil {
		return fmt.Errorf("sync verified upload staging directory: %w", err)
	}
	return nil
}

func pushEndpoint(rt *pushRuntime) string {
	if rt == nil || rt.API == nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(rt.API.Endpoint), "/")
}

func verifiedUploadSnapshotLockPath(snapshot string) (string, error) {
	name := strings.TrimSuffix(filepath.Base(snapshot), ".payload")
	if len(name) < 2 {
		return "", fmt.Errorf("invalid verified upload snapshot path %q", snapshot)
	}
	return filepath.Join(filepath.Dir(snapshot), ".locks", name[:2]+".lock"), nil
}

func removeVerifiedUploadSnapshot(path string) error {
	if err := os.Remove(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	return syncPushMarkerDirectory(filepath.Dir(path))
}

func removeSnapshotAfterReceipt(rt *pushRuntime, candidate uploadCandidate) error {
	checksum := uploadChecksumForCandidate(candidate.file, candidate.obj)
	path, err := verifiedUploadSnapshotPath(rt, candidate, checksum)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	lockPath, err := verifiedUploadSnapshotLockPath(path)
	if err != nil {
		return err
	}
	lock := flock.New(lockPath)
	defer lock.Close()
	acquired, err := lock.TryLock()
	if err != nil || !acquired {
		return err
	}
	return removeVerifiedUploadSnapshot(path)
}
