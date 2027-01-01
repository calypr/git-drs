package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Keep the historical suffix so pull can also resume older smudge downloads.
const stageSuffix = ".git-drs-smudge"
const checkpointSuffix = ".syfon-download.json"
const terraPartialSuffix = ".git-drs-partial"

// StagePath is the shared resumable destination beside a canonical object.
func StagePath(path string) string { return path + stageSuffix }

// IsStagePath identifies a destination managed by the staged cache flow.
func IsStagePath(path string) bool { return strings.HasSuffix(path, stageSuffix) }

type downloadCheckpoint struct {
	Identity string `json:"identity"`
	Size     int64  `json:"size"`
	Complete bool   `json:"complete"`
}

// IncompleteDownloadCheckpoint recognizes a preallocated Syfon transfer whose
// size alone cannot establish that its contents are ready. A negative
// expected size accepts a checkpoint for any size.
func IncompleteDownloadCheckpoint(path string, expectedSize int64) bool {
	data, err := os.ReadFile(path + checkpointSuffix)
	if err != nil {
		return false
	}
	var checkpoint downloadCheckpoint
	return json.Unmarshal(data, &checkpoint) == nil && !checkpoint.Complete &&
		strings.TrimSpace(checkpoint.Identity) != "" && (expectedSize < 0 || checkpoint.Size == expectedSize)
}

