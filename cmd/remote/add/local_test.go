package add

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gitconfig "github.com/calypr/git-drs/pkg/gitrepo/config"
	gitpaths "github.com/calypr/git-drs/pkg/gitrepo/paths"
	"github.com/calypr/git-drs/tests/testutils"
	"github.com/stretchr/testify/assert"
)

func TestAddLocalRemote(t *testing.T) {
	assert.NotNil(t, LocalCmd)
	assert.Equal(t, "local <remote-name> <url> <organization/project>", LocalCmd.Use)
	assert.NotNil(t, LocalCmd.Flag("username"))
	assert.NotNil(t, LocalCmd.Flag("password"))
	assert.NotNil(t, LocalCmd.Flag("bucket"))
	assert.Nil(t, LocalCmd.Flag("organization"))
	assert.Nil(t, LocalCmd.Flag("project"))
}

func TestResolveBucketScopeFromLocalServer(t *testing.T) {
	t.Run("rejects missing endpoint", func(t *testing.T) {
		_, err := resolveBucketScopeFromLocalServer(context.Background(), "", "", "", "org", "project", "")
		if err == nil || !strings.Contains(err.Error(), "missing API endpoint") {
			t.Fatalf("error = %v, want missing API endpoint", err)
		}
	})

	t.Run("matches project resource", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/data/buckets" {
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
			user, pass, ok := r.BasicAuth()
			if !ok || user != "drs-user" || pass != "drs-pass" {
				t.Fatalf("unexpected basic auth: ok=%v user=%q pass=%q", ok, user, pass)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"S3_BUCKETS":{"cbds":{"programs":["/organization/calypr/project/end_to_end_test"]}}}`))
		}))
		defer srv.Close()

		scope, err := resolveBucketScopeFromLocalServer(context.Background(), srv.URL, "drs-user", "drs-pass", "calypr", "end_to_end_test", "")
		if err != nil {
			t.Fatalf("resolveBucketScopeFromLocalServer returned error: %v", err)
		}
		if scope.Bucket != "cbds" {
			t.Fatalf("unexpected bucket: %+v", scope)
		}
	})
}

func TestLocalRemoteAddEnsuresInitialization(t *testing.T) {
	testutils.SetupTestGitRepo(t)
	localUsername = ""
	localPassword = ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/data/buckets" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"S3_BUCKETS":{"cbds":{"programs":["/organization/calypr/project/end_to_end_test"]}}}`))
	}))
	defer srv.Close()

	if err := LocalCmd.RunE(LocalCmd, []string{"origin", srv.URL, "calypr/end_to_end_test"}); err != nil {
		t.Fatalf("LocalCmd.RunE returned error: %v", err)
	}

	if _, err := os.Stat(gitpaths.DRSDir); err != nil {
		t.Fatalf("expected %s to exist: %v", gitpaths.DRSDir, err)
	}

	filterProcess, err := gitconfig.String("filter.drs.process")
	if err != nil {
		t.Fatalf("GetGitConfigString(filter.drs.process): %v", err)
	}
	if filterProcess != "git-drs filter" {
		t.Fatalf("unexpected filter.drs.process: %q", filterProcess)
	}
	filterClean, err := gitconfig.String("filter.drs.clean")
	if err != nil {
		t.Fatalf("GetGitConfigString(filter.drs.clean): %v", err)
	}
	if filterClean != "git-drs clean -- %f" {
		t.Fatalf("unexpected filter.drs.clean: %q", filterClean)
	}
	filterSmudge, err := gitconfig.String("filter.drs.smudge")
	if err != nil {
		t.Fatalf("GetGitConfigString(filter.drs.smudge): %v", err)
	}
	if filterSmudge != "git-drs smudge -- %f" {
		t.Fatalf("unexpected filter.drs.smudge: %q", filterSmudge)
	}

	preCommit, err := os.ReadFile(filepath.Join(".git", "hooks", "pre-commit"))
	if err != nil {
		t.Fatalf("read pre-commit hook: %v", err)
	}
	if string(preCommit) == "" {
		t.Fatalf("expected pre-commit hook to be installed")
	}
}
