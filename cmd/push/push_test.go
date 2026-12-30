package push

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/git"

	"github.com/calypr/git-drs/tests/testutils"
	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPushUploadOptionsUseRepositorySettings(t *testing.T) {
	testutils.SetupTestGitRepo(t)
	require.NoError(t, git.SetConfig(map[string]string{
		"lfs.concurrenttransfers": "7",
		"drs.multipart-threshold": "10",
	}))
	options, err := pushUploadOptions(t.Context(), drs.Gen3ServerType, true)
	require.NoError(t, err)
	require.Equal(t, 7, options.Tuning.UploadConcurrency)
	require.Equal(t, int64(10*1024*1024), options.Tuning.MultiPartThreshold)
	require.True(t, options.Tuning.ForceUpload)
	require.True(t, filepath.IsAbs(options.WorktreeRoot))
	require.True(t, filepath.IsAbs(options.ObjectsRoot))
	require.True(t, filepath.IsAbs(options.DRSObjectsRoot))

	local, err := pushUploadOptions(t.Context(), drs.LocalServerType, false)
	require.NoError(t, err)
	require.Equal(t, 1, local.Tuning.UploadConcurrency)
	require.False(t, local.Tuning.ForceUpload)
}

func TestPushCmdArgs(t *testing.T) {
	// Test with no arguments (valid)
	err := Cmd.Args(Cmd, []string{})
	assert.NoError(t, err)

	// Test with 1 argument (valid)
	err = Cmd.Args(Cmd, []string{"origin"})
	assert.NoError(t, err)

	// Test with multiple arguments (invalid)
	err = Cmd.Args(Cmd, []string{"origin", "extra"})
	assert.Error(t, err)
}

func TestPushRun_LoadConfigError(t *testing.T) {
	_ = testutils.SetupTestGitRepo(t)
	// Don't create config, should fail to load

	err := Cmd.RunE(Cmd, []string{})
	assert.Error(t, err)
}

func TestPushRun_DefaultRemoteError(t *testing.T) {
	tmpDir := testutils.SetupTestGitRepo(t)
	// Create config with no remotes and no default
	testutils.CreateTestConfig(t, tmpDir, &drs.Config{})

	err := Cmd.RunE(Cmd, []string{})
	assert.Error(t, err)
}

func TestPushRun_ReadOnlyTerraRemoteExplainsWhatWasNotPushed(t *testing.T) {
	tmpDir := testutils.SetupTestGitRepo(t)
	testutils.CreateTestConfig(t, tmpDir, &drs.Config{
		DefaultRemote: "anvil",
		Remotes: map[drs.Remote]drs.RemoteSelect{
			"anvil": {Terra: &drs.TerraRemote{
				Endpoint: "https://data.terra.bio",
				Mode:     "read-only",
			}},
		},
	})

	err := Cmd.RunE(Cmd, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, `remote "anvil" is read-only`)
	assert.ErrorContains(t, err, "cannot upload files to Terra")
	assert.ErrorContains(t, err, "no files were uploaded")
	assert.ErrorContains(t, err, "do not need to back out a commit")
	assert.ErrorContains(t, err, "ordinary git push to a Git remote")
	assert.ErrorContains(t, err, "pushes only Git metadata")
}

func TestPushPublishesBucketThenSyfonThenGit(t *testing.T) {
	for _, mode := range []string{"single", "multipart", "retarget", "wrong completion target", "recheck acknowledged tip"} {
		t.Run(mode, func(t *testing.T) {
			testPushPublicationOrder(t, mode)
		})
	}
}

