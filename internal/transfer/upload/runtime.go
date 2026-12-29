package upload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/calypr/git-drs/internal/config"
	"github.com/calypr/git-drs/internal/drslog"
	localdrsobject "github.com/calypr/git-drs/internal/drsobject"
	"github.com/calypr/git-drs/internal/lfs"
	"github.com/calypr/git-drs/internal/remoteruntime"
	drsapi "github.com/calypr/syfon/apigen/drs"
	syaccess "github.com/calypr/syfon/client/access"
	sycommon "github.com/calypr/syfon/client/common"
	conf "github.com/calypr/syfon/client/config"
	"github.com/calypr/syfon/client/hash"
	"github.com/calypr/syfon/client/logs"
	syservices "github.com/calypr/syfon/client/services"
	sytransfer "github.com/calypr/syfon/client/transfer"
	"github.com/calypr/syfon/client/transfer/engine"
	"github.com/gofrs/flock"
)

type pushScope struct {
	Organization string
	Project      string
	Bucket       string
	StoragePref  string
}

type pushTuning struct {
	Upsert             bool
	ForceUpload        bool
	MultiPartThreshold int64
	UploadConcurrency  int
}

type pushRuntime struct {
	API            *remoteruntime.GitContext
	Backend        sytransfer.MultipartBackend
	Credential     *conf.Credential
	Logger         *slog.Logger
	Scope          pushScope
	Tuning         pushTuning
	ObjectsRoot    string
	DRSObjectsRoot string
}

func newPushRuntime(cl *remoteruntime.GitContext) *pushRuntime {
	if cl == nil {
		return &pushRuntime{}
	}
	var backend sytransfer.MultipartBackend
	if cl.Client != nil {
		backend = cl.Client.Data()
	}
	return &pushRuntime{
		API:        cl,
		Backend:    backend,
		Credential: cl.Credential,
		Logger:     cl.Logger,
		Scope: pushScope{
			Organization: cl.Organization,
			Project:      cl.ProjectId,
			Bucket:       cl.BucketName,
			StoragePref:  cl.StoragePrefix,
		},
		Tuning: pushTuning{
			Upsert:             cl.Upsert,
			ForceUpload:        cl.ForceUpload,
			MultiPartThreshold: cl.MultiPartThreshold,
			UploadConcurrency:  cl.UploadConcurrency,
		},
	}
}

