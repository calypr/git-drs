package smudge

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
	"github.com/calypr/git-drs/tests/testutils"
	"github.com/stretchr/testify/require"
)

func TestRunSmudgeWithoutRemote(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	t.Setenv("GIT_DRS_SKIP_SMUDGE", "false")
	testutils.SetupTestGitRepo(t)

	payload := []byte("cached bytes")
	oid := fmt.Sprintf("%x", sha256.Sum256(payload))
	ptr := []byte(pointer.FormatLFS(oid, int64(len(payload))))
	objectsRoot, err := cache.ResolveObjectsRoot(t.Context())
	require.NoError(t, err)
	cachePath, err := cache.ObjectPath(objectsRoot, oid)
	require.NoError(t, err)
	checkSmudge(t, ptr, ptr)
	_, err = os.Stat(filepath.Dir(cachePath))
	require.ErrorIs(t, err, os.ErrNotExist, "a cache miss without a remote should leave the cache untouched")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o755))
	require.NoError(t, os.WriteFile(cachePath, payload, 0o600))
	checkSmudge(t, ptr, payload)

	t.Setenv("GIT_DRS_SKIP_SMUDGE", "true")
	checkSmudge(t, ptr, ptr)
}

func checkSmudge(t *testing.T, pointer, want []byte) {
	t.Helper()
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe stdin: %v", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe stdout: %v", err)
	}
	origStdin := os.Stdin
	origStdout := os.Stdout
	os.Stdin = inR
	os.Stdout = outW
	defer func() {
		os.Stdin = origStdin
		os.Stdout = origStdout
		_ = inR.Close()
		_ = outR.Close()
		_ = inW.Close()
		_ = outW.Close()
	}()

	if _, err := inW.Write(pointer); err != nil {
		t.Fatalf("write stdin pointer: %v", err)
	}
	_ = inW.Close()

	if err := runSmudge(Cmd, []string{filepath.Join("data", "source.txt")}); err != nil {
		t.Fatalf("runSmudge returned error: %v", err)
	}
	_ = outW.Close()

	got, err := io.ReadAll(outR)
	if err != nil {
		t.Fatalf("read smudge output: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("smudge output mismatch:\n got: %q\nwant: %q", got, want)
	}
}
