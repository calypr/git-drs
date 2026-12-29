package upload

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/calypr/git-drs/pkg/lfs"
)

func TestLargeUploadStagesOneFileAheadAndReleasesLockOnFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	runtime := &pushRuntime{Backend: &uploadMetadataBackend{}, DRSObjectsRoot: filepath.Join(root, "objects")}
	session := &batchSyncSession{rt: runtime, ctx: ctx}
	candidates := make([]uploadCandidate, 3)
	for i := range candidates {
		payload := []byte(fmt.Sprintf("payload %d", i))
		oid := fmt.Sprintf("%x", sha256.Sum256(payload))
		source := filepath.Join(root, oid)
		if err := os.WriteFile(source, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		candidates[i] = uploadCandidate{oid: oid, obj: uploadTestObject(int64(len(payload))), sources: []string{source}, file: lfs.LfsFileInfo{Oid: oid}}
		candidates[i].obj.Checksums = nil
	}
	secondPath, err := verifiedUploadSnapshotPath(runtime, candidates[1], candidates[1].oid)
	if err != nil {
		t.Fatal(err)
	}
	thirdPath, err := verifiedUploadSnapshotPath(runtime, candidates[2], candidates[2].oid)
	if err != nil {
		t.Fatal(err)
	}

	stop := errors.New("first upload failed")
	err = session.uploadLargeCandidates(candidates, func(ctx context.Context, c uploadCandidate, multipart bool, current *verifiedUploadSnapshot) error {
		if c.oid != candidates[0].oid || !multipart || current == nil {
			return fmt.Errorf("unexpected upload candidate: %s, multipart %v, snapshot %v", c.oid, multipart, current)
		}
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			if _, err := os.Stat(secondPath); err == nil {
				break
			} else if !os.IsNotExist(err) {
				return err
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("next snapshot was not staged during current upload: %w", ctx.Err())
			case <-ticker.C:
			}
		}
		if _, err := os.Stat(thirdPath); !os.IsNotExist(err) {
			return fmt.Errorf("third snapshot exists while first upload is active: %v", err)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("upload error = %v, want %v", err, stop)
	}
	snapshot, err := prepareUploadSnapshot(ctx, runtime, candidates[1])
	if err != nil {
		t.Fatalf("lookahead snapshot lock was not released: %v", err)
	}
	_ = snapshot.lock.Close()
}
