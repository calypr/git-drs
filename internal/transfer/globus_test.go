package transfer

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/calypr/git-drs/internal/globusauth"
	"github.com/calypr/git-drs/internal/remoteruntime"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

type fakeGlobusClient struct {
	batches [][]globusauth.TransferItem
	waitErr error
	onWait  func(string) error
}

func newGlobusTestRoots(t *testing.T) (string, string) {
	t.Helper()
	repo := t.TempDir()
	return repo, filepath.Join(repo, ".git", "lfs", "objects")
}

func (f *fakeGlobusClient) SubmitTransferItems(_ context.Context, _, _ string, items []globusauth.TransferItem, _ string) (string, error) {
	f.batches = append(f.batches, items)
	return fmt.Sprintf("task-%d", len(f.batches)), nil
}
func (f *fakeGlobusClient) WaitForTask(_ context.Context, taskID string, _ time.Duration) error {
	if f.waitErr != nil {
		return f.waitErr
	}
	if f.onWait != nil {
		return f.onWait(taskID)
	}
	return nil
}
func (*fakeGlobusClient) Close() error { return nil }

func TestParseGlobusURL(t *testing.T) {
	loc, err := parseGlobusURL("globus://01234567-89ab-cdef-0123-456789abcdef/data/sample.bam")
	if err != nil {
		t.Fatalf("parseGlobusURL returned error: %v", err)
	}
	if loc.Collection != "01234567-89ab-cdef-0123-456789abcdef" {
		t.Fatalf("collection = %q", loc.Collection)
	}
	if loc.Path != "/data/sample.bam" {
		t.Fatalf("path = %q", loc.Path)
	}
}

func TestParseGlobusURLRejectsMissingPath(t *testing.T) {
	if _, err := parseGlobusURL("globus://collection-only"); err == nil {
		t.Fatal("expected missing path to fail")
	}
}

func TestParseGlobusURLRejectsDecodedTraversalAndUserinfo(t *testing.T) {
	for _, raw := range []string{
		"globus://collection/%2e%2e/secret",
		"globus://collection/%2E%2E/secret",
		"globus://collection/%2f..%2fsecret",
		"globus://user:password@collection/path",
		"globus://collection/path%5Csecret",
	} {
		if _, err := parseGlobusURL(raw); err == nil {
			t.Fatalf("parseGlobusURL accepted unsafe URL %q", raw)
		}
	}
}

func TestGlobusDestinationForCachePathRequiresCollection(t *testing.T) {
	t.Setenv(globusDestCollectionEnv, "")
	if _, err := globusDestinationForCachePath(context.Background(), nil, "source", filepath.Join(".git", "drs", "objects", "aa")); err == nil {
		t.Fatal("expected missing destination collection to fail")
	}
}

func TestGlobusDestinationForCachePathUsesLFSCachePath(t *testing.T) {
	t.Setenv(globusDestCollectionEnv, "dest-collection")
	repo, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	objectsRoot := filepath.Join(repo, ".git", "lfs", "objects")
	cachePath := filepath.Join(objectsRoot, "aa", "bb")
	loc, err := globusDestinationForCachePath(context.Background(), nil, "source", cachePath, objectsRoot, repo)
	if err != nil {
		t.Fatalf("globusDestinationForCachePath returned error: %v", err)
	}
	if loc.Collection != "dest-collection" {
		t.Fatalf("collection = %q", loc.Collection)
	}
	wantSuffix := "/.git/lfs/objects/aa/bb"
	if loc.Path != wantSuffix {
		t.Fatalf("path = %q, want %q", loc.Path, wantSuffix)
	}
}

func TestGlobusDestinationForCachePathRejectsNonCachePath(t *testing.T) {
	t.Setenv(globusDestCollectionEnv, "dest-collection")
	repo, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	objectsRoot := filepath.Join(repo, ".git", "lfs", "objects")
	for _, destination := range []string{"file.bin", filepath.Join(t.TempDir(), ".git", "lfs", "objects", "aa")} {
		if _, err := globusDestinationForCachePath(context.Background(), nil, "source", destination, objectsRoot, repo); err == nil {
			t.Fatalf("expected destination %q to be rejected", destination)
		}
	}
}

