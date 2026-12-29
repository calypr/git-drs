package dedup

// Package dedup implements the `git drs dedup` sub command. It re-creates
// working files as copy-on-write clones of the Git LFS objects already in the
// local cache, so a checkout of large payloads no longer duplicates the bytes
// the cache holds.
//
// The command is native: it resolves pointers and objects itself and only needs
// the operating system and file system to support cloning.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/spf13/cobra"
)

var testMode bool

// Cmd is the cobra command registered in cmd/root.go.
var Cmd = &cobra.Command{
	Use:   "dedup",
	Short: "Deduplicate Git LFS files",
	Long: `git drs dedup re-creates working files as copy-on-write clones of their Git LFS
objects in the local cache, which removes the duplicated payload bytes from the
checkout.

Working files whose contents do not match their pointer are left alone, as are
files without a cached object. Use --test to check whether the platform and file
system support copy-on-write cloning without touching any working files.`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return run(cmd.Context(), cmd.OutOrStdout(), testMode)
	},
}

func init() {
	Cmd.Flags().BoolVarP(&testMode, "test", "t", false,
		"check copy-on-write support without deduplicating working files")
}

func run(ctx context.Context, stdout io.Writer, test bool) error {
	// Scan the current checkout, which is what a dedup run re-creates.
	root, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("dedup: resolve worktree: %w", err)
	}
	if test {
		if err := probeSupport(root); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(stdout, "OK: this platform and repository support file de-duplication.")
		return nil
	}

	objectsRoot, err := cache.ResolveObjectsRootIn(ctx, root)
	if err != nil {
		return fmt.Errorf("dedup: resolve LFS objects root: %w", err)
	}
	tracked, err := lfs.GetTrackedLfsFilesAt(logger.GetLogger(), root)
	if err != nil {
		return fmt.Errorf("dedup: inventory tracked files: %w", err)
	}
	if len(tracked) == 0 {
		_, _ = fmt.Fprintln(stdout, "No Git LFS files are tracked in this checkout.")
		return nil
	}

	report := newReport(stdout)
	var failures []error
	for _, path := range sortedPaths(tracked) {
		info := tracked[path]
		kind, err := dedupFile(ctx, root, objectsRoot, info)
		switch {
		case err != nil:
			report.record(skippedOutcome, path, info.Size, err.Error())
			failures = append(failures, fmt.Errorf("%s: %w", path, err))
		case kind == cloned:
			report.record(cloned, path, info.Size, "")
		default:
			report.record(skippedOutcome, path, info.Size, kind.String())
		}
	}
	report.write()
	return errors.Join(failures...)
}

// probeSupport reports whether the worktree volume can create copy-on-write
// clones by staging a clone of a temporary file on that volume.
func probeSupport(root string) error {
	probeDir, err := os.MkdirTemp(root, ".git-drs-dedup-probe-")
	if err != nil {
		return fmt.Errorf("dedup: check copy-on-write support: %w", err)
	}
	defer os.RemoveAll(probeDir)

	// Clone from a path outside the probe directory so the clone source and
	// destination stay on the volume being checked.
	source, err := os.CreateTemp("", "git-drs-dedup-probe-source-")
	if err != nil {
		return fmt.Errorf("dedup: check copy-on-write support: %w", err)
	}
	sourcePath := source.Name()
	defer os.Remove(sourcePath)
	if _, err := source.WriteString("git-drs dedup support probe"); err != nil {
		source.Close()
		return fmt.Errorf("dedup: check copy-on-write support: %w", err)
	}
	if err := source.Close(); err != nil {
		return fmt.Errorf("dedup: check copy-on-write support: %w", err)
	}

	destination := filepath.Join(probeDir, "clone")
	if err := os.WriteFile(destination, nil, 0o600); err != nil {
		return fmt.Errorf("dedup: check copy-on-write support: %w", err)
	}
	if err := cache.CloneFile(destination, sourcePath, 0o600); err != nil {
		return fmt.Errorf("dedup: this system does not support de-duplication: %w", err)
	}
	return nil
}
