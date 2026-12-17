package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "git-drs")
	build := exec.Command("go", "build", "-o", binary, ".")
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)
	return binary
}

func TestVersionOutsideRepository(t *testing.T) {
	binary := buildTestBinary(t)
	dir := t.TempDir()
	command := exec.Command(binary, "version")
	command.Dir = dir
	// Prevent an inherited Git environment from pointing at a repository.
	command.Env = append(os.Environ(), "GIT_DIR=", "GIT_WORK_TREE=", "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	require.NoError(t, err, "%s", stderr.String())
	require.Empty(t, stderr.String())
	require.Regexp(t, `^git-drs \S+\n$`, string(output))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "version should not create repository or log files")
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
