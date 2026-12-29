package download

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/calypr/git-drs/pkg/transfer/globus"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

type fakeGlobusClient struct {
	batches [][]globus.TransferItem
	waitErr error
	onWait  func(string) error
}

func newGlobusTestRoots(t *testing.T) (string, string) {
	t.Helper()
	repo := t.TempDir()
	return repo, filepath.Join(repo, ".git", "lfs", "objects")
}

func (f *fakeGlobusClient) SubmitTransferItems(_ context.Context, _, _ string, items []globus.TransferItem, _ string) (string, error) {
	f.batches = append(f.batches, items)
	return fmt.Sprintf("task-%d", len(f.batches)), nil
}
func (f *fakeGlobusClient) WaitForTask(_ context.Context, taskID string, _ time.Duration) error {
	if f.onWait != nil {
		if err := f.onWait(taskID); err != nil {
			return err
		}
	}
	return f.waitErr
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
	if _, err := globusDestinationForCachePath(context.Background(), Options{}, "source", filepath.Join(".git", "drs", "objects", "aa")); err == nil {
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
	loc, err := globusDestinationForCachePath(context.Background(), Options{LFSObjectsRoot: objectsRoot, RepositoryRoot: repo}, "source", cachePath)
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
		if _, err := globusDestinationForCachePath(context.Background(), Options{LFSObjectsRoot: objectsRoot, RepositoryRoot: repo}, "source", destination); err == nil {
			t.Fatalf("expected destination %q to be rejected", destination)
		}
	}
}

func TestGlobusDestinationForCachePathRejectsExternalCanonicalStorage(t *testing.T) {
	t.Setenv(globusDestCollectionEnv, "dest-collection")
	repo := t.TempDir()
	externalObjects := filepath.Join(t.TempDir(), "lfs", "objects")
	cachePath := filepath.Join(externalObjects, "aa", "bb", strings.Repeat("a", 64))
	if _, err := globusDestinationForCachePath(context.Background(), Options{LFSObjectsRoot: externalObjects, RepositoryRoot: repo}, "source", cachePath); err == nil {
		t.Fatal("expected Globus mapping to reject storage outside repository anchor")
	}
}

func TestGlobusDestinationUsesSourceRouteAndRepositoryPath(t *testing.T) {
	t.Setenv(globusDestCollectionEnv, "")
	ctx := Options{
		GlobusCollections:      map[string]string{"source-a": "destination-west"},
		GlobusDestinationPaths: map[string]string{"destination-west": "/projects/research/repository"},
	}
	repo, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	objectsRoot := filepath.Join(repo, ".git", "lfs", "objects")
	ctx.LFSObjectsRoot, ctx.RepositoryRoot = objectsRoot, repo
	loc, err := globusDestinationForCachePath(context.Background(), ctx, "SOURCE-A", filepath.Join(objectsRoot, "aa", "bb"))
	if err != nil {
		t.Fatal(err)
	}
	if loc.Collection != "destination-west" || loc.Path != "/projects/research/repository/.git/lfs/objects/aa/bb" {
		t.Fatalf("destination = %+v", loc)
	}
}

func TestGlobusDestinationEnforcesSharedSourceConstraint(t *testing.T) {
	t.Setenv(globusDestCollectionEnv, "")
	ctx := Options{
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
		downloads = append(downloads, GlobusDownload{OID: sum, CachePath: cachePath, Object: obj, AccessURL: "globus://" + source + sourcePath})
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
	if err := DownloadGlobusBatch(t.Context(), Options{LFSObjectsRoot: objectsRoot, RepositoryRoot: repo}, downloads); err != nil {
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

	drsCtx := Options{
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
			AccessURL: "globus://" + sourceCollection + sourcePath,
		},
	}

	drsCtx.LFSObjectsRoot, drsCtx.RepositoryRoot = objectsRoot, repo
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
				if err := os.WriteFile(cachePath, []byte("prior cache version"), 0o644); err != nil {
					t.Fatal(err)
				}
				obj := &drsapi.DrsObject{Size: int64(len(payload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: sum}}}
				downloads = append(downloads, GlobusDownload{OID: sum, CachePath: cachePath, Object: obj, AccessURL: "globus://source/file"})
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

			if err := DownloadGlobusBatch(t.Context(), Options{LFSObjectsRoot: objectsRoot, RepositoryRoot: repo}, downloads); err == nil {
				t.Fatal("expected batch failure")
			}
			for _, download := range downloads {
				got, err := os.ReadFile(download.CachePath)
				if err != nil || string(got) != "prior cache version" {
					t.Fatalf("existing cache at %s changed: %q, %v", download.CachePath, got, err)
				}
			}
		})
	}
}

