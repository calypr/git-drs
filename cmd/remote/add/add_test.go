package add

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calypr/git-drs/pkg/drs/config"
	gitconfig "github.com/calypr/git-drs/pkg/gitrepo/config"

	"github.com/calypr/git-drs/tests/testutils"
	syconf "github.com/calypr/syfon/client/config"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddCmd(t *testing.T) {
	assert.Equal(t, "add", Cmd.Use)
	assert.NotEmpty(t, Cmd.Short)
}

func TestGen3Cmd(t *testing.T) {
	assert.Equal(t, "gen3 [remote-name] <organization/project>", Gen3Cmd.Use)
	assert.Empty(t, Gen3Cmd.Deprecated)
	assert.False(t, Gen3Cmd.Hidden)
}

func TestGen3CmdReusesStoredBearerProfile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	testutils.SetupTestGitRepo(t)
	previousToken, previousSmudge := fenceToken, noSkipSmudge
	t.Cleanup(func() {
		fenceToken, noSkipSmudge = previousToken, previousSmudge
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/data/buckets" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("expected an authenticated bucket lookup")
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"S3_BUCKETS":{"test-bucket":{"programs":["/organization/org/project/project"]}}}`))
	}))
	defer server.Close()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": server.URL,
		"iat": time.Now().Add(-time.Minute).Unix(),
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte("fixture signing key"))
	require.NoError(t, err)

	fenceToken, noSkipSmudge = token, true
	require.NoError(t, Gen3Cmd.RunE(Gen3Cmd, []string{"org/project"}))
	fenceToken = ""
	require.NoError(t, Gen3Cmd.RunE(Gen3Cmd, []string{config.ORIGIN, "org/project"}))

	profile, err := syconf.NewConfigure(nil).Load(config.ORIGIN)
	require.NoError(t, err)
	assert.Equal(t, token, profile.AccessToken)
	skipSmudge, err := gitconfig.String("drs.skipsmudge")
	require.NoError(t, err)
	assert.Equal(t, "false", skipSmudge)
}
