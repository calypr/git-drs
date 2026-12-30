package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func buildTestBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "git-drs")
	build := exec.Command("go", "build", "-o", binary, ".")
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)
	return binary
}

func TestLookupCLI(t *testing.T) {
	binary := buildTestBinary(t)
	t.Setenv("PATH", filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "false")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Chdir(t.TempDir())
	payload := []byte("content from an ID-only service")
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	var discoveries, metadata, downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ga4gh/drs/v1/service-info":
			discoveries.Add(1)
			fmt.Fprint(w, "{}")
		case "/ga4gh/drs/v1/objects/AbC":
			metadata.Add(1)
			fmt.Fprintf(w, `{"id":"AbC","size":%d,"controlled_access":["/organization/org/project/p"],"checksums":[{"type":"sha-256","checksum":%q}],"access_methods":[{"type":"https","access_url":{"url":"http://%s/data"}}]}`, len(payload), digest, r.Host)
		case "/data":
			if r.Header.Get("Authorization") != "" {
				t.Error("credentials sent to payload")
			}
			if r.Method == "GET" {
				downloads.Add(1)
			}
			http.ServeContent(w, r, "data", time.Time{}, bytes.NewReader(payload))
		default:
			t.Errorf("unexpected request: %v", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	run := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Stdin = strings.NewReader(input)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		require.NoError(t, err, "%v: %s", args, stderr.String())
		return string(out)
	}
	run("", "git", "init", "-q")
	run("", "git", "config", "drs.default-remote", "archive")
	for key, value := range map[string]string{"type": "local", "endpoint": server.URL, "organization": "org", "project": "p", "bucket": "files", "sha256-lookup": "unsupported"} {
		run("", "git", "config", "drs.remote.archive."+key, value)
	}
	source := filepath.Join(t.TempDir(), "mapping.tsv")
	require.NoError(t, os.WriteFile(source, []byte("sha256\tdrs_uri\n"+digest+"\tdrs://127.0.0.1/AbC\n"), 0600))
	run("", binary, "lookup", "install", "--remote", "archive", source)
	require.Zero(t, discoveries.Load())
	require.Zero(t, metadata.Load())
	t.Setenv("GIT_DRS_DEBUG", "1")
	query := run("", binary, "query", "--checksum", "--pretty", "sha256:"+strings.ToUpper(digest))
	var obj struct{ ID string }
	require.NoError(t, json.Unmarshal([]byte(query), &obj))
	require.Equal(t, "AbC", obj.ID)
	require.Zero(t, downloads.Load())
	logData, err := os.ReadFile(".git/drs/git-drs.log")
	require.NoError(t, err)
	require.NotContains(t, string(logData), "/objects/AbC")
	require.NotContains(t, string(logData), digest)
	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", digest, len(payload))
	require.Equal(t, string(payload), run(pointer, binary, "smudge", "file.dat"))
	require.Equal(t, string(payload), run(pointer, binary, "smudge", "file.dat"))
	require.EqualValues(t, 2, discoveries.Load())
	require.EqualValues(t, 2, metadata.Load())
	require.EqualValues(t, 1, downloads.Load())

	// Force Git to invoke the long-running filter with an empty payload cache.
	require.NoError(t, os.Remove(filepath.Join(".git", "lfs", "objects", digest[:2], digest[2:4], digest)))
	require.NoError(t, os.WriteFile(".gitattributes", []byte("file.dat filter=drs\n"), 0644))
	run("", "git", "config", "filter.drs.process", "git-drs filter")
	run("", "git", "config", "filter.drs.required", "true")
	blob := strings.TrimSpace(run(pointer, "git", "hash-object", "-w", "--stdin"))
	require.Equal(t, string(payload), run("", "git", "cat-file", "--filters", "--path=file.dat", blob))
	require.EqualValues(t, 2, downloads.Load())
}
