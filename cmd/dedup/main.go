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
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/spf13/cobra"
)

var (
	testMode    bool
	reportMode  bool
	summaryMode bool
)

// Cmd is the cobra command registered in cmd/root.go.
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
its cached object, d for a duplicate that dedup would clone, m for a modified
working copy, and ? for a file with no cached object. Add --summary to also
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
		root, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("dedup: resolve worktree: %w", err)
		}
		scope := ""
		if len(args) == 1 {
			root, scope, err = resolveScope(args[0])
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

// resolveScope normalizes a positional base path into a repository-relative
// slash path and returns the repository root. It rejects empty scopes, the
// repository root itself, and any path that escapes the repository.
func resolveScope(argument string) (root, scope string, err error) {
	if strings.TrimSpace(argument) == "" {
		return "", "", errors.New("dedup: path argument must not be empty")
	}
	abs, err := filepath.Abs(argument)
	if err != nil {
		return "", "", fmt.Errorf("dedup: resolve path %q: %w", argument, err)
	}
	root, err = repositoryRoot(abs)
	if err != nil {
		return "", "", err
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return "", "", fmt.Errorf("dedup: resolve path %q: %w", argument, err)
	}
	scope = filepath.ToSlash(rel)
	if scope == "." || scope == ".." || strings.HasPrefix(scope, "../") || strings.HasPrefix(scope, "/") {
		return "", "", fmt.Errorf("dedup: path %q is outside the repository", argument)
	}
	return root, scope, nil
}

// repositoryRoot returns the absolute repository root containing dir.
func repositoryRoot(dir string) (string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("dedup: path %q does not exist", dir)
		}
		return "", fmt.Errorf("dedup: inspect path %q: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("dedup: path %q is not a directory", dir)
	}
	out, err := exec.CommandContext(context.Background(), "git", "rev-parse", "--path-format=absolute", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("dedup: %q is not inside a Git repository", dir)
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return "", fmt.Errorf("dedup: %q is not inside a Git repository", dir)
	}
	return filepath.Clean(root), nil
}

// inventoryTrackedFiles lists the LFS-tracked files of the checkout, limited
// to the scoped directory when one is given. Scoped results are always
// recursive.
func inventoryTrackedFiles(ctx context.Context, root, scope string) (map[string]lfs.LfsFileInfo, error) {
	if scope == "" {
		return lfs.GetTrackedLfsFilesAt(logger.GetLogger(), root)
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