func TestDownloadGlobusBatchRecoversVerifiedPeersAfterWaitFailure(t *testing.T) {
	repo, objectsRoot := newGlobusTestRoots(t)
	t.Setenv(globusDestCollectionEnv, "destination")
	firstPayload := []byte("completed-peer")
	secondPayload := []byte("other-peer")
	firstOID := fmt.Sprintf("%x", sha256.Sum256(firstPayload))
	secondOID := fmt.Sprintf("%x", sha256.Sum256(secondPayload))
	firstPath := filepath.Join(objectsRoot, firstOID[:2], firstOID[2:4], firstOID)
	secondPath := filepath.Join(objectsRoot, secondOID[:2], secondOID[2:4], secondOID)
	for _, cachePath := range []string{firstPath, secondPath} {
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(firstPath, []byte("prior first version"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secondPath, []byte("prior second version"), 0o644); err != nil {
		t.Fatal(err)
	}
	first := GlobusDownload{
		OID: firstOID, CachePath: firstPath,
		Object:    &drsapi.DrsObject{Size: int64(len(firstPayload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: firstOID}}},
		AccessURL: "globus://source/file-0",
	}
	second := GlobusDownload{
		OID: secondOID, CachePath: secondPath,
		Object:    &drsapi.DrsObject{Size: int64(len(secondPayload)), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: secondOID}}},
		AccessURL: "globus://source/file-1",
	}
	fake := &fakeGlobusClient{waitErr: context.Canceled}
	fake.onWait = func(string) error {
		for _, item := range fake.batches[len(fake.batches)-1] {
			var payload []byte
			switch item.SourcePath {
			case "/file-0":
				payload = firstPayload
			case "/file-1":
				payload = []byte("incomplete")
			}
			if err := os.WriteFile(filepath.Join(repo, item.DestinationPath), payload, 0o644); err != nil {
				return err
			}
		}
		return nil
	}
	old := newGlobusClient
	newGlobusClient = func(context.Context) (globusClient, error) { return fake, nil }
	t.Cleanup(func() { newGlobusClient = old })

	if err := DownloadGlobusBatch(t.Context(), Options{LFSObjectsRoot: objectsRoot, RepositoryRoot: repo}, []GlobusDownload{first, second}); err == nil {
		t.Fatal("expected task wait failure")
	}
	gotFirst, err := os.ReadFile(firstPath)
	if err != nil || string(gotFirst) != string(firstPayload) {
		t.Fatalf("completed peer not recovered: %q, %v", gotFirst, err)
	}
	gotSecond, err := os.ReadFile(secondPath)
	if err != nil || string(gotSecond) != "prior second version" {
		t.Fatalf("incomplete peer replaced existing cache: %q, %v", gotSecond, err)
	}

	fake.waitErr = nil
	fake.onWait = func(string) error {
		for _, item := range fake.batches[len(fake.batches)-1] {
			if err := os.WriteFile(filepath.Join(repo, item.DestinationPath), secondPayload, 0o644); err != nil {
				return err
			}
		}
		return nil
	}
	if err := DownloadGlobusBatch(t.Context(), Options{LFSObjectsRoot: objectsRoot, RepositoryRoot: repo}, []GlobusDownload{first, second}); err != nil {
		t.Fatalf("retry after recovering completed peer: %v", err)
	}
	if len(fake.batches) != 2 || len(fake.batches[0]) != 2 || len(fake.batches[1]) != 1 || fake.batches[1][0].SourcePath != "/file-1" {
		t.Fatalf("verified peer was not reused on retry: batches=%+v", fake.batches)
	}
	gotSecond, err = os.ReadFile(secondPath)
	if err != nil || string(gotSecond) != string(secondPayload) {
		t.Fatalf("retry did not finish second peer: %q, %v", gotSecond, err)
	}
}

func TestDownloadGlobusBatchSkipsRecoveryAfterCallerCancels(t *testing.T) {
	repo, objectsRoot := newGlobusTestRoots(t)
	t.Setenv(globusDestCollectionEnv, "destination")
	payload := []byte("complete payload")
	oid := fmt.Sprintf("%x", sha256.Sum256(payload))
	cachePath := filepath.Join(objectsRoot, oid[:2], oid[2:4], oid)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	fake := &fakeGlobusClient{waitErr: context.Canceled}
	var stagePath string
	fake.onWait = func(string) error {
		stagePath = filepath.Join(repo, fake.batches[0][0].DestinationPath)
		if err := os.WriteFile(stagePath, payload, 0o644); err != nil {
			return err
		}
		cancel()
		return nil
	}
	old := newGlobusClient
	newGlobusClient = func(context.Context) (globusClient, error) { return fake, nil }
	t.Cleanup(func() { newGlobusClient = old })

	err := DownloadGlobusBatch(ctx, Options{LFSObjectsRoot: objectsRoot, RepositoryRoot: repo}, []GlobusDownload{{
		OID: oid, CachePath: cachePath, AccessURL: "globus://source/file",
		Object: &drsapi.DrsObject{Size: int64(len(payload))},
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("download error = %v, want cancellation", err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("canceled download changed the cache: %v", err)
	}
	if data, err := os.ReadFile(stagePath); err != nil || string(data) != string(payload) {
		t.Fatalf("stage no longer available to remote task: %q, %v", data, err)
	}
}

func TestDownloadGlobusBatchDoesNotRecoverUnknownChecksumOnWaitFailure(t *testing.T) {
	repo, objectsRoot := newGlobusTestRoots(t)
	t.Setenv(globusDestCollectionEnv, "destination")
	cachePath := filepath.Join(objectsRoot, "aa", "bb", "unknown")
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte("prior version"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGlobusClient{waitErr: context.Canceled}
	fake.onWait = func(string) error {
		for _, item := range fake.batches[len(fake.batches)-1] {
			if err := os.WriteFile(filepath.Join(repo, item.DestinationPath), []byte("complete"), 0o644); err != nil {
				return err
			}
		}
		return nil
	}
	old := newGlobusClient
	newGlobusClient = func(context.Context) (globusClient, error) { return fake, nil }
	t.Cleanup(func() { newGlobusClient = old })

	download := GlobusDownload{
		OID:       "unknown",
		CachePath: cachePath,
		Object:    &drsapi.DrsObject{Size: int64(len("complete"))},
		AccessURL: "globus://source/file",
	}
	if err := DownloadGlobusBatch(t.Context(), Options{LFSObjectsRoot: objectsRoot, RepositoryRoot: repo}, []GlobusDownload{download}); err == nil {
		t.Fatal("expected task wait failure")
	}
	got, err := os.ReadFile(cachePath)
	if err != nil || string(got) != "prior version" {
		t.Fatalf("unknown-checksum stage replaced existing cache: %q, %v", got, err)
	}
}