// PrepareDownload migrates unfinished transfers left by older pulls. The
// caller holds the lock on the canonical path for the whole transfer.
func (o Object) PrepareDownload(path string) error {
	stage := StagePath(path)
	if repaired, err := o.repairSplitCheckpoint(path, stage); err != nil || repaired {
		return err
	}
	// An existing shared stage takes precedence over an older partial.
	for _, suffix := range []string{"", checkpointSuffix, terraPartialSuffix} {
		if _, err := os.Lstat(stage + suffix); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if IncompleteDownloadCheckpoint(path, o.Size) {
		if err := os.Rename(path, stage); err == nil {
			if err := os.Rename(path+checkpointSuffix, stage+checkpointSuffix); err != nil {
				return errors.Join(err, os.Rename(stage, path))
			}
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Rename(path+terraPartialSuffix, stage+terraPartialSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// A stopped migration may have moved the partial bytes before their checkpoint.
func (o Object) repairSplitCheckpoint(path, stage string) (bool, error) {
	if !IncompleteDownloadCheckpoint(path, o.Size) {
		return false, nil
	}
	staged, err := os.Lstat(stage)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !staged.Mode().IsRegular() || staged.Size() == 0 || staged.Size() >= o.Size {
		return false, nil
	}
	for _, existing := range []string{path, stage + checkpointSuffix} {
		if _, err := os.Lstat(existing); err == nil {
			return false, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return true, os.Rename(path+checkpointSuffix, stage+checkpointSuffix)
}

// InspectAndRecover looks for a checksum-verified payload left by an
// interrupted publication. Active downloads retain ownership of their files.
func (o Object) InspectAndRecover(ctx context.Context, path string) (ObjectState, error) {
	state, err := o.Inspect(ctx, path)
	if err != nil || state.Complete {
		return state, err
	}

	stage := StagePath(path)
	staged, err := os.Lstat(stage)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return state, err
	}
	canRecoverStage := staged != nil && staged.Mode().IsRegular() && (o.Size < 0 || staged.Size() == o.Size)
	canRecoverCanonical := o.SHA256 != "" && state.Info != nil && (o.Size < 0 || state.Info.Size() == o.Size) &&
		IncompleteDownloadCheckpoint(path, -1)
	if !canRecoverStage && !canRecoverCanonical {
		return state, nil
	}

	lock, err := TryLockDownload(ctx, path)
	if err != nil || lock == nil {
		return state, err
	}
	defer lock.Close()
	return o.InspectAndRecoverLocked(ctx, path, state)
}

// InspectAndRecoverLocked rechecks the cache after acquiring the download
// lock. Pass the previous inspection to reuse an unchanged checksum mismatch.
func (o Object) InspectAndRecoverLocked(ctx context.Context, path string, previous ObjectState) (ObjectState, error) {
	if err := ctx.Err(); err != nil {
		return ObjectState{}, err
	}
	state, err := o.reinspect(ctx, path, previous)
	if err != nil || state.Complete {
		return state, err
	}

	if o.SHA256 != "" && state.mismatchSHA256 == "" && state.Info != nil && IncompleteDownloadCheckpoint(path, -1) {
		verified, err := o.inspect(ctx, path, nil, true)
		if err != nil {
			return state, err
		}
		if verified.Complete {
			if err := ctx.Err(); err != nil {
				return state, err
			}
			if err := removeDownloadCheckpoint(path); err != nil {
				return state, err
			}
			o.RememberVerified(path, verified.Info)
			return verified, nil
		}
		state = verified
	}

	stage := StagePath(path)
	info, err := os.Lstat(stage)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if o.SHA256 == "" {
		// DRS URI pointers may carry only a size. In that case require a
		// transport's receipt for this exact staged inode and object.
		var ok bool
		o, ok = o.verifiedStage(stage, info)
		if !ok {
			return state, nil
		}
	}
	// The transport may have written all the bytes before updating its
	// checkpoint. An exact checksum lets us recover while holding the lock.
	staged, err := o.inspect(ctx, stage, nil, IncompleteDownloadCheckpoint(stage, -1))
	if err != nil || !staged.Complete {
		return state, err
	}
	if err := o.publishVerified(ctx, stage, path, staged); err != nil {
		return state, err
	}
	return o.Inspect(ctx, path)
}

func (o Object) reinspect(ctx context.Context, path string, previous ObjectState) (ObjectState, error) {
	if o.SHA256 != "" && previous.mismatchSHA256 == o.SHA256 {
		changed, err := previous.Changed(path)
		if err != nil || !changed {
			return previous, err
		}
	}
	return o.Inspect(ctx, path)
}

// Publish verifies the staged payload and atomically installs it at path.
// The caller holds the canonical download lock. Failed transfers keep their
// stage for resume, while a finished stage that fails verification is discarded.
func (o Object) Publish(ctx context.Context, path string, onProgress func(int64)) error {
	stage := StagePath(path)
	state, err := o.InspectWithProgress(ctx, stage, onProgress)
	if err != nil {
		return err
	}
	if !state.Complete {
		if !IncompleteDownloadCheckpoint(stage, o.Size) {
			_ = os.Remove(stage)
			_ = os.Remove(stage + checkpointSuffix)
			_ = os.Remove(verificationPath(stage))
		}
		return fmt.Errorf("downloaded cache does not match oid or size, or is incomplete")
	}
	return o.publishVerified(ctx, stage, path, state)
}

func (o Object) publishVerified(ctx context.Context, stage, path string, state ObjectState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if changed, err := state.Changed(stage); err != nil {
		return err
	} else if changed {
		return fmt.Errorf("staged cache object changed before publication")
	}
	if err := InstallDownload(stage, path); err != nil {
		return err
	}
	_ = os.Remove(stage + checkpointSuffix)
	_ = os.Remove(verificationPath(stage))
	// Rename can update ctime. Bind the receipt to the installed inode.
	if info, err := os.Stat(path); err == nil && sameFileAndModTime(state.Info, info) {
		o.RememberVerified(path, info)
	}
	return nil
}

// InstallDownload installs a completed file and retires any checkpoint left
// at the destination by an older attempt or a different transport.
func InstallDownload(src, dst string) error {
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	return removeDownloadCheckpoint(dst)
}

func removeDownloadCheckpoint(path string) error {
	if err := os.Remove(path + checkpointSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove obsolete cache checkpoint: %w", err)
	}
	return nil
}

// MigrateCheckpointIdentity updates an older checkpoint for the same object.
// A completed checkpoint also requires verification against the expected SHA-256.
func (o Object) MigrateCheckpointIdentity(ctx context.Context, path, identity, replacement string) error {
	checkpointPath := path + checkpointSuffix
	data, err := os.ReadFile(checkpointPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read download checkpoint: %w", err)
	}
	var checkpoint downloadCheckpoint
	if json.Unmarshal(data, &checkpoint) != nil || checkpoint.Size != o.Size || checkpoint.Identity != identity {
		return nil
	}
	if checkpoint.Complete {
		if o.SHA256 == "" {
			return nil
		}
		state, err := o.Inspect(ctx, path)
		if err != nil || !state.Complete {
			return err
		}
	}
	checkpoint.Identity = replacement
	temporary, err := os.CreateTemp(filepath.Dir(checkpointPath), ".git-drs-checkpoint-*")
	if err != nil {
		return fmt.Errorf("create download checkpoint: %w", err)
	}
	defer os.Remove(temporary.Name())
	if err := json.NewEncoder(temporary).Encode(checkpoint); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write download checkpoint: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close download checkpoint: %w", err)
	}
	if err := os.Rename(temporary.Name(), checkpointPath); err != nil {
		return fmt.Errorf("replace download checkpoint: %w", err)
	}
	return nil
}
