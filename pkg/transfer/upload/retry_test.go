package upload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"

	drsapi "github.com/calypr/syfon/apigen/drs"
	syclient "github.com/calypr/syfon/client"
	sycommon "github.com/calypr/syfon/client/common"
	sytransfer "github.com/calypr/syfon/client/transfer"
)

type pushRetryRoundTripFunc func(*http.Request) (*http.Response, error)

func (f pushRetryRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type failFirstResolveUploadBackend struct {
	uploadMetadataBackend
	resolveAttempts int
	uploads         int
}

func (b *failFirstResolveUploadBackend) ResolveUploadURL(_ context.Context, _, _ string, _ sycommon.FileMetadata, _ string) (string, error) {
	b.resolveAttempts++
	if b.resolveAttempts == 1 {
		return "", errors.New("simulated upload URL resolution failure")
	}
	return "https://upload.example/single", nil
}

func (b *failFirstResolveUploadBackend) Upload(ctx context.Context, target string, body io.Reader, size int64) error {
	b.uploads++
	return b.uploadMetadataBackend.Upload(ctx, target, body, size)
}

type receiptBarrierBackend struct {
	uploadMetadataBackend
	started chan struct{}
	release chan struct{}
}

func (*receiptBarrierBackend) ResolveUploadURL(context.Context, string, string, sycommon.FileMetadata, string) (string, error) {
	return "https://upload.example/single", nil
}

func (b *receiptBarrierBackend) Upload(ctx context.Context, _ string, body io.Reader, _ int64) error {
	if _, err := io.Copy(io.Discard, body); err != nil {
		return err
	}
	b.started <- struct{}{}
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestConcurrentSuccessfulUploadsBothPublishReceipt(t *testing.T) {
	const payload = "receipt race"
	root := t.TempDir()
	source := writeUploadTestFile(t, payload)
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	file := lfs.LfsFileInfo{Oid: oid, Name: source, Size: int64(len(payload))}
	backend := &receiptBarrierBackend{started: make(chan struct{}, 2), release: make(chan struct{})}
	rt := &pushRuntime{
		Backend:        backend,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		DRSObjectsRoot: filepath.Join(root, "drs", "objects"),
		Scope:          pushScope{Organization: "org", Project: "project", Bucket: "bucket"},
	}
	obj, err := scopedDRSObjectForPush(rt, oid, source, file.Size, nil)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := uploadedPushReceiptPath(rt, oid, file, obj)
	if err != nil {
		t.Fatal(err)
	}
	candidate := uploadCandidate{oid: oid, obj: obj, file: file, size: file.Size, sources: []string{source}, receipt: receipt}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	results := make(chan error, 2)
	for range 2 {
		go func() {
			session := &batchSyncSession{ctx: ctx, rt: rt}
			results <- session.uploadCandidate(ctx, candidate, false, nil)
		}()
	}
	select {
	case <-backend.started:
	case err := <-results:
		t.Fatalf("upload stopped before the barrier: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first upload did not reach the barrier")
	}
	close(backend.release)
	for range 2 {
		select {
		case err := <-results:
			if err != nil {
				t.Errorf("successful upload failed to publish its receipt: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent upload did not finish after release")
		}
	}
	if _, err := os.Stat(receipt); err != nil {
		t.Fatalf("uploaded receipt missing: %v", err)
	}
	if pending, err := hasPendingPushUpload(rt, oid); pending || err != nil {
		t.Fatalf("pending marker after success = %t, %v", pending, err)
	}
}

func TestMetadataRegistrationResumesAfterSuccessfulUpload(t *testing.T) {
	const payload = "cached-payload"
	sum := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(sum[:])
	root := t.TempDir()
	objectsRoot := filepath.Join(root, "lfs", "objects")
	cachePath, err := cache.ObjectPath(objectsRoot, oid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}

	registrationCalls := 0
	backend := &failFirstResolveUploadBackend{}
	apiClient, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{
		Transport: pushRetryRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			var status int
			var body string
			switch req.URL.Path {
			case "/index/bulk/sha256/missing":
				status = http.StatusOK
				body = `{"checked":1,"missing_sha256":["` + oid + `"]}`
			case "/index/bulk/hashes":
				status = http.StatusOK
				body = `{"results":{"` + oid + `":[]}}`
			case "/index/bulk":
				if backend.uploads != 1 {
					return nil, fmt.Errorf("metadata registration started with %d completed uploads", backend.uploads)
				}
				registrationCalls++
				status = http.StatusCreated
				requestBody, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				body = string(requestBody)
				if registrationCalls == 1 {
					status = http.StatusServiceUnavailable
					body = `{"detail":"registration unavailable"}`
				}
			default:
				return nil, fmt.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	newSession := func() *batchSyncSession {
		return &batchSyncSession{
			ctx: context.Background(),
			rt: &pushRuntime{
				API:            &drs.Connection{Client: apiClient, Endpoint: "http://example.test", Organization: "org", ProjectId: "project"},
				Backend:        backend,
				Logger:         slog.New(slog.NewTextHandler(&log, nil)),
				Scope:          pushScope{Organization: "org", Project: "project"},
				Tuning:         Tuning{MultiPartThreshold: 1024, UploadConcurrency: 1},
				ObjectsRoot:    objectsRoot,
				DRSObjectsRoot: filepath.Join(root, "drs", "objects"),
			},
			oids:           []string{oid},
			filesByOID:     map[string]pushFile{oid: {info: lfs.LfsFileInfo{Oid: oid, Name: "data/payload.bin", Size: int64(len(payload)), IsPointer: true}, paths: []string{"data/payload.bin"}}},
			drsObjByOID:    make(map[string]*drsapi.DrsObject),
			existingByHash: make(map[string][]drsapi.DrsObject),
			presentInScope: make(map[string]bool),
			uploadRequired: make(map[string]bool),
		}
	}

	syncBatch := func(session *batchSyncSession) error {
		return session.syncObjects([]string{oid}, nil)
	}
	first := newSession()
	if err := syncBatch(first); err == nil || !strings.Contains(err.Error(), "simulated upload URL resolution failure") {
		t.Fatalf("first upload error = %v, want upload URL resolution failure", err)
	}
	if registrationCalls != 0 {
		t.Fatal("failed upload registered metadata")
	}
	markerPath, err := pendingPushUploadPath(first.rt, oid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("failed upload removed pending marker: %v", err)
	}

	if err := syncBatch(newSession()); err == nil || !strings.Contains(err.Error(), "bulk register failed") {
		t.Fatalf("metadata error = %v, want registration failure", err)
	}
	if err := os.Remove(cachePath); err != nil {
		t.Fatal(err)
	}
	if err := syncBatch(newSession()); err != nil {
		t.Fatalf("metadata retry failed: %v", err)
	}
	if registrationCalls != 2 {
		t.Fatalf("metadata registration calls = %d, want 2", registrationCalls)
	}
	if backend.uploads != 1 {
		t.Fatalf("successful retry uploads = %d, want 1", backend.uploads)
	}
	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("successful retry left pending marker, stat error = %v", err)
	}
	for _, want := range []string{
		`msg="upload started"`, `path=data/payload.bin`, "oid=" + oid,
		`msg="upload transfer starting"`,
		`msg="upload failed"`, "simulated upload URL resolution failure", "bytes_processed=0",
		`msg="upload plan failed" total=1 completed=0 remaining=1 completed_bytes=0`,
		`msg="upload progress"`, "bytes_processed=14", `msg="upload completed"`,
		`msg="upload plan completed" total=1 completed=1 remaining=0 completed_bytes=14`,
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("missing default log entry %q in:\n%s", want, log.String())
		}
	}
}

func TestUploadPlanStopsQueuedFilesAfterFirstFailure(t *testing.T) {
	root := t.TempDir()
	backend := &failFirstResolveUploadBackend{}
	session := &batchSyncSession{
		ctx: t.Context(),
		rt: &pushRuntime{
			Backend: backend, Logger: slog.Default(), DRSObjectsRoot: filepath.Join(root, "objects"),
			Tuning: Tuning{MultiPartThreshold: 1024, UploadConcurrency: 1},
		},
	}
	var candidates []uploadCandidate
	for _, payload := range []string{"first", "queued", "last"} {
		oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
		src := filepath.Join(root, payload)
		if err := os.WriteFile(src, []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
		obj := &drsapi.DrsObject{Id: oid, Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha-256", Checksum: oid}}}
		candidates = append(candidates, uploadCandidate{oid: oid, obj: obj, sources: []string{src}, size: obj.Size, file: lfs.LfsFileInfo{Name: payload, Oid: oid}})
	}
	err := session.executeUploadPlan(candidates)
	if err == nil || !strings.Contains(err.Error(), "upload first") || !strings.Contains(err.Error(), "simulated upload URL resolution failure") {
		t.Fatalf("push error = %v, want the original failure for the first file", err)
	}
	if backend.resolveAttempts != 1 {
		t.Fatalf("upload attempts = %d, want one", backend.resolveAttempts)
	}
	for _, c := range candidates[1:] {
		if pending, err := hasPendingPushUpload(session.rt, c.oid); err != nil || pending {
			t.Fatalf("queued file %s was started: pending=%v, err=%v", c.file.Name, pending, err)
		}
	}
}

type capturePushUploadBackend struct {
	uploadMetadataBackend
	resolveCalls int
	uploaded     []byte
}

func (b *capturePushUploadBackend) ResolveUploadURL(context.Context, string, string, sycommon.FileMetadata, string) (string, error) {
	b.resolveCalls++
	return "https://upload.example/single", nil
}

func (b *capturePushUploadBackend) Upload(_ context.Context, _ string, body io.Reader, _ int64) error {
	var err error
	b.uploaded, err = io.ReadAll(body)
	return err
}

type editSourceAfterSnapshotBackend struct {
	capturePushUploadBackend
	sourcePath string
}

func (b *editSourceAfterSnapshotBackend) ResolveUploadURL(ctx context.Context, guid, key string, metadata sycommon.FileMetadata, bucket string) (string, error) {
	if err := os.WriteFile(b.sourcePath, []byte("edited after checksum"), 0o600); err != nil {
		return "", err
	}
	return b.capturePushUploadBackend.ResolveUploadURL(ctx, guid, key, metadata, bucket)
}

type markerClearFailureBackend struct {
	capturePushUploadBackend
	markerPath string
}

func (b *markerClearFailureBackend) Upload(_ context.Context, _ string, body io.Reader, _ int64) error {
	var err error
	b.uploaded, err = io.ReadAll(body)
	if err != nil {
		return err
	}
	if err := os.Remove(b.markerPath); err != nil {
		return err
	}
	if err := os.Mkdir(b.markerPath, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(b.markerPath, "pending"), []byte("pending\n"), 0o600)
}

var _ sytransfer.MultipartBackend = (*capturePushUploadBackend)(nil)

func TestUploadFileForObjectRejectsCorruptCachedPayload(t *testing.T) {
	const expected = "good-payload"
	const corrupted = "evil-payload"
	sum := sha256.Sum256([]byte(expected))
	oid := hex.EncodeToString(sum[:])
	root := t.TempDir()
	objectsRoot := filepath.Join(root, "lfs", "objects")
	cachePath, err := cache.ObjectPath(objectsRoot, oid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte(corrupted), 0o600); err != nil {
		t.Fatal(err)
	}
	worktreePath := filepath.Join(root, "data.bin")
	if err := os.WriteFile(worktreePath, []byte(expected), 0o600); err != nil {
		t.Fatal(err)
	}

	sources, err := uploadSourcePaths(t.Context(), objectsRoot, root, oid, int64(len(expected)), []string{worktreePath})
	if err != nil || len(sources) != 2 || sources[0] != cachePath || sources[1] != worktreePath {
		t.Fatalf("push sources = %q, err=%v; want cached candidate followed by hydrated alias %q", sources, err, worktreePath)
	}
	backend := &capturePushUploadBackend{}
	obj := &drsapi.DrsObject{Id: "did:example:payload", Size: int64(len(expected)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}}
	err = uploadFileForCandidate(&pushRuntime{
		Backend:        backend,
		Logger:         slog.Default(),
		DRSObjectsRoot: filepath.Join(root, "drs", "objects"),
		Tuning:         Tuning{MultiPartThreshold: 1 << 20},
	}, context.Background(), uploadCandidate{oid: oid, file: lfs.LfsFileInfo{Oid: oid}, obj: obj, sources: sources})
	if err != nil {
		t.Fatalf("uploadFileForCandidate: %v", err)
	}
	if backend.resolveCalls != 1 || string(backend.uploaded) != expected {
		t.Fatalf("uploaded alias bytes = %q, resolve calls=%d; want verified payload", backend.uploaded, backend.resolveCalls)
	}
}

func TestUploadKeepsVerifiedSnapshotUntilReceiptIsSaved(t *testing.T) {
	const payload = "verified upload bytes"
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	source := writeUploadTestFile(t, payload)
	backend := &capturePushUploadBackend{}
	rt := &pushRuntime{
		Backend:        backend,
		Logger:         slog.Default(),
		DRSObjectsRoot: filepath.Join(t.TempDir(), "drs", "objects"),
		Scope:          pushScope{Organization: "org", Project: "project", Bucket: "bucket"},
	}
	candidate := uploadCandidate{
		oid: oid, size: int64(len(payload)), sources: []string{source},
		file: lfs.LfsFileInfo{Oid: oid, Name: source, Size: int64(len(payload))},
		obj:  &drsapi.DrsObject{Id: "receipt-test", Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}},
	}
	var err error
	candidate.receipt, err = uploadedPushReceiptPath(rt, oid, candidate.file, candidate.obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(candidate.receipt, 0o700); err != nil {
		t.Fatal(err)
	}
	snapshot, err := verifiedUploadSnapshotPath(rt, candidate, oid)
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadFileForCandidate(rt, t.Context(), candidate); err == nil || !strings.Contains(err.Error(), "record upload receipt") {
		t.Fatalf("upload error = %v, want receipt failure", err)
	}
	if string(backend.uploaded) != payload {
		t.Fatalf("uploaded bytes = %q, want %q", backend.uploaded, payload)
	}
	if data, err := os.ReadFile(snapshot); err != nil || string(data) != payload {
		t.Fatalf("retained snapshot = %q, %v", data, err)
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(candidate.receipt); err != nil {
		t.Fatal(err)
	}
	if err := uploadFileForCandidate(rt, t.Context(), candidate); err != nil {
		t.Fatalf("retry from retained snapshot: %v", err)
	}
	if _, err := os.Stat(candidate.receipt); err != nil {
		t.Fatalf("receipt was not saved: %v", err)
	}
	if _, err := os.Stat(snapshot); !os.IsNotExist(err) {
		t.Fatalf("snapshot after durable receipt: %v", err)
	}
}

func TestUploadUsesVerifiedSnapshotWhenSourceChangesBeforeSDKRead(t *testing.T) {
	const payload = "original verified payload"
	sum := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(sum[:])
	root := t.TempDir()
	source := writeUploadTestFile(t, payload)
	backend := &editSourceAfterSnapshotBackend{sourcePath: source}
	obj := &drsapi.DrsObject{Id: "did:example:payload", Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}}
	rt := &pushRuntime{
		Backend:        backend,
		Logger:         slog.Default(),
		DRSObjectsRoot: filepath.Join(root, "drs", "objects"),
		Tuning:         Tuning{MultiPartThreshold: 1 << 20},
	}
	if err := uploadFileForCandidate(rt, context.Background(), uploadCandidate{oid: oid, file: lfs.LfsFileInfo{Oid: oid}, obj: obj, sources: []string{source}}); err != nil {
		t.Fatalf("uploadFileForCandidate: %v", err)
	}
	if string(backend.uploaded) != payload {
		t.Fatalf("uploaded bytes = %q, want original verified payload %q", backend.uploaded, payload)
	}
	current, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if string(current) != "edited after checksum" {
		t.Fatalf("source bytes = %q, want backend mutation", current)
	}
}

func TestUploadRejectsDeclaredSizeMismatchBeforeBackend(t *testing.T) {
	const payload = "actual payload"
	sum := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(sum[:])
	root := t.TempDir()
	source := writeUploadTestFile(t, payload)
	backend := &capturePushUploadBackend{}
	obj := &drsapi.DrsObject{Id: "did:example:payload", Size: int64(len(payload) + 1), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}}
	err := uploadFileForCandidate(&pushRuntime{
		Backend:        backend,
		Logger:         slog.Default(),
		DRSObjectsRoot: filepath.Join(root, "drs", "objects"),
		Tuning:         Tuning{MultiPartThreshold: 1 << 20},
	}, context.Background(), uploadCandidate{oid: oid, file: lfs.LfsFileInfo{Oid: oid}, obj: obj, sources: []string{source}})
	if err == nil || !strings.Contains(err.Error(), "declares") {
		t.Fatalf("uploadFileForCandidate error = %v, want declared-size mismatch", err)
	}
	if backend.resolveCalls != 0 || len(backend.uploaded) != 0 {
		t.Fatalf("backend received mismatched source: resolve calls=%d uploaded=%q", backend.resolveCalls, backend.uploaded)
	}
}

func TestUploadCandidateDoesNotHashPlaceholderOIDAsPayload(t *testing.T) {
	const payload = "placeholder-payload"
	placeholderOID := strings.Repeat("a", 64)
	objectsRoot := filepath.Join(t.TempDir(), "lfs", "objects")
	cachePath, err := cache.ObjectPath(objectsRoot, placeholderOID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}

	backend := &capturePushUploadBackend{}
	candidate := uploadCandidate{
		oid: placeholderOID,
		obj: &drsapi.DrsObject{
			Id:        "did:example:placeholder",
			Size:      int64(len(payload)),
			Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: placeholderOID}},
		},
		file:    lfs.LfsFileInfo{Oid: placeholderOID, IsPointer: true, Placeholder: true},
		sources: []string{cachePath},
	}
	if err := uploadFileForCandidate(&pushRuntime{
		Backend:        backend,
		Logger:         slog.Default(),
		DRSObjectsRoot: filepath.Join(t.TempDir(), "drs", "objects"),
		Tuning:         Tuning{MultiPartThreshold: 1 << 20},
	}, context.Background(), candidate); err != nil {
		t.Fatalf("uploadFileForCandidate rejected a placeholder OID: %v", err)
	}
	if string(backend.uploaded) != payload {
		t.Fatalf("uploaded bytes = %q, want %q", backend.uploaded, payload)
	}
}

func TestUploadPlanDoesNotStartWhenPendingMarkerCannotBeWritten(t *testing.T) {
	const payload = "valid-payload"
	sum := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(sum[:])
	root := t.TempDir()
	objectsRoot := filepath.Join(root, "lfs", "objects")
	source := writeUploadTestFile(t, payload)
	blockedRoot := filepath.Join(root, "blocked")
	if err := os.WriteFile(blockedRoot, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := &capturePushUploadBackend{}
	rt := &pushRuntime{
		Backend:        backend,
		Logger:         slog.Default(),
		Tuning:         Tuning{MultiPartThreshold: 1 << 20, UploadConcurrency: 1},
		ObjectsRoot:    objectsRoot,
		DRSObjectsRoot: filepath.Join(blockedRoot, "objects"),
	}
	candidate := uploadCandidate{
		oid:     oid,
		obj:     &drsapi.DrsObject{Id: "did:example:payload", Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}},
		file:    lfs.LfsFileInfo{Oid: oid, Name: "data/payload.bin", IsPointer: true},
		sources: []string{source},
	}

	err := (&batchSyncSession{ctx: context.Background(), rt: rt}).executeUploadPlan([]uploadCandidate{candidate})
	if err == nil || !strings.Contains(err.Error(), "record pending upload") {
		t.Fatalf("executeUploadPlan error = %v, want pending marker write error", err)
	}
	if backend.resolveCalls != 0 || len(backend.uploaded) != 0 {
		t.Fatalf("upload began without durable retry state: resolve calls=%d, uploaded=%q", backend.resolveCalls, backend.uploaded)
	}
}

func TestUploadPlanReturnsErrorWhenPendingMarkerCannotBeCleared(t *testing.T) {
	const payload = "valid-payload"
	sum := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(sum[:])
	root := t.TempDir()
	objectsRoot := filepath.Join(root, "lfs", "objects")
	source := writeUploadTestFile(t, payload)
	rt := &pushRuntime{
		API:            &drs.Connection{Endpoint: "http://example.test"},
		Logger:         slog.Default(),
		Tuning:         Tuning{MultiPartThreshold: 1 << 20, UploadConcurrency: 1},
		ObjectsRoot:    objectsRoot,
		DRSObjectsRoot: filepath.Join(root, "drs", "objects"),
	}
	markerPath, err := pendingPushUploadPath(rt, oid)
	if err != nil {
		t.Fatal(err)
	}
	backend := &markerClearFailureBackend{markerPath: markerPath}
	rt.Backend = backend
	candidate := uploadCandidate{
		oid:     oid,
		obj:     &drsapi.DrsObject{Id: "did:example:payload", Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}},
		file:    lfs.LfsFileInfo{Oid: oid, Name: "data/payload.bin", IsPointer: true},
		sources: []string{source},
	}

	err = (&batchSyncSession{ctx: context.Background(), rt: rt}).executeUploadPlan([]uploadCandidate{candidate})
	if err == nil || !strings.Contains(err.Error(), "clear pending upload") {
		t.Fatalf("executeUploadPlan error = %v, want pending marker removal error", err)
	}
	if string(backend.uploaded) != payload {
		t.Fatalf("uploaded bytes = %q, want %q", backend.uploaded, payload)
	}
	if st, statErr := os.Stat(markerPath); statErr != nil || !st.IsDir() {
		t.Fatalf("pending marker was lost after clear error: stat=%v err=%v", st, statErr)
	}
}
