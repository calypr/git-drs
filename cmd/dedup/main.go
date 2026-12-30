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
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/calypr/git-drs/pkg/git"
	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/spf13/cobra"
)

type runMode uint8

const (
	dedupMode runMode = iota
	probeMode
	reportOnlyMode
	reportSummaryMode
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
		mode := dedupMode
		switch {
		case summaryMode:
			mode = reportSummaryMode
		case reportMode:
			mode = reportOnlyMode
		case testMode:
			mode = probeMode
		}
		return run(cmd.Context(), cmd.OutOrStdout(), mode, root, scope)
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

func run(ctx context.Context, stdout io.Writer, mode runMode, root, scope string) error {
	objectsRoot, err := cache.ResolveObjectsRootIn(ctx, root)
	if err != nil {
		return fmt.Errorf("dedup: resolve LFS objects root: %w", err)
	}
	if mode == probeMode {
		destination := filepath.Join(root, filepath.FromSlash(scope))
		if err := probeSupport(destination); err != nil {
			return err
		}
		if err := checkCacheVolume(destination, objectsRoot); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(stdout, "OK: this platform and repository support file de-duplication.")
		return nil
	}
	if mode != dedupMode {
		if err := probeSupport(root); err != nil {
			return err
		}
	}
	if scope == "" {
		scope = "."
	}
	tracked, err := lfs.GetTrackedLfsFilesInDirectory(ctx, root, scope, true)
	if err != nil {
		return fmt.Errorf("dedup: inventory tracked files: %w", err)
	}
	if len(tracked) == 0 {
		_, _ = fmt.Fprintln(stdout, "No Git LFS files are tracked in this checkout.")
		return nil
	}

	files := slices.SortedFunc(maps.Values(tracked), func(a, b lfs.LfsFileInfo) int {
		return strings.Compare(a.Name, b.Name)
	})
	if mode == dedupMode {
		return applyDedup(ctx, stdout, root, objectsRoot, files)
	}
	return writeReport(ctx, stdout, mode == reportSummaryMode, root, objectsRoot, files)
}

func applyDedup(ctx context.Context, stdout io.Writer, root, objectsRoot string, files []lfs.LfsFileInfo) error {
	report := report{w: stdout}
	var failures []error
	for _, info := range files {
		result, err := dedupFile(ctx, root, objectsRoot, info)
		report.record(info.Name, info.Size, result, err)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", info.Name, err))
		}
	}
	report.write(len(failures))
	return errors.Join(failures...)
}

func checkCacheVolume(destination, objectsRoot string) error {
	worktree, err := os.Stat(destination)
	if err != nil {
		return fmt.Errorf("dedup: inspect worktree volume: %w", err)
	}
	// The cache may be empty. Its nearest existing directory determines
	// where Git LFS will create it.
	for dir := objectsRoot; ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("dedup: cache path %q is not a directory", dir)
			}
			if !cache.SameCloneDevice(worktree, info) {
				return fmt.Errorf("dedup: LFS cache and worktree are on different filesystems: %w", cache.ErrCloneUnsupported)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) || dir == filepath.Dir(dir) {
			return fmt.Errorf("dedup: inspect LFS cache volume: %w", err)
		}
	}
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
