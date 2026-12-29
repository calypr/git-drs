package pull

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/calypr/git-drs/internal/config"
	"github.com/calypr/git-drs/internal/gitrepo"
	"github.com/calypr/git-drs/internal/lfs"
	"github.com/calypr/git-drs/internal/remoteruntime"
	"github.com/calypr/git-drs/internal/testutils"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

func TestPullDownloadSessionNeedsCheckoutVerification(t *testing.T) {
	session := &pullDownloadSession{results: map[string]pullDownloadResult{}}
	if session.needsCheckoutVerification() {
		t.Fatal("empty session needs checkout verification")
	}
	session.results["already-verified"] = pullDownloadResult{}
	if session.needsCheckoutVerification() {
		t.Fatal("session without unverified download needs checkout verification")
	}
	session.results["fresh-download"] = pullDownloadResult{verifyOnCheckout: true}
	if !session.needsCheckoutVerification() {
		t.Fatal("session with fresh download does not need checkout verification")
	}
}

func TestPullSignsEachBatchBeforeDownloadingIt(t *testing.T) {
	resetPullFlagsForTest()
	t.Cleanup(resetPullFlagsForTest)
	repo := testutils.SetupTestGitRepo(t)
	runGitCmdTest(t, repo, "config", "filter.drs.clean", "cat")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.bin filter=drs\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const objectCount = pullDownloadBatchSize + 1
	payloads := make(map[string]string, objectCount)
	paths := make(map[string]string, objectCount+1)
	records := make(map[string][]any, objectCount)
	for i := range objectCount {
		id := fmt.Sprintf("object-%02d", i)
		payload := "test contents for " + id
		oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
		path := filepath.Join(repo, "data", "nested", id+".bin")
		writePointerFile(t, path, oid, fmt.Sprint(len(payload)))
		payloads[id], paths[path] = payload, payload
		records[oid] = []any{map[string]any{
			"did": id, "size": len(payload), "hashes": map[string]string{"sha256": oid},
			"controlled_access": []string{"/organization/org/project/proj"},
			"access_methods":    []map[string]string{{"type": "https", "access_id": "download"}},
		}}
		if i == 0 {
			alias := filepath.Join(repo, "data", "nested", "same-content.bin")
			writePointerFile(t, alias, oid, fmt.Sprint(len(payload)))
			paths[alias] = payload
		}
	}
	runGitCmdTest(t, repo, "add", ".")
	runGitCmdTest(t, repo, "commit", "-m", "Add pull pointers")

	var mu sync.Mutex
	var lookups, downloadsBeforeLookup, signing, downloadsBeforeSigning []int
	signed := make(map[string]bool)
	downloaded := make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.URL.Path == "/index/bulk/hashes" && req.Method == http.MethodPost:
			var input struct {
				Hashes []string `json:"hashes"`
			}
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
				t.Errorf("invalid metadata request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			lookups = append(lookups, len(input.Hashes))
			downloadsBeforeLookup = append(downloadsBeforeLookup, len(downloaded))
			batch := make(map[string][]any, len(input.Hashes))
			for _, oid := range input.Hashes {
				batch[oid] = records[oid]
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": batch})
		case req.URL.Path == "/ga4gh/drs/v1/objects/access" && req.Method == http.MethodPost:
			var input drsapi.BulkObjectAccessId
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.BulkObjectAccessIds == nil {
				t.Errorf("invalid signing request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			signing = append(signing, len(*input.BulkObjectAccessIds))
			downloadsBeforeSigning = append(downloadsBeforeSigning, len(downloaded))
			var urls []map[string]string
			for _, item := range *input.BulkObjectAccessIds {
				id := *item.BulkObjectId
				signed[id] = true
				urls = append(urls, map[string]string{
					"drs_object_id": id, "drs_access_id": "download", "url": "http://" + req.Host + "/data/" + id,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"resolved_drs_object_access_urls": urls})
		case strings.HasPrefix(req.URL.Path, "/data/") && req.Method == http.MethodGet:
			id := strings.TrimPrefix(req.URL.Path, "/data/")
			if !signed[id] || payloads[id] == "" {
				t.Errorf("download without a matching signed URL: %s", id)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			downloaded[id]++
			_, _ = fmt.Fprint(w, payloads[id])
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)
	testutils.CreateTestConfig(t, repo, &config.Config{
		Remotes: map[config.Remote]config.RemoteSelect{
			"origin": {Local: &config.LocalRemote{
				BaseURL: server.URL, Organization: "org", ProjectID: "proj", Bucket: "bucket",
			}},
		},
	})

	if err := Cmd.ParseFlags([]string{"-r", "-I", "data"}); err != nil {
		t.Fatal(err)
	}
	if err := Cmd.RunE(Cmd, []string{"origin"}); err != nil {
		t.Fatal(err)
	}
	for path, want := range paths {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("hydrated %s = %q, %v; want %q", path, got, err, want)
		}
	}
	if err := Cmd.RunE(Cmd, []string{"origin"}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(lookups, []int{pullDownloadBatchSize, 1}) || !slices.Equal(downloadsBeforeLookup, []int{0, pullDownloadBatchSize}) {
		t.Fatalf("metadata request sizes = %v, downloads before each metadata request = %v", lookups, downloadsBeforeLookup)
	}
	if !slices.Equal(signing, []int{pullDownloadBatchSize, 1}) || !slices.Equal(downloadsBeforeSigning, []int{0, pullDownloadBatchSize}) {
		t.Fatalf("signing request sizes = %v, downloads before each signing request = %v", signing, downloadsBeforeSigning)
	}
	if len(downloaded) != objectCount {
		t.Fatalf("downloaded %d unique objects, want %d", len(downloaded), objectCount)
	}
	for id, calls := range downloaded {
		if calls != 1 {
			t.Errorf("download requests for %s = %d, want 1", id, calls)
		}
	}
}

func TestPullHydratesCompletedBatchBeforeLaterFailure(t *testing.T) {
	resetPullFlagsForTest()
	t.Cleanup(resetPullFlagsForTest)
	repo := testutils.SetupTestGitRepo(t)
	runGitCmdTest(t, repo, "config", "filter.drs.clean", "cat")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.bin filter=drs\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	payloads := make(map[string][]byte, pullDownloadBatchSize+1)
	paths := make([]string, pullDownloadBatchSize+1)
	for i := range paths {
		payload := []byte(fmt.Sprintf("payload-%02d", i))
		sum := sha256.Sum256(payload)
		oid := hex.EncodeToString(sum[:])
		path := filepath.Join(repo, "data", fmt.Sprintf("file-%02d.bin", i))
		writePointerFile(t, path, oid, fmt.Sprint(len(payload)))
		payloads[oid] = payload
		paths[i] = path
	}
	runGitCmdTest(t, repo, "add", ".")
	runGitCmdTest(t, repo, "commit", "-m", "Add pull pointers")

	oldLoadCfg, oldResolveRemote := loadCfg, resolveRemote
	oldNewRemoteClient, oldRunBatch := newRemoteClient, runPullDownloadBatch
	t.Cleanup(func() {
		loadCfg, resolveRemote = oldLoadCfg, oldResolveRemote
		newRemoteClient, runPullDownloadBatch = oldNewRemoteClient, oldRunBatch
	})
	loadCfg = func() (*config.Config, error) { return &config.Config{}, nil }
	resolveRemote = func(*config.Config, string) (config.Remote, error) { return "mock", nil }
	newRemoteClient = func(*config.Config, config.Remote, *slog.Logger) (*remoteruntime.GitContext, error) {
		return &remoteruntime.GitContext{Capabilities: remoteruntime.Capabilities{Resolve: true, Download: true}}, nil
	}
	batchCalls := 0
	runPullDownloadBatch = func(_ context.Context, _ *pullDownloadSession, batch []pendingPullDownload, _ bool) error {
		batchCalls++
		if batchCalls == 2 {
			return errors.New("mock later batch failure")
		}
		for _, pending := range batch {
			payload := payloads[pending.file.Oid]
			if err := os.MkdirAll(filepath.Dir(pending.cachePath), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(pending.cachePath, payload, 0o600); err != nil {
				return err
			}
			rememberVerifiedPath(pending.cachePath, pending.file)
		}
		return nil
	}

	if err := Cmd.ParseFlags([]string{"-r", "-I", "data"}); err != nil {
		t.Fatal(err)
	}
	err := Cmd.RunE(Cmd, []string{"mock"})
	if err == nil || !strings.Contains(err.Error(), "mock later batch failure") {
		t.Fatalf("pull error = %v, want later batch failure", err)
	}
	if batchCalls != 2 {
		t.Fatalf("download batch calls = %d, want 2", batchCalls)
	}
	for i, path := range paths {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if i < pullDownloadBatchSize {
			want := []byte(fmt.Sprintf("payload-%02d", i))
			if !bytes.Equal(got, want) {
				t.Fatalf("completed file %s = %q, want %q", path, got, want)
			}
		} else if _, _, isPointer := lfs.ParseLFSPointer(got); !isPointer {
			t.Fatalf("uncompleted file %s no longer contains its pointer: %q", path, got)
		}
	}
}

func TestPullReusesVerifiedWorktreeAfterCachePrunedWithoutRemote(t *testing.T) {
	resetPullFlagsForTest()
	t.Cleanup(resetPullFlagsForTest)
	repo := testutils.SetupTestGitRepo(t)
	gitDRS := buildGitDRSBinaryForTest(t)
	runGitCmdTest(t, repo, "config", "filter.drs.clean", gitDRS+" clean -- %f")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.bin filter=drs diff=drs merge=drs -text\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	payload := []byte("verified worktree bytes remain usable")
	sum := sha256.Sum256(payload)
	oid := hex.EncodeToString(sum[:])
	relPath := "data/pruned-cache.bin"
	path := filepath.Join(repo, filepath.FromSlash(relPath))
	writePointerFile(t, path, oid, fmt.Sprint(len(payload)))
	runGitCmdTest(t, repo, "add", ".")
	runGitCmdTest(t, repo, "commit", "-m", "Add pointer")
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	cachePath, err := lfs.ObjectPath(gitrepo.LFSObjectsPath, oid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cachePath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	oldLoadCfg, oldNewRemoteClient := loadCfg, newRemoteClient
	t.Cleanup(func() {
		loadCfg = oldLoadCfg
		newRemoteClient = oldNewRemoteClient
	})
	loadCalls, clientCalls := 0, 0
	loadCfg = func() (*config.Config, error) {
		loadCalls++
		return nil, errors.New("offline config path must not be reached")
	}
	newRemoteClient = func(*config.Config, config.Remote, *slog.Logger) (*remoteruntime.GitContext, error) {
		clientCalls++
		return nil, errors.New("offline remote path must not be reached")
	}
	if err := Cmd.ParseFlags([]string{"-I", relPath}); err != nil {
		t.Fatal(err)
	}
	if err := Cmd.RunE(Cmd, []string{"offline"}); err != nil {
		t.Fatalf("offline pull of verified worktree file: %v", err)
	}
	if loadCalls != 0 || clientCalls != 0 {
		t.Fatalf("remote setup calls = config %d, client %d; want both zero", loadCalls, clientCalls)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("verified worktree file was replaced: stat %v, %v", after, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("worktree payload = %q, %v; want original verified bytes", got, err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("pull created a cache copy after reuse: %v", err)
	}
	indexedPointer, err := exec.Command("git", "show", ":"+relPath).Output()
	if err != nil {
		t.Fatalf("read refreshed index pointer: %v", err)
	}
	if _, _, ok := lfs.ParseLFSPointer(indexedPointer); !ok {
		t.Fatalf("index entry stopped being a pointer after reuse: %q", indexedPointer)
	}
}

func TestPullWaitsForCacheWriterAndReusesItsDownload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	payload := []byte("download from another process")
	oid := fmt.Sprintf("%x", sha256.Sum256(payload))
	batch := []pendingPullDownload{{file: pointerFile{Oid: oid, Size: int64(len(payload))}, cachePath: path}}
	lock, err := lfs.LockDownload(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	session := pullDownloadSession{}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if err := session.downloadBatch(ctx, batch, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pull while the cache is locked = %v, want context deadline exceeded", err)
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := session.downloadBatch(t.Context(), batch, true); err != nil {
		t.Fatalf("pull should reuse the newly cached object without a DRS client: %v", err)
	}
}