func TestGlobusDestinationForCachePathRejectsExternalCanonicalStorage(t *testing.T) {
	t.Setenv(globusDestCollectionEnv, "dest-collection")
	repo := t.TempDir()
	externalObjects := filepath.Join(t.TempDir(), "lfs", "objects")
	cachePath := filepath.Join(externalObjects, "aa", "bb", strings.Repeat("a", 64))
	if _, err := globusDestinationForCachePath(context.Background(), nil, "source", cachePath, externalObjects, repo); err == nil {
		t.Fatal("expected Globus mapping to reject storage outside repository anchor")
	}
}

func TestGlobusDestinationUsesSourceRouteAndRepositoryPath(t *testing.T) {
	t.Setenv(globusDestCollectionEnv, "")
	ctx := &remoteruntime.GitContext{
		GlobusCollections:      map[string]string{"source-a": "destination-west"},
		GlobusDestinationPaths: map[string]string{"destination-west": "/projects/research/repository"},
	}
	repo, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	objectsRoot := filepath.Join(repo, ".git", "lfs", "objects")
	loc, err := globusDestinationForCachePath(context.Background(), ctx, "SOURCE-A", filepath.Join(objectsRoot, "aa", "bb"), objectsRoot, repo)
	if err != nil {
		t.Fatal(err)
	}
	if loc.Collection != "destination-west" || loc.Path != "/projects/research/repository/.git/lfs/objects/aa/bb" {
		t.Fatalf("destination = %+v", loc)
	}
}

func TestGlobusDestinationEnforcesSharedSourceConstraint(t *testing.T) {
	t.Setenv(globusDestCollectionEnv, "")
	ctx := &remoteruntime.GitContext{
		AllowedGlobusSources:     []string{"source-a"},
		GlobusDefaultDestination: "destination",
	}
	if _, _, err := resolveGlobusDestination(ctx, "source-b"); err == nil || !strings.Contains(err.Error(), "source_collection_disallowed") {
		t.Fatalf("unexpected error: %v", err)
	}
	if destination, _, err := resolveGlobusDestination(ctx, "SOURCE-A"); err != nil || destination != "destination" {
		t.Fatalf("allowed source: destination=%q error=%v", destination, err)
	}
}

func TestNormalizeGlobusRepositoryPathRejectsTraversal(t *testing.T) {
	for _, value := range []string{"relative/path", "/repo/../other", `C:\\repo`} {
		if _, err := normalizeGlobusRepositoryPath(value); err == nil {
			t.Fatalf("expected %q to fail", value)
		}
	}
}

func TestIsGlobusURL(t *testing.T) {
	if !isGlobusURL("globus://collection/path") {
		t.Fatal("expected globus URL")
	}
	if isGlobusURL("https://example.test/path") || isGlobusURL(os.DevNull) {
		t.Fatal("expected non-globus URL to be rejected")
	}
}

func TestDownloadGlobusBatchGroupsCompatibleFiles(t *testing.T) {
	repo, objectsRoot := newGlobusTestRoots(t)
	t.Setenv(globusDestCollectionEnv, "destination")
	fake := &fakeGlobusClient{}
	old := newGlobusClient
	newGlobusClient = func(context.Context) (globusClient, error) { return fake, nil }
	t.Cleanup(func() { newGlobusClient = old })
	payloads := make(map[string][]byte)
	var downloads []GlobusDownload
	for i, source := range []string{"source-a", "source-a", "source-b"} {
		payload := []byte(fmt.Sprintf("file-%d", i))
		sum := fmt.Sprintf("%x", sha256.Sum256(payload))
		cachePath := filepath.Join(objectsRoot, sum[:2], sum[2:4], sum)
		sourcePath := fmt.Sprintf("/file-%d", i)
		payloads[sourcePath] = payload
		obj := &drsapi.DrsObject{Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: sum}}}
		downloads = append(downloads, GlobusDownload{OID: sum, CachePath: cachePath, Object: obj, AccessURL: "globus://" + source + sourcePath, ObjectsRoot: objectsRoot, RepositoryRoot: repo})
	}
	fake.onWait = func(string) error {
		for _, item := range fake.batches[len(fake.batches)-1] {
			if err := os.WriteFile(filepath.Join(repo, item.DestinationPath), payloads[item.SourcePath], 0o644); err != nil {
				return err
			}
		}
		return nil
	}
	downloads = append(downloads, downloads[0])
	if err := DownloadGlobusBatch(t.Context(), nil, downloads); err != nil {
		t.Fatal(err)
	}
	if len(fake.batches) != 2 {
		t.Fatalf("submitted %d batches, want 2", len(fake.batches))
	}
	items := 0
	for _, batch := range fake.batches {
		items += len(batch)
	}
	if items != 3 {
		t.Fatalf("submitted %d transfer items, want 3 unique cache destinations", items)
	}
}

