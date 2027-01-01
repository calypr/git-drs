package pull

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/git"
	"github.com/calypr/git-drs/pkg/git/filter"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
	"github.com/calypr/git-drs/pkg/transfer/download"
	transferprogress "github.com/calypr/git-drs/pkg/transfer/progress"

	"github.com/calypr/git-drs/pkg/drs"

	"github.com/calypr/git-drs/tests/testutils"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

func TestPullSignsEachBatchBeforeDownloadingIt(t *testing.T) {
	t.Run("all records present", func(t *testing.T) { testPullSignsEachBatch(t, false, false) })
	t.Run("missing record in first batch", func(t *testing.T) { testPullSignsEachBatch(t, true, false) })
	t.Run("authorization failure stops before the second batch", func(t *testing.T) { testPullSignsEachBatch(t, false, true) })
}

func testPullSignsEachBatch(t *testing.T, omitRecord, denyLookup bool) {
	t.Helper()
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
	var missingPath string
	for i := range objectCount {
		id := fmt.Sprintf("object-%02d", i)
		payload := "test contents for " + id
		oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
		path := filepath.Join(repo, "data", "nested", id+".bin")
		writePointerFile(t, path, oid, fmt.Sprint(len(payload)))
		if omitRecord && i == 2 {
			missingPath = path
			continue
		}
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
	firstPairStarted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/data/") && req.Method == http.MethodGet {
			id := strings.TrimPrefix(req.URL.Path, "/data/")
			mu.Lock()
			if !signed[id] || payloads[id] == "" {
				mu.Unlock()
				t.Errorf("download without a matching signed URL: %s", id)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			downloaded[id]++
			started := len(downloaded)
			if started == 2 && downloaded[id] == 1 {
				close(firstPairStarted)
			}
			mu.Unlock()
			if started == 1 {
				select {
				case <-firstPairStarted:
				case <-req.Context().Done():
					return
				case <-time.After(5 * time.Second):
					t.Error("second small download did not start while the first was active")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			_, _ = fmt.Fprint(w, payloads[id])
			return
		}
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
			if denyLookup {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"message":"credentials expired"}`)
				return
			}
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
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)
	testutils.CreateTestConfig(t, repo, &drs.Config{
		Remotes: map[drs.Remote]drs.RemoteSelect{
			"origin": {Local: &drs.LocalRemote{
				BaseURL: server.URL, Organization: "org", ProjectID: "proj", Bucket: "bucket",
			}},
		},
	})

	if err := Cmd.ParseFlags([]string{"-r", "-I", "data"}); err != nil {
		t.Fatal(err)
	}
	if denyLookup {
		err := Cmd.RunE(Cmd, []string{"origin"})
		if !errors.Is(err, download.ErrBatchRemoteUnavailable) {
			t.Fatalf("expected a permanent remote error, got %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(lookups, []int{pullDownloadBatchSize}) || len(downloaded) != 0 {
			t.Fatalf("authorization failure should stop after the first lookup: lookups %v, downloads %v", lookups, downloaded)
		}
		return
	}

	heldOID := fmt.Sprintf("%x", sha256.Sum256([]byte(payloads["object-00"])))
	objectsRoot, err := cache.ResolveObjectsRoot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	heldPath, err := cache.ObjectPath(objectsRoot, heldOID)
	if err != nil {
		t.Fatal(err)
	}
	held, err := cache.LockDownload(t.Context(), heldPath)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	peerPath := filepath.Join(repo, "data", "nested", "object-01.bin")
	peerHydrated := make(chan bool, 1)
	go func() {
		defer held.Close()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			if content, err := os.ReadFile(peerPath); err == nil && string(content) == payloads["object-01"] {
				peerHydrated <- true
				return
			}
			select {
			case <-tick.C:
			case <-deadline.C:
				peerHydrated <- false
				return
			}
		}
	}()
	var progress bytes.Buffer
	Cmd.SetErr(&progress)
	t.Cleanup(func() { Cmd.SetErr(nil) })
	err = Cmd.RunE(Cmd, []string{"origin"})
	if omitRecord {
		if err == nil || !strings.Contains(err.Error(), filepath.Base(missingPath)) || !strings.Contains(err.Error(), "no matching DRS record") {
			t.Fatalf("expected the missing path and reason, got %v", err)
		}
		got, readErr := os.ReadFile(missingPath)
		if _, _, isPointer := pointer.Identity(got); readErr != nil || !isPointer {
			t.Fatalf("failed file should remain a pointer: %q, %v", got, readErr)
		}
		if !strings.Contains(progress.String(), "Pull · 17/18 files complete · 1 failed") {
			t.Fatalf("incorrect partial completion summary: %q", progress.String())
		}
	} else if err != nil {
		t.Fatal(err)
	}
	if !<-peerHydrated {
		t.Fatal("the contended cache lock stalled another object's checkout")
	}
	for path, want := range paths {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("hydrated %s = %q, %v; want %q", path, got, err, want)
		}
	}
	firstBatchDownloads := pullDownloadBatchSize
	if omitRecord {
		firstBatchDownloads--
	} else {
		if err := Cmd.RunE(Cmd, []string{"origin"}); err != nil {
			t.Fatal(err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	wantLookups := []int{pullDownloadBatchSize, 1}
	wantDownloadsBeforeLookup := []int{0, firstBatchDownloads}
	if omitRecord {
		// The lookup retries the omitted hash once before reporting it missing.
		wantLookups = []int{pullDownloadBatchSize, 1, 1}
		wantDownloadsBeforeLookup = []int{0, 0, firstBatchDownloads}
	}
	if !slices.Equal(lookups, wantLookups) || !slices.Equal(downloadsBeforeLookup, wantDownloadsBeforeLookup) {
		t.Fatalf("metadata request sizes = %v, downloads before each metadata request = %v", lookups, downloadsBeforeLookup)
	}
	if !slices.Equal(signing, []int{firstBatchDownloads, 1}) || !slices.Equal(downloadsBeforeSigning, []int{0, firstBatchDownloads}) {
		t.Fatalf("signing request sizes = %v, downloads before each signing request = %v", signing, downloadsBeforeSigning)
	}
	if len(downloaded) != len(payloads) {
		t.Fatalf("downloaded %d unique objects, want %d", len(downloaded), len(payloads))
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
	loadCfg = func() (*drs.Config, error) { return &drs.Config{}, nil }
	resolveRemote = func(*drs.Config, string) (drs.Remote, error) { return "mock", nil }
	newRemoteClient = func(*drs.Config, drs.Remote, *slog.Logger) (*drs.Connection, error) {
		return &drs.Connection{Capabilities: drs.Capabilities{Resolve: true, Download: true}}, nil
	}
	batchCalls := 0
	runPullDownloadBatch = func(ctx context.Context, session *pullDownloadSession, batch []pendingPullDownload, _ bool) error {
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
			if state, err := pending.object.Inspect(ctx, pending.cachePath); err != nil || !state.Complete {
				return fmt.Errorf("test payload did not verify: %v", err)
			}
			if err := session.finishObject(ctx, pending, pullDownloadResult{}); err != nil {
				return err
			}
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
		} else if _, _, isPointer := pointer.Identity(got); !isPointer {
			t.Fatalf("uncompleted file %s no longer contains its pointer: %q", path, got)
		}
	}
}

func TestPullHydratesVerifiedCacheWithoutConnecting(t *testing.T) {
	gitDRS := buildGitDRSBinaryForTest(t)
	for _, tc := range []struct {
		name        string
		terra       bool
		drsURI      bool
		route       string
		mixed       bool
		placeholder bool
		staged      bool
		checkpoint  bool
		unfinished  bool
		contended   bool
		wantMode    os.FileMode
	}{
		{name: "no configured remote", wantMode: 0o644},
		{name: "completed stage before publication", staged: true, checkpoint: true, wantMode: 0o644},
		{name: "offline stage owned by another writer", staged: true, contended: true, wantMode: 0o644},
		{name: "offline stage and missing object", staged: true, contended: true, mixed: true, wantMode: 0o644},
		{name: "completed stage before checkpoint update", staged: true, checkpoint: true, unfinished: true, wantMode: 0o644},
		{name: "published payload with stale checkpoint", checkpoint: true, wantMode: 0o644},
		{name: "cached placeholder on repeat pull", placeholder: true, wantMode: 0o644},
		{name: "configured Terra remote", terra: true, wantMode: 0o444},
		{name: "cached DRS reference on Terra", terra: true, drsURI: true, wantMode: 0o444},
		{name: "read-only reference with no configured remote", drsURI: true, route: "drs=ro", wantMode: 0o444},
		{name: "mixed cache with no configured remote", mixed: true, wantMode: 0o644},
		{name: "mixed cache with unavailable Terra remote", terra: true, mixed: true, wantMode: 0o444},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
			t.Setenv("GIT_DRS_SKIP_SMUDGE", "")
			repo := testutils.SetupTestGitRepo(t)
			runGitCmdTest(t, repo, "config", "filter.drs.process", gitDRS+" filter")
			runGitCmdTest(t, repo, "config", "filter.drs.required", "true")
			if tc.terra {
				testutils.CreateTestConfig(t, repo, &drs.Config{
					DefaultRemote: "fixture",
					Remotes: map[drs.Remote]drs.RemoteSelect{
						"fixture": {Terra: &drs.TerraRemote{Endpoint: "https://example.invalid"}},
					},
				})
			}

			attrs := "*.bin filter=drs -text\n"
			if tc.route != "" {
				attrs += "sample.bin " + tc.route + "\n"
			}
			if err := os.WriteFile(".gitattributes", []byte(attrs), 0o644); err != nil {
				t.Fatal(err)
			}
			const path = "sample.bin"
			payload := []byte("verified cached bytes")
			oid := fmt.Sprintf("%x", sha256.Sum256(payload))
			ptr := pointer.FormatLFS(oid, int64(len(payload)))
			if tc.placeholder {
				checksum := oid
				oid = strings.Repeat("a", 64)
				ptr = pointer.FormatLFS(oid, int64(len(payload))) + pointer.PlaceholderMarker + oid + "\n"
				obj := &drsapi.DrsObject{Id: "placeholder", Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: checksum}}}
				if err := record.WriteObject(git.DRSObjectsPath, obj, oid); err != nil {
					t.Fatal(err)
				}
			}
			if tc.drsURI {
				const uri = "drs://example.invalid/object"
				ptr = fmt.Sprintf("version https://calypr.github.io/spec/v1\noid %s\nsize %d\nsha256 %s\n", uri, len(payload), oid)
				oid = uri
			}
			if err := os.WriteFile(path, []byte(ptr), 0o644); err != nil {
				t.Fatal(err)
			}
			missingPtr := pointer.FormatLFS(strings.Repeat("f", 64), 12)
			if tc.mixed {
				if err := os.WriteFile("missing.bin", []byte(missingPtr), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			runGitCmdTest(t, repo, "add", ".")
			runGitCmdTest(t, repo, "commit", "-m", "Add pointer")
			cachePath, err := cache.ObjectPath(git.LFSObjectsPath, oid)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
				t.Fatal(err)
			}
			payloadPath := cachePath
			if tc.staged {
				payloadPath = cache.StagePath(cachePath)
			}
			if err := os.WriteFile(payloadPath, payload, 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.checkpoint {
				checkpoint := fmt.Sprintf(`{"identity":"git-drs:sha256:%s","size":%d,"complete":%t}`, oid, len(payload), tc.staged && !tc.unfinished)
				if err := os.WriteFile(payloadPath+".syfon-download.json", []byte(checkpoint), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			runGitCmdTest(t, repo, "checkout-index", "--", path)
			if got, err := os.ReadFile(path); err != nil || string(got) != ptr {
				t.Fatalf("Git checkout = %q, %v; want the original pointer", got, err)
			}

			if tc.contended {
				lock, err := cache.LockDownload(t.Context(), cachePath)
				if err != nil {
					t.Fatal(err)
				}
				var release sync.Once
				unlock := func() { release.Do(func() { _ = lock.Close() }) }
				t.Cleanup(unlock)
				oldResolve := resolveRemote
				t.Cleanup(func() { resolveRemote = oldResolve })
				resolveRemote = func(cfg *drs.Config, name string) (drs.Remote, error) {
					// Pull has already seen the busy stage when it asks for a remote.
					timer := time.AfterFunc(30*time.Millisecond, unlock)
					t.Cleanup(func() { timer.Stop() })
					return oldResolve(cfg, name)
				}
			}
			oldClient := newRemoteClient
			t.Cleanup(func() { newRemoteClient = oldClient })
			unavailable := errors.New("fixture remote is unavailable")
			connections := 0
			newRemoteClient = func(*drs.Config, drs.Remote, *slog.Logger) (*drs.Connection, error) {
				connections++
				return nil, unavailable
			}
			resetPullFlagsForTest()
			t.Cleanup(resetPullFlagsForTest)
			pullErr := Cmd.RunE(Cmd, nil)
			switch {
			case tc.mixed && tc.terra:
				if !errors.Is(pullErr, unavailable) || connections != 1 {
					t.Fatalf("pull error = %v, remote connections = %d; want unavailable", pullErr, connections)
				}
			case tc.mixed:
				if !errors.Is(pullErr, drs.ErrNoDefaultRemote) || connections != 0 {
					t.Fatalf("pull error = %v, remote connections = %d; want missing default", pullErr, connections)
				}
			default:
				if pullErr != nil || connections != 0 {
					t.Fatalf("pull error = %v, remote connections = %d; want success offline", pullErr, connections)
				}
			}
			if tc.mixed {
				if got, err := os.ReadFile("missing.bin"); err != nil || string(got) != missingPtr {
					t.Fatalf("uncached file = %q, %v; want the original pointer", got, err)
				}
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("hydrated file = %q, %v; want %q", got, err, payload)
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != tc.wantMode {
				t.Fatalf("hydrated file mode = %v, %v; want %o", info, err, tc.wantMode)
			}
			if got := runGitOutputTest(t, repo, "show", ":"+path); got != ptr {
				t.Fatalf("indexed pointer = %q, want %q", got, ptr)
			}
			if got := runGitOutputTest(t, repo, "status", "--porcelain"); got != "" {
				t.Fatalf("Git reported changes after hydration: %s", got)
			}
			if tc.checkpoint {
				if got, err := os.ReadFile(cachePath); err != nil || !bytes.Equal(got, payload) {
					t.Fatalf("published cache = %q, %v; want %q", got, err, payload)
				}
				if _, err := os.Stat(payloadPath + ".syfon-download.json"); !os.IsNotExist(err) {
					t.Fatalf("checkpoint should be gone after recovery: %v", err)
				}
			}
			if tc.placeholder {
				tracePath := filepath.Join(t.TempDir(), "git-trace")
				t.Setenv("GIT_TRACE", tracePath)
				if err := Cmd.RunE(Cmd, nil); err != nil || connections != 0 {
					t.Fatalf("repeat pull error = %v, remote connections = %d", err, connections)
				}
				trace, err := os.ReadFile(tracePath)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(trace, []byte("git add --pathspec-from-file")) {
					t.Fatal("repeat pull ran checkout and index refresh for an already hydrated placeholder")
				}
			}
		})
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
	cachePath, err := cache.ObjectPath(git.LFSObjectsPath, oid)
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
	loadCfg = func() (*drs.Config, error) {
		loadCalls++
		return nil, errors.New("offline config path must not be reached")
	}
	newRemoteClient = func(*drs.Config, drs.Remote, *slog.Logger) (*drs.Connection, error) {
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
	if _, _, ok := pointer.Identity(indexedPointer); !ok {
		t.Fatalf("index entry stopped being a pointer after reuse: %q", indexedPointer)
	}
}

func TestPullWaitsForSmudgeAndReusesItsDownload(t *testing.T) {
	root := t.TempDir()
	payload := []byte("download from another process")
	oid := fmt.Sprintf("%x", sha256.Sum256(payload))
	size := int64(len(payload))
	path, err := cache.ObjectPath(root, oid)
	if err != nil {
		t.Fatal(err)
	}
	file := pointerFile{Oid: oid, Size: size}
	object, err := file.cacheObject()
	if err != nil {
		t.Fatal(err)
	}
	batch := []pendingPullDownload{{file: file, cachePath: path, object: object}}
	started, release := make(chan struct{}), make(chan struct{})
	var unlock sync.Once
	defer unlock.Do(func() { close(release) })
	owner := make(chan error, 1)
	go func() {
		owner <- filter.SmudgeContentWithObjectsRoot(t.Context(), root, "object", strings.NewReader(pointer.FormatLFS(oid, size)), io.Discard, nil,
			func(_ context.Context, _ string, stage string) error {
				close(started)
				<-release
				return os.WriteFile(stage, payload, 0o600)
			})
	}()
	select {
	case <-started:
	case err := <-owner:
		t.Fatalf("smudge never started the transfer: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for smudge")
	}

	session := pullDownloadSession{}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if err := session.downloadBatch(ctx, batch, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pull while the cache is locked = %v, want context deadline exceeded", err)
	}
	unlock.Do(func() { close(release) })
	if err := <-owner; err != nil {
		t.Fatal(err)
	}
	if err := session.downloadBatch(t.Context(), batch, true); err != nil {
		t.Fatalf("pull should reuse the newly cached object without a DRS client: %v", err)
	}
}

func TestPullRecoversStageBeforeResolvingAccess(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d objects", count), func(t *testing.T) {
			root := t.TempDir()
			batch := make([]pendingPullDownload, count)
			payloads := make([][]byte, count)
			for i := range batch {
				path := filepath.Join(root, fmt.Sprintf("object-%d", i))
				payload := fmt.Appendf(nil, "payload %d completed by previous writer", i)
				checksum := fmt.Sprintf("%x", sha256.Sum256(payload))
				file := pointerFile{Name: filepath.Base(path), Oid: checksum, Size: int64(len(payload))}
				object, err := file.cacheObject()
				if err != nil {
					t.Fatal(err)
				}
				initial, err := object.Inspect(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				// The stage appears after the pull has planned a download.
				if err := os.WriteFile(cache.StagePath(path), payload, 0o600); err != nil {
					t.Fatal(err)
				}
				batch[i] = pendingPullDownload{file: file, cachePath: path, object: object, initial: initial}
				payloads[i] = payload
			}
			session := pullDownloadSession{progress: transferprogress.NewPull(io.Discard)}
			if err := session.downloadBatch(t.Context(), batch, count == 1); err != nil {
				t.Fatalf("recover without a remote: %v", err)
			}
			for i, pending := range batch {
				got, err := os.ReadFile(pending.cachePath)
				if err != nil || !bytes.Equal(got, payloads[i]) {
					t.Fatalf("published cache = %q, %v; want %q", got, err, payloads[i])
				}
			}
		})
	}
}

func TestPullUsesCachedPayloadForPointerOnlyCheckout(t *testing.T) {
	resetPullFlagsForTest()
	t.Cleanup(resetPullFlagsForTest)
	repo := testutils.SetupTestGitRepo(t)
	gitDRS := buildGitDRSBinaryForTest(t)
	runGitCmdTest(t, repo, "config", "filter.drs.clean", gitDRS+" clean -- %f")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.bin filter=drs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	payload := []byte("payload already in the local object cache")
	oid := fmt.Sprintf("%x", sha256.Sum256(payload))
	file := filepath.Join(repo, "data.bin")
	writePointerFile(t, file, oid, fmt.Sprint(len(payload)))
	runGitCmdTest(t, repo, "add", ".")
	runGitCmdTest(t, repo, "commit", "-m", "Commit pointer without hydration")

	objectsRoot, err := cache.ResolveObjectsRoot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	path, err := cache.ObjectPath(objectsRoot, oid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	oldLoad, oldRemote, oldClient, oldBatch := loadCfg, resolveRemote, newRemoteClient, runPullDownloadBatch
	t.Cleanup(func() {
		loadCfg, resolveRemote, newRemoteClient, runPullDownloadBatch = oldLoad, oldRemote, oldClient, oldBatch
	})
	loadCfg = func() (*drs.Config, error) { return &drs.Config{}, nil }
	resolveRemote = func(*drs.Config, string) (drs.Remote, error) { return "fixture", nil }
	newRemoteClient = func(*drs.Config, drs.Remote, *slog.Logger) (*drs.Connection, error) {
		return &drs.Connection{Capabilities: drs.Capabilities{Resolve: true, Download: true}}, nil
	}
	runPullDownloadBatch = func(context.Context, *pullDownloadSession, []pendingPullDownload, bool) error {
		return errors.New("cached payload must not need a download")
	}

	if err := Cmd.RunE(Cmd, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("hydrated bytes = %q, %v", got, err)
	}
	show := exec.Command("git", "show", ":data.bin")
	show.Dir = repo
	if indexed, err := show.Output(); err != nil || !bytes.Contains(indexed, []byte("oid sha256:"+oid)) {
		t.Fatalf("checkout changed staged pointer: %q, %v", indexed, err)
	}
}

func TestPullCheckoutIndexReloadsAfterGitStagesDifferentPointer(t *testing.T) {
	repo := testutils.SetupTestGitRepo(t)
	runGitCmdTest(t, repo, "config", "filter.drs.clean", "cat")
	path := filepath.Join(repo, "data.bin")
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	writePointerFile(t, path, first, "10")
	runGitCmdTest(t, repo, "add", "data.bin")
	index := newPullCheckoutIndex(repo, []pointerFile{{Name: "data.bin"}})
	pointers, err := index.pointers(t.Context())
	if err != nil || pointers["data.bin"].Info.Oid != first {
		t.Fatalf("initial index pointer = %+v, %v", pointers, err)
	}
	writePointerFile(t, path, second, "10")
	runGitCmdTest(t, repo, "add", "data.bin")
	pointers, err = index.pointers(t.Context())
	if err != nil || pointers["data.bin"].Info.Oid != second {
		t.Fatalf("updated index pointer = %+v, %v", pointers, err)
	}
}
