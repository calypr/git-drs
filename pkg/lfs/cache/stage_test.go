package cache

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPublishRejectsWrongChecksumAndKeepsExistingPayload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	want := []byte("payload")
	checksum := fmt.Sprintf("%x", sha256.Sum256(want))
	object := Object{OID: checksum, Size: int64(len(want)), SHA256: checksum}
	if err := os.WriteFile(path, want, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(StagePath(path), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := object.Publish(t.Context(), path, nil); err == nil {
		t.Fatal("published corrupt staged payload")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(want) {
		t.Fatalf("existing cached payload = %q, %v", got, err)
	}
	if _, err := os.Stat(StagePath(path)); !os.IsNotExist(err) {
		t.Fatalf("corrupt stage remains after verification: %v", err)
	}
}

func TestPrepareDownloadKeepsLegacyTerraPartial(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path+terraPartialSuffix, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	object := Object{OID: "drs://example.invalid/object", Size: 100}
	if err := object.PrepareDownload(path); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(StagePath(path) + terraPartialSuffix); err != nil || string(got) != "partial" {
		t.Fatalf("legacy partial = %q, %v", got, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("partial bytes are exposed as a completed cache object: %v", err)
	}
}

func TestInspectAndRecoverRespectsActiveDownload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	stage := StagePath(path)
	payload := []byte("payload")
	checksum := fmt.Sprintf("%x", sha256.Sum256(payload))
	object := Object{OID: checksum, Size: int64(len(payload)), SHA256: checksum}
	if err := os.WriteFile(stage, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := LockDownload(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = lock.Close()
	})
	state, err := object.InspectAndRecover(t.Context(), path)
	if err != nil || state.Complete {
		t.Fatalf("recover while stage is locked = %+v, %v", state, err)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatalf("active stage was moved: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	state, err = object.InspectAndRecover(t.Context(), path)
	if err != nil || !state.Complete {
		t.Fatalf("recover after lock release = %+v, %v", state, err)
	}
}

func TestInspectAndRecoverLockedRechecksModifiedCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	payload := []byte("correct")
	checksum := fmt.Sprintf("%x", sha256.Sum256(payload))
	object := Object{OID: checksum, Size: int64(len(payload)), SHA256: checksum}
	if err := os.WriteFile(path, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	mtime := time.Unix(1700000000, 0)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	previous, err := object.Inspect(t.Context(), path)
	if err != nil || previous.Complete {
		t.Fatalf("inspect corrupt cache = %+v, %v", previous, err)
	}
	lock, err := LockDownload(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if state, err := object.InspectAndRecoverLocked(t.Context(), path, previous); err != nil || state.Complete {
		t.Fatalf("unchanged corrupt cache = %+v, %v", state, err)
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if state, err := object.InspectAndRecoverLocked(t.Context(), path, previous); err != nil || !state.Complete {
		t.Fatalf("rewritten cache = %+v, %v", state, err)
	}
}
