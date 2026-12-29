package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/calypr/git-drs/pkg/git"
)

// runGitAllowMissing treats "key not found" as empty output, not an error.
func runGitAllowMissing(ctx context.Context, args ...string) (string, error) {
	return runGitAllowMissingIn(ctx, "", args...)
}

// runGitAllowMissingIn runs a git command with dir as its working directory, so
// repository-scoped configuration resolves the same way it does for Git.
func runGitAllowMissingIn(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	b, err := cmd.Output()
	if err != nil {
		s := strings.TrimSpace(string(b))
		if s == "" {
			return "", nil
		}
		return "", fmt.Errorf("%v: >%s<", err, s)
	}
	return string(b), nil
}

// resolveLFSRoot mirrors git-lfs storage resolution:
// - if lfs.storage is set, use it relative to GitCommonDir when needed
// - otherwise use <GitCommonDir>/lfs
func resolveLFSRoot(ctx context.Context, gitCommonDir string) (string, error) {
	return resolveLFSRootIn(ctx, "", gitCommonDir)
}

func resolveLFSRootIn(ctx context.Context, dir, gitCommonDir string) (string, error) {
	out, err := runGitAllowMissingIn(ctx, dir, "config", "--get", "lfs.storage")
	if err != nil {
		return "", fmt.Errorf("git config --get lfs.storage failed: %w", err)
	}
	val := strings.TrimSpace(out)

	if val == "" {
		return filepath.Clean(filepath.Join(gitCommonDir, "lfs")), nil
	}

	if strings.HasPrefix(val, "~") && (len(val) == 1 || val[1] == '/' || val[1] == '\\') {
		home, herr := userHomeDir()
		if herr == nil && home != "" {
			val = filepath.Join(home, strings.TrimPrefix(val, "~"))
		}
	}

	if !filepath.IsAbs(val) {
		val = filepath.Join(gitCommonDir, val)
	}
	return filepath.Clean(val), nil
}

func userHomeDir() (string, error) {
	if runtime.GOOS == "windows" {
		return "", errors.New("home expansion not supported on windows in this helper")
	}
	if home := strings.TrimSpace(os.Getenv("HOME")); home != "" {
		return home, nil
	}
	out, err := exec.Command("sh", "-lc", "printf %s \"$HOME\"").CombinedOutput()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func gitRevParseGitCommonDir(ctx context.Context) (string, error) {
	commonDir, err := git.ResolveGitCommonDir(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve Git common directory: %w", err)
	}
	return commonDir, nil
}

// gitRevParseGitCommonDirIn resolves the common directory from dir.
func gitRevParseGitCommonDirIn(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	cmd.Dir = dir
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolve Git common directory: %w", err)
	}
	value := strings.TrimSuffix(string(output), "\n")
	if value == "" || !filepath.IsAbs(value) {
		return "", fmt.Errorf("git returned invalid path %q", value)
	}
	return filepath.Clean(value), nil
}

// GetGitRootDirectories returns the Git common directory and LFS object root.
func GetGitRootDirectories(ctx context.Context) (string, string, error) {
	return GetGitRootDirectoriesIn(ctx, "")
}

// GetGitRootDirectoriesIn returns the Git common directory and LFS object root
// for the repository containing dir. An empty dir uses the current directory.
// Passing the directory explicitly keeps configuration lookup independent of
// the process working directory.
func GetGitRootDirectoriesIn(ctx context.Context, dir string) (string, string, error) {
	gitCommonDir, err := gitRevParseGitCommonDirIn(ctx, dir)
	if err != nil {
		return "", "", err
	}
	lfsRoot, err := resolveLFSRootIn(ctx, dir, gitCommonDir)
	if err != nil {
		return "", "", err
	}
	if lfsRoot == "" {
		lfsRoot = filepath.Join(gitCommonDir, "lfs")
	}
	return gitCommonDir, lfsRoot, nil
}

// ResolveObjectsRoot resolves the canonical Git-LFS object directory once for
// a command. Callers should pass the returned path to lower-level cache loops
// rather than making each object lookup rerun Git configuration.
func ResolveObjectsRoot(ctx context.Context) (string, error) {
	return ResolveObjectsRootIn(ctx, "")
}

// ResolveObjectsRootIn resolves the canonical Git-LFS object directory for the
// repository containing dir.
func ResolveObjectsRootIn(ctx context.Context, dir string) (string, error) {
	_, lfsRoot, err := GetGitRootDirectoriesIn(ctx, dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(lfsRoot, "objects"), nil
}