func pendingPushUploadPath(rt *pushRuntime, oid string) (string, error) {
	if rt == nil || strings.TrimSpace(rt.DRSObjectsRoot) == "" {
		return "", fmt.Errorf("DRS objects root is required for pending upload state")
	}
	oid = localdrsobject.NormalizeOid(oid)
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

func uploadKeyFromObject(obj *drsapi.DrsObject, bucket string, storagePrefix string) string {
	prefix := strings.Trim(strings.TrimSpace(storagePrefix), "/")
	applyPrefix := func(key string) string {
		key = strings.Trim(strings.TrimSpace(key), "/")
		if key == "" {
			return ""
		}
		if prefix == "" || key == prefix || strings.HasPrefix(key, prefix+"/") {
			return key
		}
		return prefix + "/" + key
	}

	if obj != nil && obj.AccessMethods != nil && len(*obj.AccessMethods) > 0 {
		raw := ""
		if (*obj.AccessMethods)[0].AccessUrl != nil {
			raw = strings.TrimSpace((*obj.AccessMethods)[0].AccessUrl.Url)
		}
		if raw != "" {
			if u, err := url.Parse(raw); err == nil && strings.EqualFold(u.Scheme, "s3") {
				key := strings.TrimSpace(strings.TrimPrefix(u.Path, "/"))
				if key != "" && (bucket == "" || strings.EqualFold(strings.TrimSpace(u.Host), strings.TrimSpace(bucket))) {
					return key
				}
			}
		}
	}
	if obj != nil {
		return applyPrefix(hash.ConvertDrsChecksumsToHashInfo(obj.Checksums).SHA256)
	}
	return ""
}

func resolveUploadSourcePathsAt(ctx context.Context, objectsRoot string, oid string, worktreePaths []string, isPointer bool, repositoryRoot ...string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	oid = localdrsobject.NormalizeOid(oid)
	if oid == "" {
		return "", false, fmt.Errorf("empty oid")
	}

	lfsObjPath, cacheErr := lfs.ObjectPath(objectsRoot, oid)
	if cacheErr != nil {
		cacheErr = fmt.Errorf("resolve LFS object path: %w", cacheErr)
	} else if st, statErr := os.Lstat(lfsObjPath); statErr != nil {
		cacheErr = fmt.Errorf("stat LFS object %s: %w", lfsObjPath, statErr)
	} else if !st.Mode().IsRegular() {
		cacheErr = fmt.Errorf("LFS object %s is not a regular file", lfsObjPath)
	} else if matches, hashErr := lfs.FileMatchesSHA256Context(ctx, lfsObjPath, oid); hashErr != nil {
		cacheErr = fmt.Errorf("validate LFS object %s against SHA-256 %s: %w", lfsObjPath, oid, hashErr)
	} else if matches {
		return lfsObjPath, true, nil
	} else {
		cacheErr = fmt.Errorf("LFS object %s does not match SHA-256 %s", lfsObjPath, oid)
	}

	worktreeRoot := ""
	if len(repositoryRoot) > 0 {
		worktreeRoot = repositoryRoot[0]
	}
	if isPointer {
		var sourceErrors []error
		if cacheErr != nil {
			sourceErrors = append(sourceErrors, cacheErr)
		}
		// Historical inventory identifies the committed pointer blob, but the
		// current worktree may already be hydrated with the payload. Try every
		// historical path for this checksum because one alias can be hydrated
		// while another still contains its pointer file.
		for _, worktreePath := range worktreePaths {
			worktreePath = resolveUploadWorktreePath(worktreeRoot, worktreePath)
			st, statErr := os.Lstat(worktreePath)
			if statErr != nil {
				sourceErrors = append(sourceErrors, fmt.Errorf("stat worktree path %s: %w", worktreePath, statErr))
				continue
			}
			if !st.Mode().IsRegular() {
				sourceErrors = append(sourceErrors, fmt.Errorf("worktree path %s is not a regular file", worktreePath))
				continue
			}
			matches, hashErr := lfs.FileMatchesSHA256Context(ctx, worktreePath, oid)
			if err := ctx.Err(); err != nil {
				return "", false, err
			}
			if hashErr != nil {
				sourceErrors = append(sourceErrors, fmt.Errorf("validate worktree payload %s against SHA-256 %s: %w", worktreePath, oid, hashErr))
			} else if matches {
				return worktreePath, true, nil
			} else {
				sourceErrors = append(sourceErrors, fmt.Errorf("worktree payload %s does not match SHA-256 %s", worktreePath, oid))
			}
		}
		return "", false, fmt.Errorf("no valid local payload for oid %s: %w", oid, errors.Join(sourceErrors...))
	}

	worktreePath := ""
	if len(worktreePaths) > 0 {
		worktreePath = resolveUploadWorktreePath(worktreeRoot, worktreePaths[0])
	}
	st, statErr := os.Lstat(worktreePath)
	if statErr != nil {
		if cacheErr != nil {
			return "", false, fmt.Errorf("no valid local payload for oid %s: %w", oid, errors.Join(cacheErr, fmt.Errorf("stat worktree path %s: %w", worktreePath, statErr)))
		}
		return "", false, fmt.Errorf("stat worktree path %s: %w", worktreePath, statErr)
	}
	if !st.Mode().IsRegular() {
		return "", false, fmt.Errorf("worktree path %s is not a regular file", worktreePath)
	}
	return worktreePath, true, nil
}

func resolveUploadWorktreePath(repositoryRoot, path string) string {
	if path == "" || filepath.IsAbs(path) || strings.TrimSpace(repositoryRoot) == "" {
		return path
	}
	return filepath.Join(repositoryRoot, filepath.FromSlash(path))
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
		localdrsobject.NormalizeOid(candidate.oid),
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
	matches, err := lfs.FileMatchesSHA256Context(ctx, path, checksum)
	if err != nil {
		return false, err
	}
	return matches, nil
}

func stageVerifiedUploadSource(ctx context.Context, source, snapshot, checksum string, expectedSize int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if _, statErr := os.Lstat(snapshot); statErr == nil {
		matches, verifyErr := verifyUploadSnapshot(ctx, snapshot, checksum, expectedSize)
		if verifyErr != nil {
			return "", fmt.Errorf("verify retained upload snapshot %s: %w", snapshot, verifyErr)
		}
		if matches {
			return snapshot, nil
		}
		if err := os.Remove(snapshot); err != nil {
			return "", fmt.Errorf("remove invalid retained upload snapshot %s: %w", snapshot, err)
		}
	} else if !os.IsNotExist(statErr) {
		return "", fmt.Errorf("inspect retained upload snapshot %s: %w", snapshot, statErr)
	}

	info, err := os.Lstat(source)
	if err != nil {
		return "", fmt.Errorf("inspect upload source %s: %w", source, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("upload source %s is not a regular file", source)
	}

	src, err := os.Open(source)
	if err != nil {
		return "", fmt.Errorf("open upload source %s: %w", source, err)
	}
	defer src.Close()
	info, err = src.Stat()
	if err != nil {
		return "", fmt.Errorf("stat upload source %s: %w", source, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("upload source %s is not a regular file", source)
	}

	dir := filepath.Dir(snapshot)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create verified upload staging directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("secure verified upload staging directory: %w", err)
	}
	temporary, err := os.CreateTemp(dir, ".git-drs-upload-stage-*")
	if err != nil {
		return "", fmt.Errorf("create verified upload snapshot: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("secure verified upload snapshot: %w", err)
	}
	digest := sha256.New()
	bytesCopied, copyErr := io.Copy(io.MultiWriter(temporary, digest), contextUploadReader{ctx: ctx, r: src})
	if copyErr != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("stage upload source %s: %w", source, copyErr)
	}
	actualChecksum := hex.EncodeToString(digest.Sum(nil))
	if checksum != "" && actualChecksum != checksum {
		_ = temporary.Close()
		return "", fmt.Errorf("upload source %s changed or does not match SHA-256 %s (got %s)", source, checksum, actualChecksum)
	}
	if bytesCopied != expectedSize {
		_ = temporary.Close()
		return "", fmt.Errorf("upload source %s has %d bytes, but DRS metadata declares %d", source, bytesCopied, expectedSize)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("sync verified upload snapshot: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return "", fmt.Errorf("close verified upload snapshot: %w", err)
	}
	if err := os.Rename(temporaryPath, snapshot); err != nil {
		return "", fmt.Errorf("publish verified upload snapshot %s: %w", snapshot, err)
	}
	if err := syncPushMarkerDirectory(dir); err != nil {
		return "", fmt.Errorf("sync verified upload staging directory: %w", err)
	}
	return snapshot, nil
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

func removeVerifiedUploadSnapshot(rt *pushRuntime, candidate uploadCandidate, expectedSHA256 string) error {
	path, err := verifiedUploadSnapshotPath(rt, candidate, expectedSHA256)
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

func uploadFileForCandidate(rt *pushRuntime, ctx context.Context, candidate uploadCandidate) error {
	return uploadFileForObjectWithSHA256(rt, ctx, candidate, uploadChecksumForCandidate(candidate.file, candidate.obj))
}

// The SDK rewinds the body before each retry. Sign inside Upload so each
// attempt gets fresh authorization. Embedding preserves multipart capabilities.
type signingPushBackend struct {
	*syservices.DataService
	guid, bucket string
	useScopedKey bool
	metadata     sycommon.FileMetadata
	log          *logs.Gen3Logger
}

func (b signingPushBackend) Logger() sytransfer.TransferLogger { return b.log }

func (b signingPushBackend) ResolveUploadURL(_ context.Context, _, key string, _ sycommon.FileMetadata, _ string) (string, error) {
	return key, nil
}

func (b signingPushBackend) InitMultipartUploadWithMetadata(ctx context.Context, _, key, bucket string, metadata sycommon.FileMetadata) (string, string, error) {
	if b.useScopedKey {
		// A project-scoped path selects the bucket target without looking up a
		// DRS ID. A leading slash also selects this route for bare object keys.
		return b.DataService.InitMultipartUploadWithMetadata(ctx, "", "/"+strings.TrimLeft(key, "/"), bucket, metadata)
	}
	return b.DataService.InitMultipartUploadWithMetadata(ctx, b.guid, key, bucket, metadata)
}

func (b signingPushBackend) Upload(ctx context.Context, key string, body io.Reader, size int64) error {
	target, err := b.DataService.ResolveUploadURL(ctx, b.guid, key, b.metadata, b.bucket)
	if err != nil {
		return fmt.Errorf("resolve upload URL: %w", err)
	}
	return b.DataService.Upload(ctx, target, body, size)
}

func uploadChecksumForCandidate(file lfs.LfsFileInfo, drsObject *drsapi.DrsObject) string {
	want := objectSHA256(drsObject)
	if !file.Placeholder {
		pointerOID := localdrsobject.NormalizeOid(file.Oid)
		if len(pointerOID) == sha256.Size*2 {
			return pointerOID
		}
		return want
	}
	placeholderOID := localdrsobject.NormalizeOid(file.Oid)
	if pointerSHA256 := hash.NormalizeChecksum(file.SHA256); pointerSHA256 != "" && pointerSHA256 != placeholderOID {
		return pointerSHA256
	}
	if want == placeholderOID {
		return ""
	}
	return want
}

func uploadFileForObjectWithSHA256(rt *pushRuntime, ctx context.Context, candidate uploadCandidate, expectedSHA256 string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	drsObject, filePath := candidate.obj, candidate.src
	if drsObject == nil {
		return fmt.Errorf("DRS object is required for upload oid %s", candidate.oid)
	}
	if rt.Backend == nil {
		return fmt.Errorf("upload backend is required")
	}
	if !candidate.file.Placeholder {
		pointerOID := localdrsobject.NormalizeOid(candidate.file.Oid)
		declaredSHA256 := objectSHA256(drsObject)
		if len(pointerOID) == sha256.Size*2 && declaredSHA256 != "" && declaredSHA256 != pointerOID {
			return fmt.Errorf("DRS metadata SHA-256 %s conflicts with tracked payload SHA-256 %s for oid %s", declaredSHA256, pointerOID, candidate.oid)
		}
	}
	snapshotPath, err := verifiedUploadSnapshotPath(rt, candidate, expectedSHA256)
	if err != nil {
		return err
	}
	lockPath, err := verifiedUploadSnapshotLockPath(snapshotPath)
	if err != nil {
		return err
	}
	lockDir := filepath.Dir(lockPath)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return fmt.Errorf("create verified upload staging directory: %w", err)
	}
	if err := os.Chmod(lockDir, 0o700); err != nil {
		return fmt.Errorf("secure verified upload staging directory: %w", err)
	}
	stageLock := flock.New(lockPath)
	locked, err := stageLock.TryLockContext(ctx, 100*time.Millisecond)
	if err != nil {
		_ = stageLock.Close()
		return fmt.Errorf("lock verified upload snapshot: %w", err)
	}
	if !locked {
		_ = stageLock.Close()
		return fmt.Errorf("lock verified upload snapshot: %w", ctx.Err())
	}
	defer func() {
		_ = stageLock.Unlock()
		_ = stageLock.Close()
	}()
	snapshotPath, err = stageVerifiedUploadSource(ctx, filePath, snapshotPath, hash.NormalizeChecksum(expectedSHA256), drsObject.Size)
	if err != nil {
		return err
	}
	log := drslog.RepositoryLogger(rt.Logger).With("oid", candidate.oid, "did", drsObject.Id, "path", candidate.file.Name)
	log.DebugContext(ctx, "using verified upload snapshot", "source", filePath, "snapshot", snapshotPath, "expected_sha256", hash.NormalizeChecksum(expectedSHA256))
	multiPartThreshold := int64(config.DefaultMultipartThresholdMiB * 1024 * 1024)
	if rt.Tuning.MultiPartThreshold > 0 {
		multiPartThreshold = rt.Tuning.MultiPartThreshold
	}
	fileStat, statErr := os.Lstat(snapshotPath)
	if statErr != nil {
		return fmt.Errorf("error stat verified upload snapshot %s: %v", snapshotPath, statErr)
	}
	if !fileStat.Mode().IsRegular() {
		return fmt.Errorf("verified upload snapshot %s is not a regular file", snapshotPath)
	}
	fileSize := fileStat.Size()
	drsSize := drsObject.Size
	if drsSize != fileSize {
		return fmt.Errorf("verified upload source for oid %s has %d bytes, but DRS metadata declares %d", candidate.oid, fileSize, drsSize)
	}

	objectKey := uploadKeyFromObject(drsObject, rt.Scope.Bucket, rt.Scope.StoragePref)
	forceMultipart := fileSize >= multiPartThreshold
	backend := rt.Backend
	if backend == nil {
		return fmt.Errorf("upload backend is required")
	}
	log.InfoContext(ctx, "upload transfer starting", "bytes", fileSize, "multipart", forceMultipart || fileSize >= sycommon.FileSizeLimit)
	metadata := scopedUploadMetadata(rt)
	checkpointID := drsObject.Id
	expectedLocation := ""
	useScopedKey := candidate.unregistered
	if candidate.retarget && (forceMultipart || fileSize >= sycommon.FileSizeLimit) {
		location, method, err := localdrsobject.BuildAccessURL(rt.Scope.Bucket, "", objectKey, "", "")
		if err != nil {
			return fmt.Errorf("resolve new multipart upload target: %w", err)
		}
		if method != "s3" || location != firstAccessURL(drsObject) {
			return fmt.Errorf("multipart upload target for oid %s is outside the configured S3 bucket and key", candidate.oid)
		}
		useScopedKey = true
		expectedLocation = location
	}
	if data, ok := backend.(*syservices.DataService); ok {
		if useScopedKey && (strings.TrimSpace(rt.Scope.Organization) == "" || strings.TrimSpace(rt.Scope.Bucket) == "" || objectKey == "") {
			return fmt.Errorf("upload to a new storage location requires a scoped bucket and object key for %s", candidate.oid)
		}
		if forceMultipart || fileSize >= sycommon.FileSizeLimit {
			pending, err := pendingPushUploadPath(rt, candidate.oid)
			if err != nil {
				return err
			}
			identity := pending + "\x00" + drsObject.Id
			if expectedLocation != "" {
				identity += "\x00target-v2\x00" + expectedLocation
			}
			checkpointID = fmt.Sprintf("git-drs-%x", sha256.Sum256([]byte(identity)))
		}
		backend = signingPushBackend{
			DataService:  data,
			log:          logs.NewGen3Logger(log.With("component", "syfon upload")),
			guid:         drsObject.Id,
			bucket:       rt.Scope.Bucket,
			useScopedKey: useScopedKey,
			metadata:     metadata,
		}
	}
	uploader := engine.GenericUploader{Backend: backend}
	location, err := uploader.UploadWithLocation(ctx, sytransfer.TransferRequest{
		SourcePath:     snapshotPath,
		ObjectKey:      objectKey,
		GUID:           checkpointID,
		Bucket:         rt.Scope.Bucket,
		Metadata:       metadata,
		ForceMultipart: forceMultipart,
	})
	if err != nil {
		return fmt.Errorf("upload error: %w", err)
	}
	if expectedLocation != "" && location != expectedLocation {
		return fmt.Errorf("multipart completion did not confirm the new storage location %s for oid %s", expectedLocation, candidate.oid)
	}
	if err := removeVerifiedUploadSnapshot(rt, candidate, expectedSHA256); err != nil {
		log.WarnContext(ctx, "uploaded payload but could not remove verified upload snapshot", "snapshot", snapshotPath, "error", err)
	}
	return nil
}

func scopedUploadMetadata(rt *pushRuntime) sycommon.FileMetadata {
	organization := strings.TrimSpace(rt.Scope.Organization)
	project := strings.TrimSpace(rt.Scope.Project)
	if organization == "" || project == "" {
		return sycommon.FileMetadata{}
	}
	return sycommon.FileMetadata{
		Authorizations: syaccess.AuthzMapFromScope(organization, project),
	}
}
