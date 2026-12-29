package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	drsapi "github.com/calypr/syfon/apigen/drs"
	"golang.org/x/sync/semaphore"
)

func TestBatchEachCompletesAvailablePeersAfterObjectPlanningFailure(t *testing.T) {
	root := t.TempDir()
	requests := []Request{
		{OID: "sha256-pointer", CachePath: filepath.Join(root, "unsupported"), Size: 8},
		{OID: "drs://example.org/available", CachePath: filepath.Join(root, "available"), Size: 8},
	}
	var completed []int
	err := BatchEach(t.Context(), nil, Options{}, &staticResolver{}, requests, false, BatchCallbacks{
		Stage: func(string) {},
		Start: func(ctx context.Context, index int, _ bool, planErr error) (context.Context, bool, error) {
			// The other object became available in the local cache.
			return ctx, false, planErr
		},
		Complete: func(_ context.Context, index int, _ Result) error {
			completed = append(completed, index)
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "read-only DRS remote") {
		t.Fatalf("batch error = %v, want unsupported SHA-256 pointer", err)
	}
	if !slices.Equal(completed, []int{1}) {
		t.Fatalf("completed requests = %v, want the available peer", completed)
	}
}

func TestGlobusBatchCompletesRecoveredAndDeferredObjects(t *testing.T) {
	repo, root := newGlobusTestRoots(t)
	t.Setenv(globusDestCollectionEnv, "destination")
	fake := &fakeGlobusClient{}
	previousFactory := newGlobusClient
	newGlobusClient = func(context.Context) (globusClient, error) { return fake, nil }
	t.Cleanup(func() { newGlobusClient = previousFactory })

	payloads := make(map[string][]byte)
	plans := make([]resolvedDownload, 4)
	for i := range plans {
		source := fmt.Sprintf("/object-%d", i)
		payload := []byte(fmt.Sprintf("payload-%d", i))
		oid := fmt.Sprintf("%x", sha256.Sum256(payload))
		payloads[source] = payload
		plans[i] = resolvedDownload{
			request: Request{OID: oid, CachePath: filepath.Join(root, oid[:2], oid[2:4], oid)},
			object: &drsapi.DrsObject{
				Size:      int64(len(payload)),
				Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}},
			},
			access: ResolvedAccess{AccessURL: drsapi.AccessURL{Url: "globus://source" + source}},
		}
	}
	cached := plans[3].request.CachePath
	if err := os.MkdirAll(filepath.Dir(cached), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, payloads["/object-3"], 0o600); err != nil {
		t.Fatal(err)
	}

	taskFailure := errors.New("fixture Globus task failed")
	fake.onWait = func(task string) error {
		items := fake.batches[len(fake.batches)-1]
		for _, item := range items {
			if item.SourcePath == "/object-1" {
				continue
			}
			if err := os.WriteFile(filepath.Join(repo, item.DestinationPath), payloads[item.SourcePath], 0o600); err != nil {
				return err
			}
		}
		if task == "task-1" {
			return taskFailure
		}
		return nil
	}

	held := make([]atomic.Bool, len(plans))
	completed := make([]bool, len(plans))
	err := runGlobusItems(t.Context(), Options{LFSObjectsRoot: root, RepositoryRoot: repo}, plans, []int{0, 1, 2, 3}, BatchCallbacks{
		Acquire: func(_ context.Context, i int, wait bool) (func(), error) {
			if i == 2 && !wait {
				return nil, nil
			}
			held[i].Store(true)
			return func() { held[i].Store(false) }, nil
		},
		Start: func(ctx context.Context, i int, globus bool, _ error) (context.Context, bool, error) {
			if !globus || !held[i].Load() {
				return nil, false, fmt.Errorf("Globus destination %d was not locked", i)
			}
			return ctx, i != 3, nil
		},
		Complete: func(_ context.Context, i int, result Result) error {
			if !held[i].Load() || result.Globus != (i != 3) {
				return fmt.Errorf("invalid completion for Globus destination %d", i)
			}
			content, err := os.ReadFile(plans[i].request.CachePath)
			if err != nil || !bytes.Equal(content, payloads[fmt.Sprintf("/object-%d", i)]) {
				return fmt.Errorf("cache for %d: %q, %v", i, content, err)
			}
			completed[i] = true
			return nil
		},
	}, semaphore.NewWeighted(1))
	if !errors.Is(err, taskFailure) {
		t.Fatalf("Globus result = %v, want first task failure", err)
	}
	if got := completed; !slices.Equal(got, []bool{true, false, true, true}) {
		t.Fatalf("completed destinations = %v", got)
	}
	if len(fake.batches) != 2 || len(fake.batches[0]) != 2 || len(fake.batches[1]) != 1 {
		t.Fatalf("Globus submissions = %+v, want two ready objects grouped and one deferred", fake.batches)
	}
	for i := range held {
		if held[i].Load() {
			t.Fatalf("destination %d remained locked", i)
		}
	}
}
