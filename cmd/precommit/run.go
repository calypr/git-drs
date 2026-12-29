// Package precommit warns before oversized payloads are committed directly to Git.
package precommit

import (
	"context"
	"fmt"
)

type ChangeKind int

const (
	KindAdd ChangeKind = iota
	KindModify
	KindDelete
	KindRename
)

type Change struct {
	Kind    ChangeKind
	OldPath string
	NewPath string
}

func run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	changes, err := stagedChanges(ctx)
	if err != nil {
		return err
	}
	if len(changes) == 0 {
		return nil
	}
	oversized, err := collectOversizedPlainGitStagedFiles(ctx, changes, directCommitWarningThresholdBytes)
	if err != nil {
		return err
	}
	if len(oversized) > 0 {
		allowed, err := confirmOversizedDirectGitCommit(oversized)
		if err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("commit aborted so you can track large files before committing them directly to Git")
		}
	}

	return nil
}
