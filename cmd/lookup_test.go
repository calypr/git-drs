package cmd_test

import (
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

	"github.com/calypr/git-drs/cmd"
	"github.com/calypr/git-drs/internal/resolver"
	"github.com/calypr/git-drs/internal/testutils"
	"github.com/stretchr/testify/require"
)

func TestLocalLookupCommands(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "false")
	testutils.SetupTestGitRepo(t)
	git := func(args ...string) {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	run := func(args ...string) error {
		cmd.RootCmd.SetArgs(args)
		// Each invocation should start with the same defaults as a new CLI process.
		command, err := cmd.RootCmd.ExecuteContextC(t.Context())
		command.SetContext(nil)
		for _, name := range []string{"remote", "checksum", "pretty"} {
			if flag := command.Flags().Lookup(name); flag != nil && flag.Changed {
				require.NoError(t, flag.Value.Set(flag.DefValue))
				flag.Changed = false
			}
		}
		return err
	}
	t.Cleanup(func() {
		cmd.RootCmd.SetArgs(nil)
		cmd.RootCmd.SetContext(nil)
	})
	payload := "mapped bytes"
	direct := "direct content"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	var discovery, metadata, downloads, bulk atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ga4gh/drs/v1/service-info":
			discovery.Add(1)
			fmt.Fprint(w, "{}")
		case "/index/bulk/hashes":
			bulk.Add(1)
			fmt.Fprint(w, `{"results":{}}`)
		case "/ga4gh/drs/v1/objects/A", "/ga4gh/drs/v1/objects/B", "/ga4gh/drs/v1/objects/nohash":
			metadata.Add(1)
			id := filepath.Base(r.URL.Path)
			data := payload
			if id == "B" {
				data = direct
			}
			sums := "[]"
			if id != "nohash" {
				sums = fmt.Sprintf(`[{"type":"sha-256","checksum":"%x"}]`, sha256.Sum256([]byte(data)))
			}
			fmt.Fprintf(w, `{"id":%q,"size":%d,"controlled_access":["/organization/org/project/p"],"checksums":%s,"access_methods":[{"type":"https","access_url":{"url":"http://%s/data/%s"}}]}`, id, len(data), sums, r.Host, id)
		case "/data/A", "/data/B":
			if r.Method == "GET" {
				downloads.Add(1)
			}
			data := payload
			if r.URL.Path == "/data/B" {
				data = direct
			}
			http.ServeContent(w, r, "data", time.Time{}, strings.NewReader(data))
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "map.tsv")
	missingHash := strings.Repeat("a", 64)
	mapping := "sha256\tdrs_uri\n" + digest + "\tdrs://127.0.0.1/A\n" + missingHash + "\tdrs://127.0.0.1/nohash\n"
	require.NoError(t, os.WriteFile(file, []byte(mapping), 0600))
	require.Error(t, run("lookup", "install", file))
	git("config", "drs.default-remote", "archive")
	for k, v := range map[string]string{"type": "local", "endpoint": server.URL, "organization": "org", "project": "p", "bucket": "files", "sha256-lookup": "unsupported"} {
		git("config", "drs.remote.archive."+k, v)
	}
	require.ErrorContains(t, run("lookup", "install", "--remote", "absent", file), "unknown remote")
	require.NoError(t, run("lookup", "install", file))
	require.Zero(t, discovery.Load())
	require.Zero(t, metadata.Load())

	t.Run("query", func(t *testing.T) {
		var err error
		out := testutils.CaptureStdout(t, func() { err = run("query", "--checksum", "--pretty", digest) })
		require.NoError(t, err)
		var obj struct{ ID string }
		require.NoError(t, json.Unmarshal([]byte(out), &obj))
		require.Equal(t, "A", obj.ID)
		require.ErrorContains(t, run("query", "--checksum", strings.Repeat("b", 64)), "no mapping")
		require.EqualValues(t, 1, metadata.Load())
		require.Zero(t, downloads.Load())
	})
	t.Run("unverifiable metadata warns without JSON", func(t *testing.T) {
		log, err := os.CreateTemp(t.TempDir(), "stderr")
		require.NoError(t, err)
		defer log.Close()
		old := os.Stderr
		os.Stderr = log
		defer func() { os.Stderr = old }()
		out := testutils.CaptureStdout(t, func() { err = run("query", "--checksum", missingHash) })
		require.NoError(t, err)
		require.Empty(t, out)
		warning, err := os.ReadFile(log.Name())
		require.NoError(t, err)
		require.Contains(t, string(warning), "Warning: server returned DRS object without SHA-256 hash")
		require.Zero(t, downloads.Load())
	})
	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", digest, len(payload))
	t.Run("smudge", func(t *testing.T) {
		input, err := os.CreateTemp(t.TempDir(), "pointer")
		require.NoError(t, err)
		defer input.Close()
		_, err = input.WriteString(pointer)
		require.NoError(t, err)
		_, err = input.Seek(0, 0)
		require.NoError(t, err)
		old := os.Stdin
		os.Stdin = input
		defer func() { os.Stdin = old }()
		out := testutils.CaptureStdout(t, func() { err = run("smudge", "--", "file.bin") })
		require.NoError(t, err)
		require.Equal(t, payload, out)
	})
	t.Run("placeholder miss bypasses installed digest", func(t *testing.T) {
		git("config", "lfs.storage", t.TempDir())
		require.NoError(t, os.WriteFile(".gitattributes", []byte("*.bin filter=drs -text\n"), 0600))
		placeholder := strings.Replace(pointer, "oid sha256:", "ext-0-gitdrsplaceholder sha256:"+digest+"\noid sha256:", 1)
		require.NoError(t, os.WriteFile("placeholder.bin", []byte(placeholder), 0600))
		git("add", ".gitattributes", "placeholder.bin")
		defer git("rm", "-f", "placeholder.bin")
		before := discovery.Load()
		require.ErrorContains(t, run("pull"), "no matching DRS record found for placeholder")
		require.Equal(t, before, discovery.Load())
		require.EqualValues(t, 2, bulk.Load())
	})
	t.Run("mixed pull", func(t *testing.T) {
		git("config", "lfs.storage", t.TempDir())
		require.NoError(t, os.WriteFile(".gitattributes", []byte("*.bin filter=drs -text\n"), 0600))
		uri := fmt.Sprintf("version https://calypr.github.io/spec/v1\noid drs://%s/B\nsize %d\n", strings.TrimPrefix(server.URL, "http://"), len(direct))
		require.NoError(t, os.WriteFile("mapped.bin", []byte(pointer), 0600))
		require.NoError(t, os.WriteFile("direct.bin", []byte(uri), 0600))
		git("add", ".gitattributes", "mapped.bin", "direct.bin")
		before := discovery.Load()
		require.NoError(t, run("pull"))
		require.Equal(t, before+1, discovery.Load())
		for name, want := range map[string]string{"mapped.bin": payload, "direct.bin": direct} {
			data, err := os.ReadFile(name)
			require.NoError(t, err)
			require.Equal(t, want, string(data))
		}
	})
	t.Run("Terra installation is offline and queries require credentials", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing.json"))
		require.NoError(t, os.WriteFile(file, []byte("sha256\tdrs_uri\n"+digest+"\tdrs://drs.anv0:A\n"), 0600))
		for _, kind := range []string{"terra", "ga4gh"} {
			for k, v := range map[string]string{"type": kind, "provider": "terra", "endpoint": "https://example.org", "drs-prefix": "drs.anv0", "hub-endpoint": "https://hub.example.org", "auth": "google-adc"} {
				git("config", "drs.remote.anvil."+k, v)
			}
			require.NoError(t, run("lookup", "install", "--remote", "anvil", file))
			require.ErrorIs(t, run("query", "--remote", "anvil", "--checksum", digest), resolver.ErrCredentials)
			git("config", "--unset", "drs.remote.anvil.hub-endpoint")
			require.ErrorIs(t, run("query", "--remote", "anvil", "--checksum", digest), resolver.ErrCredentials)
			require.ErrorContains(t, run("query", "--remote", "anvil", "--checksum=false", "A"), "requires a DRS client")
		}
	})
}
