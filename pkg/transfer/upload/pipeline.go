package upload

import (
	"context"
	"errors"
	"fmt"
	"syscall"
)

func (s *batchSyncSession) uploadLargeCandidates(candidates []uploadCandidate, upload func(context.Context, uploadCandidate, bool, *verifiedUploadSnapshot) error) error {
	switch len(candidates) {
	case 0:
		return nil
	case 1:
		return upload(s.ctx, candidates[0], true, nil)
	}

	stage := func(ctx context.Context, candidate uploadCandidate) (*verifiedUploadSnapshot, error) {
		snapshot, err := prepareUploadSnapshot(ctx, s.rt, candidate)
		if err != nil {
			return nil, fmt.Errorf("stage %s (oid %s): %w", candidate.file.Name, candidate.oid, err)
		}
		return snapshot, nil
	}
	current, err := stage(s.ctx, candidates[0])
	if err != nil {
		return err
	}

	type stagedResult struct {
		snapshot *verifiedUploadSnapshot
		err      error
	}
	for i, candidate := range candidates {
		if i+1 == len(candidates) {
			defer current.lock.Close()
			return upload(s.ctx, candidate, true, current)
		}

		// Stage exactly one file while the current snapshot uploads. The
		// staging lock stays held until its snapshot is uploaded or released.
		nextCandidate := candidates[i+1]
		stageCtx, cancelStage := context.WithCancel(s.ctx)
		next := make(chan stagedResult, 1)
		go func() {
			snapshot, err := stage(stageCtx, nextCandidate)
			next <- stagedResult{snapshot: snapshot, err: err}
		}()

		uploadErr := upload(s.ctx, candidate, true, current)
		_ = current.lock.Close()
		if uploadErr != nil {
			cancelStage()
		}
		staged := <-next
		cancelStage()
		if uploadErr != nil {
			if staged.snapshot != nil {
				_ = staged.snapshot.lock.Close()
			}
			return uploadErr
		}

		current, err = staged.snapshot, staged.err
		if errors.Is(err, syscall.ENOSPC) {
			// The completed upload has now freed its staging space.
			current, err = stage(s.ctx, nextCandidate)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
