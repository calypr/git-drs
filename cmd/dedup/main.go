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
	"strings"

	"github.com/calypr/git-drs/pkg/git"
	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/spf13/cobra"
)

var (
	testMode    bool
	reportMode  bool
	summaryMode bool
)

var Cmd = &cobra.Command{
	Use:   "dedup [path]",
	Short: "Deduplicate Git LFS files",
	Long: `git drs dedup re-creates working files as copy-on-write clones of their Git LFS
objects in the local cache, which removes the duplicated payload bytes from the
checkout.

Working files whose contents do not match their pointer are left alone, as are
files without a cached object. Use --test to check whether the platform and file
system support copy-on-write cloning without touching any working files.

Use --report to scan the checkout without modifying it. Each tracked file is
printed as "<marker> <path>" where the marker is c for a file that already is
its cached object, d for a duplicate that dedup would clone, m for a file that cannot
be verified, and ? for a file with no cached object. Add --summary to also
print per-marker counts.

An optional path argument limits the run to the tracked files under that
directory, recursively. The path may be absolute or relative to the current
directory; without it, the whole checkout is scanned.`,
	Args:         cobra.MaximumNArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if summaryMode && !reportMode {
			return errors.New("--summary requires --report")
		}
		root, err := git.WorktreeRoot(cmd.Context())
		if err != nil {
			return fmt.Errorf("dedup: resolve worktree: %w", err)
		}
		scope := "."
		if len(args) == 1 {
			scope, err = resolveScope(root, args[0])
			if err != nil {
				return err
			}
		}
		if reportMode {
			return runReport(cmd.Context(), cmd.OutOrStdout(), summaryMode, root, scope)
		}
		return run(cmd.Context(), cmd.OutOrStdout(), testMode, root, scope)
	},
}

func init() {
	Cmd.Flags().BoolVarP(&testMode, "test", "t", false,
		"check copy-on-write support without deduplicating working files")
	Cmd.Flags().BoolVar(&reportMode, "report", false,
		"scan only: print one line per tracked file (c/d/m/?) without modifying it")
	Cmd.Flags().BoolVar(&summaryMode, "summary", false,
		"with --report, print per-marker counts")
}

// resolveScope returns an existing directory relative to the current worktree.
func resolveScope(root, argument string) (string, error) {
	if strings.TrimSpace(argument) == "" {
		return "", errors.New("dedup: path argument must not be empty")
	}
	abs, err := filepath.Abs(argument)
	if err != nil {
		return "", fmt.Errorf("dedup: resolve path %q: %w", argument, err)
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("dedup: resolve path %q: %w", argument, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("dedup: inspect path %q: %w", argument, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("dedup: path %q is not a directory", argument)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("dedup: path %q is outside the repository", argument)
	}
	return filepath.ToSlash(rel), nil
}

func inventoryTrackedFiles(ctx context.Context, root, scope string) (map[string]lfs.LfsFileInfo, error) {
	if scope == "" {
		scope = "."
	}
	return lfs.GetTrackedLfsFilesInDirectory(ctx, root, scope, true)
}

func run(ctx context.Context, stdout io.Writer, test bool, root, scope string) error {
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
	tracked, err := inventoryTrackedFiles(ctx, root, scope)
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
			report.record(path, info.Size, err.Error())
			failures = append(failures, fmt.Errorf("%s: %w", path, err))
		case kind == cloned:
			report.record(path, info.Size, "")
		default:
			report.record(path, info.Size, string(kind))
		}
	}
	report.write(len(failures))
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

	sourcePath := filepath.Join(probeDir, "source")
	if err := os.WriteFile(sourcePath, []byte("git-drs dedup support probe"), 0o600); err != nil {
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
