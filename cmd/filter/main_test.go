package filter

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	gitcache "github.com/calypr/git-drs/pkg/gitrepo/cache"
	"github.com/calypr/git-drs/pkg/transfer/download"

	"github.com/calypr/git-drs/pkg/drs/connection"
	"github.com/calypr/git-drs/pkg/drs/terra"
	internalfilter "github.com/calypr/git-drs/pkg/gitrepo/filter"
)

type recordingResolver struct {
	accessURL string
	drsURI    string
}

func (r *recordingResolver) GetObject(_ context.Context, drsURI string) (*terra.ResolvedObject, error) {
	r.drsURI = drsURI
	return &terra.ResolvedObject{
		Size:          13,
		AccessMethods: []terra.AccessMethod{{AccessID: "access-1"}},
	}, nil
}

func (r *recordingResolver) GetAccess(context.Context, string, string) (*terra.ResolvedAccess, error) {
	return &terra.ResolvedAccess{URL: r.accessURL}, nil
}

func TestSmudgeHandlerUsesTerraResolver(t *testing.T) {
	t.Setenv("GIT_DRS_SKIP_SMUDGE", "false")
	payload := []byte("terra payload")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	repo := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = repo
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	r := &recordingResolver{accessURL: server.URL}
	ctx := &connection.Connection{}
	objectsRoot, err := gitcache.ResolveObjectsRoot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	handler := makeSmudgeHandlerWithRoot(ctx, r, objectsRoot, slog.New(slog.NewTextHandler(io.Discard, nil)), download.Options{})
	pointer := "version https://calypr.github.io/spec/v1\noid drs://example.org/object-1\nsize 13\n"
	var output bytes.Buffer
	if err := handler(context.Background(), internalfilter.FilterRequest{Pathname: "data.bin"}, bytes.NewBufferString(pointer), &output); err != nil {
		t.Fatalf("smudge handler: %v", err)
	}
	if got, want := output.String(), string(payload); got != want {
		t.Fatalf("smudged content = %q, want %q", got, want)
	}
	if got, want := r.drsURI, "drs://example.org/object-1"; got != want {
		t.Fatalf("resolver DRS URI = %q, want %q", got, want)
	}
}
