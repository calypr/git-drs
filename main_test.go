package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestVersionOutsideRepository(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "git-drs")
	build := exec.Command("go", "build", "-o", binary, ".")
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)

	dir := t.TempDir()
	command := exec.Command(binary, "version")
	command.Dir = dir
	// Prevent an inherited Git environment from pointing at a repository.
	command.Env = append(os.Environ(), "GIT_DIR=", "GIT_WORK_TREE=", "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err = command.Output()
	require.NoError(t, err, "%s", stderr.String())
	require.Empty(t, stderr.String())
	require.Regexp(t, `^git-drs \S+\n$`, string(output))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "version should not create repository or log files")
}

func TestDedupRunsNatively(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "git-drs")
	output, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput()
	require.NoError(t, err, "%s", output)

	env := slices.DeleteFunc(os.Environ(), func(value string) bool {
		return strings.HasPrefix(value, "GIT_")
	})
	env = append(env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir),
		"GIT_CONFIG_GLOBAL="+filepath.Join(dir, "git-config"), "GIT_CONFIG_NOSYSTEM=1")
	repo := filepath.Join(dir, "repo")
	require.NoError(t, os.Mkdir(repo, 0o755))
	init := exec.Command("git", "init", "-q")
	init.Dir, init.Env = repo, env
	output, err = init.CombinedOutput()
	require.NoError(t, err, "%s", output)

	run := func(args ...string) (string, string, int) {
		t.Helper()
		command := exec.Command(binary, args...)
		command.Dir, command.Env = repo, env
		var stdout, stderr bytes.Buffer
		command.Stdout, command.Stderr = &stdout, &stderr
		code := 0
		if err := command.Run(); err != nil {
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			code = exitErr.ExitCode()
		}
		return stdout.String(), stderr.String(), code
	}

	stdout, stderr, code := run("dedup", "--help")
	require.Equal(t, 0, code, stderr)
	require.Contains(t, stdout, "--test")
	require.Empty(t, stderr)

	stdout, stderr, code = run("dedup", "--unknown-option")
	require.Equal(t, 1, code, stderr)
	require.Contains(t, stderr, "unknown flag")
	require.Empty(t, stdout)

	source := filepath.Join(dir, "clone-source")
	destination := filepath.Join(repo, "clone-destination")
	require.NoError(t, os.WriteFile(source, []byte("clone probe"), 0o600))
	require.NoError(t, os.WriteFile(destination, nil, 0o600))
	cloneErr := cache.CloneFile(destination, source, 0o600)
	require.True(t, cloneErr == nil || errors.Is(cloneErr, cache.ErrCloneUnsupported), "clone probe: %v", cloneErr)

	stdout, stderr, code = run("dedup", "--test")
	if errors.Is(cloneErr, cache.ErrCloneUnsupported) {
		require.Equal(t, 1, code, stderr)
		require.Contains(t, stderr, "copy-on-write cloning is not supported")
		require.Empty(t, stdout)
	} else {
		require.Equal(t, 0, code, stderr)
		require.Contains(t, stdout, "de-duplication")
		require.Empty(t, stderr)
	}
}
func TestCLIRepositoryLogging(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "git-drs")
	build := exec.Command("go", "build", "-o", binary, ".")
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)

	outside, repo := t.TempDir(), t.TempDir()
	env := slices.DeleteFunc(os.Environ(), func(value string) bool {
		return strings.HasPrefix(value, "GIT_")
	})
	env = append(env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(outside),
		"GIT_CONFIG_GLOBAL="+filepath.Join(outside, "fixture-gitconfig"),
		"GIT_CONFIG_NOSYSTEM=1")
	init := exec.Command("git", "init", "-q")
	init.Dir = repo
	init.Env = env
	output, err = init.CombinedOutput()
	require.NoError(t, err, "%s", output)

	run := func(dir string, args ...string) (string, error) {
		t.Helper()
		command := exec.Command(binary, args...)
		command.Dir = dir
		command.Env = env
		output, err := command.CombinedOutput()
		return string(output), err
	}
	out, err := run(outside, "--help")
	require.NoError(t, err, "%s", out)
	require.Contains(t, out, "Available Commands:")
	out, err = run(outside, "install")
	require.NoError(t, err, "%s", out)

	for _, args := range [][]string{
		{"pull", "--jobs", "0"},
		{"pull", "--jobs", "token=fixture-secret"},
		{"credential-helper", "invalid"},
		{"unknown-fixture-command"},
	} {
		out, err := run(repo, args...)
		require.Error(t, err, "%s", out)
		require.NotContains(t, out, "command failed", "the structured summary belongs to the repository log")
	}
	out, err = run(outside, "add-url", "missing-fixture.tsv", "--repo", repo)
	require.Error(t, err)
	require.Contains(t, out, "missing-fixture.tsv")

	path := filepath.Join(repo, ".git", "drs", "git-drs.log")
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	log := string(contents)
	require.Equal(t, 5, bytes.Count(contents, []byte(`msg="command failed"`)), log)
	require.Contains(t, log, "--jobs must be between")
	require.Contains(t, log, "unsupported action: invalid")
	require.Contains(t, log, "unknown-fixture-command")
	require.Contains(t, log, "missing-fixture.tsv")
	require.Contains(t, log, "[REDACTED]")
	require.NotContains(t, log, "fixture-secret")

	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0o700))
	out, err = run(repo, "install")
	require.NoError(t, err, "%s", out)
	require.Contains(t, out, "Warning: could not open git-drs log")
}

func TestExecuteCommandUsesSelectedRepositoryOnPreRunAndFlagFailure(t *testing.T) {
	caller, target := t.TempDir(), t.TempDir()
	t.Chdir(caller)
	for _, dir := range []string{caller, target} {
		init := exec.Command("git", "init", "-q")
		init.Dir = dir
		output, err := init.CombinedOutput()
		require.NoError(t, err, "%s", output)
	}

	for _, args := range [][]string{
		{"--repo", target},
		{"--repo", target, "--jobs", "invalid"},
	} {
		command := &cobra.Command{
			Use: "fixture",
			RunE: func(_ *cobra.Command, _ []string) error {
				logger.GetLogger().Info("entered fixture")
				return errors.New("fixture failed")
			},
		}
		command.SetOut(io.Discard)
		command.SetErr(io.Discard)
		command.Flags().String("repo", ".", "")
		command.Flags().Int("jobs", 1, "")
		command.SetArgs(args)
		require.Equal(t, 1, executeCommand(command))
	}
	contents, err := os.ReadFile(filepath.Join(target, ".git", "drs", "git-drs.log"))
	require.NoError(t, err)
	require.Equal(t, 2, bytes.Count(contents, []byte(`msg="command failed"`)))
	require.Contains(t, string(contents), "entered fixture")
	require.Contains(t, string(contents), "invalid")
	_, err = os.Stat(filepath.Join(caller, ".git", "drs", "git-drs.log"))
	require.True(t, os.IsNotExist(err))
}
