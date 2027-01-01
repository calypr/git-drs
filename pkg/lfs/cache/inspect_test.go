package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestCachedObjectChangedDetectsReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	state, err := (Object{Size: 3}).Inspect(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := state.Changed(path)
	if err != nil || changed {
		t.Fatalf("unchanged cache reported changed=%t, err=%v", changed, err)
	}
	replacement := filepath.Join(filepath.Dir(path), "replacement")
	if err := os.WriteFile(replacement, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	changed, err = state.Changed(path)
	if err != nil || !changed {
		t.Fatalf("replaced cache reported changed=%t, err=%v", changed, err)
	}
}

func TestCachedVerificationSkipsUnchangedFileAndRejectsModification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	content := []byte("verified content")
	digest := sha256.Sum256(content)
	file := Object{OID: hex.EncodeToString(digest[:]), Size: int64(len(content)), SHA256: hex.EncodeToString(digest[:])}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	modified := time.Unix(1700000000, 0)
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	state, err := file.Inspect(t.Context(), path)
	if err != nil || !state.Complete {
		t.Fatalf("first verification = %+v, %v", state, err)
	}
	if !file.hasVerification(path, state.Info) {
		t.Fatal("verified cache marker was not recorded")
	}
	if err := os.WriteFile(path, []byte("corrupt content!"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(state.Info.ModTime()) || !os.SameFile(info, state.Info) || info.Size() != state.Info.Size() {
		t.Fatal("rewrite did not preserve the original receipt's file identity")
	}
	if file.hasVerification(path, info) || state.MatchesVerifiedFile(info, file.SHA256) {
		t.Fatal("modified cache retained its verification")
	}
	state, err = file.Inspect(t.Context(), path)
	if err != nil || state.Complete {
		t.Fatalf("modified cache accepted: state=%+v err=%v", state, err)
	}
}

func TestIncompletePreallocatedDownloadIsNotVerifiedAsCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	content := []byte("verified content")
	digest := sha256.Sum256(content)
	file := Object{OID: hex.EncodeToString(digest[:]), Size: int64(len(content)), SHA256: hex.EncodeToString(digest[:])}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if state, err := file.Inspect(t.Context(), path); err != nil || !state.Complete {
		t.Fatalf("initial cache verification = %+v, %v", state, err)
	}
	checkpoint := `{"identity":"sha256:` + file.OID + `","size":` + strconv.FormatInt(file.Size, 10) + `,"complete":false}`
	if err := os.WriteFile(path+".syfon-download.json", []byte(checkpoint), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := file.Inspect(t.Context(), path)
	if err != nil || state.Info == nil || state.Complete {
		t.Fatalf("incomplete transfer was accepted as cached: %+v, %v", state, err)
	}
}

func TestInspectCachedObject(t *testing.T) {
	tmpDir := t.TempDir()
	objectPath := filepath.Join(tmpDir, "obj")

	state, err := (Object{OID: "abc", Size: 10}).Inspect(t.Context(), objectPath)
	if err != nil {
		t.Fatalf("missing file returned error: %v", err)
	}
	if (state.Info != nil) || state.Complete {
		t.Fatal("missing file should not be complete")
	}

	if err := os.WriteFile(objectPath, []byte("12345"), 0o644); err != nil {
		t.Fatalf("write partial object: %v", err)
	}
	state, err = (Object{OID: "abc", Size: 10}).Inspect(t.Context(), objectPath)
	if err != nil {
		t.Fatalf("partial file returned error: %v", err)
	}
	if state.Info == nil {
		t.Fatal("partial file should exist")
	}
	if state.Complete {
		t.Fatal("partial file should not be complete")
	}

	fullContent := []byte("1234567890")
	sum := sha256.Sum256(fullContent)
	oid := hex.EncodeToString(sum[:])
	if err := os.WriteFile(objectPath, fullContent, 0o644); err != nil {
		t.Fatalf("write full object: %v", err)
	}
	state, err = (Object{OID: oid, Size: 10, SHA256: oid}).Inspect(t.Context(), objectPath)
	if err != nil {
		t.Fatalf("complete file returned error: %v", err)
	}
	if !state.Complete {
		t.Fatal("full file should be complete")
	}

	if err := os.WriteFile(objectPath, []byte("abcdefghij"), 0o644); err != nil {
		t.Fatalf("write same-size corrupt object: %v", err)
	}
	state, err = (Object{OID: oid, Size: 10, SHA256: oid}).Inspect(t.Context(), objectPath)
	if err != nil {
		t.Fatalf("same-size corrupt file returned error: %v", err)
	}
	if state.Complete {
		t.Fatal("same-size corrupt file should not be complete")
	}
}

func TestInspectCachedObjectAcceptsZeroByteObject(t *testing.T) {
	objectPath := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(objectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	state, err := (Object{Size: 0}).Inspect(t.Context(), objectPath)
	if err != nil || !state.Complete {
		t.Fatalf("zero-byte object state = %+v, err = %v", state, err)
	}
}
