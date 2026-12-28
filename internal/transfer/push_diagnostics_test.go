package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/calypr/git-drs/internal/drslog"
	"github.com/calypr/git-drs/internal/lfs"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

func TestResolvePointerSourceReturnsWorktreeValidationError(t *testing.T) {
	sum := sha256.Sum256(nil)
	oid := hex.EncodeToString(sum[:])
	root := t.TempDir()
	blockedParent := filepath.Join(root, "blocked-parent")
	if err := os.WriteFile(blockedParent, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	worktreePath := filepath.Join(blockedParent, "payload.bin")

	path, available, err := resolveUploadSourcePathAt(context.Background(), filepath.Join(root, "lfs", "objects"), oid, worktreePath, true)
	if available || path != "" {
		t.Fatalf("source = %q, available=%v; want unavailable", path, available)
	}
	if err == nil || !strings.Contains(err.Error(), worktreePath) || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("source error = %v; want actual worktree path I/O error", err)
	}
	if !strings.Contains(err.Error(), oid) {
		t.Fatalf("source error omitted oid %s: %v", oid, err)
	}
}

func TestResolveNonPointerSourceStillPrefersCachedPayload(t *testing.T) {
	const payload = "cached payload"
	sum := sha256.Sum256([]byte(payload))
	oid := hex.EncodeToString(sum[:])
	objectsRoot := filepath.Join(t.TempDir(), "lfs", "objects")
	cachePath, err := lfs.ObjectPath(objectsRoot, oid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}

	got, available, err := resolveUploadSourcePathAt(context.Background(), objectsRoot, oid, filepath.Join(t.TempDir(), "missing-worktree-file"), false)
	if err != nil || !available || got != cachePath {
		t.Fatalf("source=%q available=%v err=%v; want cached source %q", got, available, err, cachePath)
	}
}

func TestUnavailablePointerIsLoggedAndRemainsRetryable(t *testing.T) {
	sum := sha256.Sum256(nil)
	oid := hex.EncodeToString(sum[:])
	root := t.TempDir()
	blockedParent := filepath.Join(root, "blocked-parent")
	if err := os.WriteFile(blockedParent, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	worktreePath := filepath.Join(blockedParent, "payload.bin")
	logPath := filepath.Join(root, "git-drs.log")
	logger, err := drslog.NewLogger(logPath, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drslog.Close() })

	session := &batchSyncSession{
		ctx: context.Background(),
		rt: &pushRuntime{
			Logger:         logger,
			ObjectsRoot:    filepath.Join(root, "lfs", "objects"),
			DRSObjectsRoot: filepath.Join(root, "drs", "objects"),
		},
		oids: []string{oid},
		filesByOID: map[string]lfs.LfsFileInfo{
			oid: {Name: worktreePath, Oid: oid, Size: 12, IsPointer: true},
		},
		drsObjByOID:    map[string]*drsapi.DrsObject{oid: {Id: "did:example:payload"}},
		existingByHash: map[string][]drsapi.DrsObject{},
		presentInScope: map[string]bool{},
		uploadRequired: map[string]bool{oid: true},
	}

	candidates, err := session.identifyUploadCandidates()
	if err != nil {
		t.Fatalf("identify upload candidates: %v", err)
	}
	if len(candidates) != 0 || session.skippedUnavailable != 1 {
		t.Fatalf("candidates=%d skipped=%d; want no upload and one retryable skip", len(candidates), session.skippedUnavailable)
	}
	content, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(content)
	for _, want := range []string{"skipping upload without local payload", "stage=\"resolve local payload\"", "oid=" + oid, "file=" + worktreePath, "not a directory"} {
		if !strings.Contains(log, want) {
			t.Errorf("payload diagnostic missing %q in:\n%s", want, log)
		}
	}
}

func TestMetadataRegistrationSkipLogsUnavailablePointer(t *testing.T) {
	sum := sha256.Sum256(nil)
	oid := hex.EncodeToString(sum[:])
	root := t.TempDir()
	blockedParent := filepath.Join(root, "blocked-parent")
	if err := os.WriteFile(blockedParent, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	worktreePath := filepath.Join(blockedParent, "payload.bin")
	logPath := filepath.Join(root, "git-drs.log")
	logger, err := drslog.NewLogger(logPath, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drslog.Close() })

	session := &batchSyncSession{
		ctx: context.Background(),
		rt: &pushRuntime{
			Logger:         logger,
			ObjectsRoot:    filepath.Join(root, "lfs", "objects"),
			DRSObjectsRoot: filepath.Join(root, "drs", "objects"),
		},
		oids: []string{oid},
		filesByOID: map[string]lfs.LfsFileInfo{
			oid: {Name: worktreePath, Oid: oid, Size: 12, IsPointer: true},
		},
		drsObjByOID:    map[string]*drsapi.DrsObject{},
		existingByHash: map[string][]drsapi.DrsObject{},
		presentInScope: map[string]bool{},
		uploadRequired: map[string]bool{},
	}

	if err := session.ensureMetadataRegistered(); err != nil {
		t.Fatalf("ensure metadata registered: %v", err)
	}
	if session.skippedUnavailable != 1 {
		t.Fatalf("unavailable payloads skipped = %d, want 1", session.skippedUnavailable)
	}
	content, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(content)
	for _, want := range []string{"skipping metadata registration without local payload", "oid=" + oid, "file=" + worktreePath, "not a directory"} {
		if !strings.Contains(log, want) {
			t.Errorf("metadata diagnostic missing %q in:\n%s", want, log)
		}
	}
}
