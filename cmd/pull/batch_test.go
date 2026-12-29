package pull

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/calypr/git-drs/internal/config"
	"github.com/calypr/git-drs/internal/lfs"
	"github.com/calypr/git-drs/internal/testutils"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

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