func TestDownloadGlobusBatchMockTransferE2E(t *testing.T) {
	repo, objectsRoot := newGlobusTestRoots(t)
	t.Setenv(globusDestCollectionEnv, "")

	const (
		sourceCollection      = "source-collection"
		destinationCollection = "destination-collection"
		collectionRoot        = "/ci/git-drs/repo"
		sourcePath            = "/fixtures/payload.txt"
	)
	payload := []byte("mock Globus payload\n")
	oid := fmt.Sprintf("%x", sha256.Sum256(payload))
	cachePath := filepath.Join(objectsRoot, oid[:2], oid[2:4], oid)

	fake := &fakeGlobusClient{}
	fake.onWait = func(taskID string) error {
		if taskID != "task-1" || len(fake.batches) != 1 || len(fake.batches[0]) != 1 {
			return fmt.Errorf("unexpected mock Globus task state")
		}
		item := fake.batches[0][0]
		if item.SourcePath != sourcePath {
			return fmt.Errorf("mock Globus source = %s, want %s", item.SourcePath, sourcePath)
		}
		rel, ok := strings.CutPrefix(item.DestinationPath, collectionRoot+"/")
		if !ok {
			return fmt.Errorf("destination %s is outside collection root %s", item.DestinationPath, collectionRoot)
		}
		destination := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return err
		}
		return os.WriteFile(destination, payload, 0o644)
	}
	oldClientFactory := newGlobusClient
	newGlobusClient = func(context.Context) (globusClient, error) { return fake, nil }
	t.Cleanup(func() { newGlobusClient = oldClientFactory })

	drsCtx := &remoteruntime.GitContext{
		GlobusDestinationPaths:   map[string]string{destinationCollection: collectionRoot},
		GlobusDefaultDestination: destinationCollection,
	}
	downloads := []GlobusDownload{
		{
			OID:       oid,
			CachePath: cachePath,
			Object: &drsapi.DrsObject{
				Size:      int64(len(payload)),
				Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}},
			},
			AccessURL:      "globus://" + sourceCollection + sourcePath,
			ObjectsRoot:    objectsRoot,
			RepositoryRoot: repo,
		},
	}

	if err := DownloadGlobusBatch(t.Context(), drsCtx, downloads); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("cache payload = %q, want %q", got, payload)
	}
}

func TestDownloadGlobusBatchPreservesExistingFilesOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		waitErr error
		corrupt bool
	}{
		{name: "task failure", waitErr: fmt.Errorf("transfer failed")},
		{name: "verification failure", corrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, objectsRoot := newGlobusTestRoots(t)
			t.Setenv(globusDestCollectionEnv, "destination")
			fake := &fakeGlobusClient{waitErr: tc.waitErr}
			old := newGlobusClient
			newGlobusClient = func(context.Context) (globusClient, error) { return fake, nil }
			t.Cleanup(func() { newGlobusClient = old })

			var downloads []GlobusDownload
			for i := range 2 {
				payload := []byte(fmt.Sprintf("file-%d", i))
				sum := fmt.Sprintf("%x", sha256.Sum256(payload))
				cachePath := filepath.Join(objectsRoot, sum[:2], sum[2:4], sum)
				if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cachePath, payload, 0o644); err != nil {
					t.Fatal(err)
				}
				obj := &drsapi.DrsObject{Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: sum}}}
				downloads = append(downloads, GlobusDownload{OID: sum, CachePath: cachePath, Object: obj, AccessURL: "globus://source/file", ObjectsRoot: objectsRoot, RepositoryRoot: repo})
			}

			if tc.corrupt {
				fake.onWait = func(string) error {
					for i, item := range fake.batches[0] {
						payload := fmt.Sprintf("file-%d", i)
						if i == 1 {
							payload = "broken"
						}
						if err := os.WriteFile(filepath.Join(repo, item.DestinationPath), []byte(payload), 0o644); err != nil {
							return err
						}
					}
					return nil
				}
			}

			if err := DownloadGlobusBatch(t.Context(), nil, downloads); err == nil {
				t.Fatal("expected batch failure")
			}
			for i, download := range downloads {
				got, err := os.ReadFile(download.CachePath)
				if err != nil || string(got) != fmt.Sprintf("file-%d", i) {
					t.Fatalf("existing cache at %s changed: %q, %v", download.CachePath, got, err)
				}
			}
		})
	}
}
