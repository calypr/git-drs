package upload

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/calypr/git-drs/pkg/drs/config"
	localdrsobject "github.com/calypr/git-drs/pkg/drs/record"
	gitinventory "github.com/calypr/git-drs/pkg/gitrepo/inventory"

	"github.com/calypr/git-drs/pkg/logger"
	drsapi "github.com/calypr/syfon/apigen/drs"
	syaccess "github.com/calypr/syfon/client/access"
	sycommon "github.com/calypr/syfon/client/common"
	"github.com/calypr/syfon/client/hash"
	"github.com/calypr/syfon/client/logs"
	syservices "github.com/calypr/syfon/client/services"
	sytransfer "github.com/calypr/syfon/client/transfer"
	"github.com/calypr/syfon/client/transfer/engine"
	"github.com/gofrs/flock"
	"golang.org/x/sync/errgroup"
)

type uploadCandidate struct {
	oid          string
	obj          *drsapi.DrsObject
	file         gitinventory.LfsFileInfo
	size         int64
	sources      []string
	unregistered bool
	retarget     bool
	receipt      string
}

func (s *batchSyncSession) identifyUploadCandidates() ([]uploadCandidate, error) {
	candidates := make([]uploadCandidate, 0)
	for _, oid := range s.oids {
		if !s.rt.Tuning.ForceUpload && !s.uploadRequired[oid] {
			continue
		}

		entry := s.filesByOID[oid]
		file := entry.info
		if entry.sizeConflict {
			return nil, fmt.Errorf("aliases for oid %s declare conflicting sizes; refusing to upload or register a payload with ambiguous size", oid)
		}
		obj := s.drsObjByOID[oid]
		size := file.Size
		if obj != nil {
			size = obj.Size
		}
		sources, sourceErr := uploadSourcePaths(s.ctx, s.rt.ObjectsRoot, s.worktreeRoot, oid, size, entry.paths)
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		candidate := uploadCandidate{
			oid: oid, obj: obj, file: file, size: size, sources: sources,
			unregistered: !s.presentInScope[oid],
		}
		canUpload := len(sources) > 0
		if strings.TrimSpace(s.rt.DRSObjectsRoot) != "" && obj != nil {
			expected := uploadChecksumForCandidate(file, obj)
			snapshotPath, err := verifiedUploadSnapshotPath(s.rt, candidate, expected)
			if err != nil {
				return nil, err
			}
			if info, err := os.Lstat(snapshotPath); err == nil {
				canUpload = canUpload || info.Mode().IsRegular()
			} else if !os.IsNotExist(err) {
				return nil, fmt.Errorf("inspect retained upload snapshot %s: %w", snapshotPath, err)
			}
		}
		if !canUpload {
			if sourceErr != nil && !file.IsPointer {
				return nil, fmt.Errorf("failed to resolve upload source for oid %s: %w", oid, sourceErr)
			}
			s.unavailable = append(s.unavailable, fmt.Sprintf("%q (sha256:%s)", file.Name, oid))
			if log := logger.RepositoryLogger(s.rt.Logger); log != nil {
				log.WarnContext(s.ctx, "skipping upload without local payload",
					"stage", "resolve local payload", "oid", oid, "file", file.Name, "source_error", sourceErr)
			}
			continue
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

func hasResolvableAccessMethod(obj *drsapi.DrsObject) bool {
	if obj == nil || obj.AccessMethods == nil || len(*obj.AccessMethods) == 0 {
		return false
	}
	for _, am := range *obj.AccessMethods {
		if strings.TrimSpace(string(am.Type)) == "" || am.AccessUrl == nil {
			continue
		}
		if strings.TrimSpace(am.AccessUrl.Url) != "" {
			return true
		}
	}
	return false
}

func localObjectHasResolvableAccessMethod(objectsRoot, oid string) bool {
	obj, err := localdrsobject.ReadObject(objectsRoot, oid)
	return err == nil && hasResolvableAccessMethod(obj)
}

func (s *batchSyncSession) executeUploadPlan(candidates []uploadCandidate) (retErr error) {
	threshold := s.rt.Tuning.MultiPartThreshold
	if threshold <= 0 {
		threshold = config.DefaultMultipartThresholdMiB * 1024 * 1024
	}
	concurrency := s.rt.Tuning.UploadConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}

	small, large := splitCandidatesByThreshold(candidates, threshold)
	log := logger.RepositoryLogger(s.rt.Logger)
	plan := buildUploadPlanSummary(candidates)
	start := time.Now()
	var completedFiles, completedBytes atomic.Int64
	log.InfoContext(s.ctx, "upload plan prepared", "total", plan.TotalFiles, "bytes", plan.TotalBytes,
		"parallel_small", len(small), "sequential_large", len(large), "concurrency", concurrency, "multipart_threshold_bytes", threshold)
	defer func() {
		fields := []any{"total", plan.TotalFiles, "completed", completedFiles.Load(),
			"remaining", int64(plan.TotalFiles) - completedFiles.Load(), "completed_bytes", completedBytes.Load(), "elapsed", time.Since(start)}
		if retErr != nil {
			log.ErrorContext(s.ctx, "upload plan failed", append(fields, "error", retErr)...)
			return
		}
		log.InfoContext(s.ctx, "upload plan completed", fields...)
	}()
	upload := func(ctx context.Context, c uploadCandidate, multipart bool) error {
		if err := s.uploadCandidate(ctx, c, multipart); err != nil {
			return err
		}
		completedFiles.Add(1)
		completedBytes.Add(c.size)
		return nil
	}
	if s.reporter != nil {
		s.reporter.OnUploadPlan(plan)
	}

	if len(small) > 0 {
		eg, egCtx := errgroup.WithContext(s.ctx)
		queue := make(chan uploadCandidate)
		for i := 0; i < min(concurrency, len(small)); i++ {
			eg.Go(func() error {
				for c := range queue {
					if err := upload(egCtx, c, false); err != nil {
						return err
					}
				}
				return nil
			})
		}
		eg.Go(func() error {
			defer close(queue)
			for _, c := range small {
				select {
				case <-egCtx.Done():
					return egCtx.Err()
				case queue <- c:
				}
			}
			return nil
		})
		if err := eg.Wait(); err != nil {
			return err
		}
	}

	for _, c := range large {
		if err := upload(s.ctx, c, true); err != nil {
			return err
		}
	}
	return nil
}

func (s *batchSyncSession) uploadCandidate(ctx context.Context, c uploadCandidate, multipart bool) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	log := logger.RepositoryLogger(s.rt.Logger).With("path", c.file.Name, "oid", c.oid, "did", c.obj.Id,
		"bytes", c.size, "multipart", multipart || c.size >= sycommon.FileSizeLimit)
	start := time.Now()
	var mu sync.Mutex
	var nextProgressLog time.Time
	var bytesProcessed int64
	log.InfoContext(ctx, "upload started")
	defer func() {
		if retErr != nil {
			mu.Lock()
			processed := bytesProcessed
			mu.Unlock()
			log.WarnContext(ctx, "upload failed", "bytes_processed", processed, "elapsed", time.Since(start), "error", retErr)
			return
		}
		log.InfoContext(ctx, "upload completed", "elapsed", time.Since(start))
	}()
	if err := markPendingPushUpload(s.rt, c.oid); err != nil {
		return fmt.Errorf("record pending upload for oid %s: %w", c.oid, err)
	}
	s.reportUploadStarted(c)
	uploadCtx := s.progressContextForCandidate(ctx, c, func(ev sycommon.ProgressEvent) {
		mu.Lock()
		defer mu.Unlock()
		bytesProcessed = max(bytesProcessed, ev.BytesSoFar)
		if now := time.Now(); bytesProcessed > 0 && !now.Before(nextProgressLog) {
			log.InfoContext(ctx, "upload progress", "bytes_processed", bytesProcessed, "elapsed", now.Sub(start))
			nextProgressLog = now.Add(30 * time.Second)
		}
	})
	uploadCtx = logger.WithHTTPLogAttrs(uploadCtx, "path", c.file.Name, "did", c.obj.Id)
	if err := uploadFileForCandidate(s.rt, uploadCtx, c); err != nil {
		return fmt.Errorf("upload %s (oid %s): %w", c.file.Name, c.oid, err)
	}
	if c.receipt != "" {
		if err := writePushMarker(c.receipt); err != nil {
			return fmt.Errorf("record upload receipt for oid %s: %w", c.oid, err)
		}
	}
	if err := clearPendingPushUpload(s.rt, c.oid); err != nil {
		return fmt.Errorf("clear pending upload for oid %s: %w", c.oid, err)
	}
	s.reportUploadCompleted(c)
	return nil
}

func buildUploadPlanSummary(candidates []uploadCandidate) UploadPlanSummary {
	files := make([]UploadPlanFile, 0, len(candidates))
	var totalBytes int64
	for _, c := range candidates {
		files = append(files, UploadPlanFile{
			OID:   c.oid,
			Path:  c.file.Name,
			Bytes: c.size,
		})
		totalBytes += c.size
	}
	return UploadPlanSummary{
		Files:      files,
		TotalFiles: len(files),
		TotalBytes: totalBytes,
	}
}

func (s *batchSyncSession) progressContextForCandidate(ctx context.Context, c uploadCandidate, logProgress func(sycommon.ProgressEvent)) context.Context {
	ctx = sycommon.WithOid(ctx, c.oid)
	return sycommon.WithProgress(ctx, func(ev sycommon.ProgressEvent) error {
		if ev.Event != "progress" {
			return nil
		}
		logProgress(ev)
		if s.reporter != nil {
			s.reporter.OnUploadProgress(UploadProgressEvent{
				OID:            c.oid,
				Path:           c.file.Name,
				BytesSoFar:     ev.BytesSoFar,
				BytesSinceLast: ev.BytesSinceLast,
				TotalBytes:     c.size,
				Phase:          UploadProgressUploading,
			})
		}
		return nil
	})
}

func (s *batchSyncSession) reportUploadStarted(c uploadCandidate) {
	if s.reporter == nil {
		return
	}
	s.reporter.OnUploadProgress(UploadProgressEvent{
		OID:        c.oid,
		Path:       c.file.Name,
		BytesSoFar: 0,
		TotalBytes: c.size,
		Phase:      UploadProgressUploading,
	})
}

func (s *batchSyncSession) reportUploadCompleted(c uploadCandidate) {
	if s.reporter == nil {
		return
	}
	s.reporter.OnUploadProgress(UploadProgressEvent{
		OID:        c.oid,
		Path:       c.file.Name,
		BytesSoFar: c.size,
		TotalBytes: c.size,
		Phase:      UploadProgressCompleted,
	})
}

func splitCandidatesByThreshold(candidates []uploadCandidate, threshold int64) (small, large []uploadCandidate) {
	for _, c := range candidates {
		if threshold > 0 && c.size >= threshold {
			large = append(large, c)
			continue
		}
		small = append(small, c)
	}
	return small, large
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

// uploadSourcePaths filters candidates by metadata. The staging copy checks
// their content before any transfer starts.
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

func uploadChecksumForCandidate(file gitinventory.LfsFileInfo, drsObject *drsapi.DrsObject) string {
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
	drsObject := candidate.obj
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
	if err := stageVerifiedUploadSource(ctx, candidate.sources, snapshotPath, hash.NormalizeChecksum(expectedSHA256), drsObject.Size); err != nil {
		return err
	}
	log := logger.RepositoryLogger(rt.Logger).With("oid", candidate.oid, "did", drsObject.Id, "path", candidate.file.Name)
	log.DebugContext(ctx, "using verified upload snapshot", "sources", candidate.sources, "snapshot", snapshotPath, "expected_sha256", hash.NormalizeChecksum(expectedSHA256))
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