func testPushPublicationOrder(t *testing.T, mode string) {
	t.Helper()
	recheck := mode == "recheck acknowledged tip"
	multipart := mode != "single" && !recheck
	retarget := mode == "retarget" || mode == "wrong completion target"
	payload := "expected object"
	if multipart {
		payload = strings.Repeat("p", 1<<20)
	}
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	targetKey := oid
	if retarget {
		targetKey = "new-key"
		oldForce := pushForceUpload
		pushForceUpload = true
		t.Cleanup(func() { pushForceUpload = oldForce })
	}
	remote := t.TempDir()
	var uploads, registrations atomic.Int32
	var bucketComplete atomic.Bool
	var registered, published atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/index/bulk/sha256/missing":
			if retarget || registered.Load() {
				fmt.Fprint(w, `{"checked":1,"missing_sha256":[]}`)
			} else {
				fmt.Fprintf(w, `{"checked":1,"missing_sha256":[%q]}`, oid)
			}
		case r.URL.Path == "/index/bulk/hashes":
			if retarget {
				fmt.Fprintf(w, `{"results":{%q:[{"did":"existing-did","size":%d,"hashes":{"sha256":%q},"controlled_access":["/organization/org/project/proj"],"access_methods":[{"type":"s3","access_url":{"url":"s3://bucket/old-key"}}]}]}}`, oid, len(payload), oid)
			} else {
				fmt.Fprint(w, `{"results":{}}`)
			}
		case strings.HasPrefix(r.URL.Path, "/data/upload/") && !multipart:
			assert.Equal(t, oid, r.URL.Query().Get("key"))
			assert.Equal(t, "org", r.URL.Query().Get("organization"))
			assert.Equal(t, "proj", r.URL.Query().Get("project"))
			fmt.Fprintf(w, `{"url":"http://%s/bucket-upload"}`, r.Host)
		case r.URL.Path == "/data/multipart/init" && multipart:
			var request map[string]string
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			assert.Empty(t, request["guid"])
			assert.Equal(t, "/"+targetKey, request["key"])
			assert.Equal(t, "org", request["organization"])
			assert.Equal(t, "proj", request["project"])
			fmt.Fprint(w, `{"uploadId":"test-upload","guid":"server-guid"}`)
		case r.URL.Path == "/data/multipart/upload" && multipart:
			fmt.Fprintf(w, `{"presigned_url":"http://%s/bucket-upload"}`, r.Host)
		case r.URL.Path == "/data/multipart/complete" && multipart:
			assert.EqualValues(t, 1, uploads.Load())
			bucketComplete.Store(true)
			key := targetKey
			if mode == "wrong completion target" {
				key = "old-key"
			}
			fmt.Fprintf(w, `{"object_url":"s3://bucket/%s"}`, key)
		case r.URL.Path == "/bucket-upload":
			got, err := io.ReadAll(r.Body)
			if r.Method != http.MethodPut || err != nil || string(got) != payload {
				t.Errorf("unexpected bucket request %s, bytes %d, error %v", r.Method, len(got), err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			uploads.Add(1)
			if !multipart {
				bucketComplete.Store(true)
			}
			w.Header().Set("ETag", `"test-etag"`)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/index/bulk":
			assert.True(t, bucketComplete.Load(), "Syfon registered metadata before the bucket upload completed")
			_, err := os.Stat(filepath.Join(remote, "refs", "heads", "main"))
			if published.Load() {
				assert.NoError(t, err, "repair must run against the already published Git branch")
			} else {
				assert.True(t, os.IsNotExist(err), "Git branch is already published")
			}
			if registrations.Add(1) == 1 && !retarget {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{"detail":"temporary registration outage"}`)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			registered.Store(true)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(body)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	repo := testutils.SetupTestGitRepo(t)
	t.Setenv("DATA_CLIENT_CACHE_DIR", t.TempDir())
	runPushGit(t, remote, "init", "--bare")
	runPushGit(t, repo, "symbolic-ref", "HEAD", "refs/heads/main")
	runPushGit(t, repo, "remote", "add", "origin", remote)
	runPushGit(t, repo, "config", "drs.multipart-threshold", "1")
	testutils.CreateTestConfig(t, repo, &drs.Config{
		Remotes: map[drs.Remote]drs.RemoteSelect{
			"origin": {Local: &drs.LocalRemote{
				BaseURL: server.URL, Organization: "org", ProjectID: "proj", Bucket: "bucket",
			}},
		},
	})
	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(payload))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "data.bin"), []byte(pointer), 0600))
	runPushGit(t, repo, "add", "data.bin")
	runPushGit(t, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "-m", "Add pointer")
	runPushGit(t, repo, "push", "--no-verify", "origin", "HEAD:refs/git-drs/synced/heads/main")
	legacyRefs := runPushGit(t, repo, "ls-remote", "origin")

	if !retarget {
		err := Cmd.RunE(Cmd, []string{"origin"})
		require.ErrorContains(t, err, "required payload")
		assert.ErrorContains(t, err, oid)
		assert.ErrorContains(t, err, "data.bin")
		assert.EqualValues(t, 0, registrations.Load())
		assert.Equal(t, legacyRefs, runPushGit(t, repo, "ls-remote", "origin"))
	}

	cache := filepath.Join(repo, ".git", "lfs", "objects", oid[:2], oid[2:4], oid)
	require.NoError(t, os.MkdirAll(filepath.Dir(cache), 0o755))
	require.NoError(t, os.WriteFile(cache, []byte(payload), 0600))
	if retarget {
		methods := []drsapi.AccessMethod{{Type: "s3", AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/" + targetKey}}}
		require.NoError(t, record.WriteObject(filepath.Join(repo, ".git", "drs", "lfs", "objects"), &drsapi.DrsObject{
			Id: "existing-did", Size: int64(len(payload)), AccessMethods: &methods,
			Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}},
		}, oid))
		err := Cmd.RunE(Cmd, []string{"origin"})
		if mode == "wrong completion target" {
			require.ErrorContains(t, err, "multipart completion did not confirm")
			assert.EqualValues(t, 0, registrations.Load())
			assert.Equal(t, legacyRefs, runPushGit(t, repo, "ls-remote", "origin"))
		} else {
			require.NoError(t, err)
			assert.EqualValues(t, 1, registrations.Load())
			assert.Contains(t, runPushGit(t, repo, "ls-remote", "origin"), "refs/heads/main")
		}
		assert.EqualValues(t, 1, uploads.Load())
		return
	}
	require.ErrorContains(t, Cmd.RunE(Cmd, []string{"origin"}), "bulk register failed")
	assert.EqualValues(t, 1, uploads.Load())
	assert.Equal(t, legacyRefs, runPushGit(t, repo, "ls-remote", "origin"))

	require.NoError(t, os.Remove(cache))
	require.NoError(t, Cmd.RunE(Cmd, []string{"origin"}))
	assert.EqualValues(t, 1, uploads.Load())
	assert.EqualValues(t, 2, registrations.Load())
	refs := runPushGit(t, repo, "ls-remote", "origin")
	assert.Contains(t, refs, "refs/heads/main")
	assert.Regexp(t, `refs/git-drs/synced-v2/[a-f0-9]{64}/heads/main`, refs)
	if !recheck {
		return
	}
	published.Store(true)

	require.NoError(t, Cmd.RunE(Cmd, []string{"origin"}))
	assert.EqualValues(t, 1, uploads.Load())
	assert.EqualValues(t, 2, registrations.Load())

	registered.Store(false)
	bucketComplete.Store(false)
	err := Cmd.RunE(Cmd, []string{"origin"})
	require.ErrorContains(t, err, "required payload")
	assert.ErrorContains(t, err, "data.bin")
	assert.Equal(t, refs, runPushGit(t, repo, "ls-remote", "origin"))

	require.NoError(t, os.WriteFile(cache, []byte(payload), 0600))
	require.NoError(t, Cmd.RunE(Cmd, []string{"origin"}))
	assert.EqualValues(t, 2, uploads.Load())
	assert.EqualValues(t, 3, registrations.Load())
	assert.Equal(t, refs, runPushGit(t, repo, "ls-remote", "origin"))
}
