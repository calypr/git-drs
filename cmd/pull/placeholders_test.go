package pull

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	syclient "github.com/calypr/syfon/client"
)

func TestSavePlaceholderChecksumsBatchesMissingRecords(t *testing.T) {
	objectsRoot, recordsRoot := t.TempDir(), t.TempDir()
	oids := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
	files := make([]pointerFile, 0, 3)
	expected := make(map[string]string, len(oids))
	for _, oid := range oids {
		payload := []byte("payload " + oid)
		sha := fmt.Sprintf("%x", sha256.Sum256(payload))
		expected[oid] = sha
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
		files = append(files, pointerFile{Oid: oid, Placeholder: true})
	}
	files = append(files, files[0])
	if local, missing := splitCachedPullFiles(files, recordsRoot); len(local) != 0 || len(missing) != len(files) {
		t.Fatal("cached placeholders without local checksums must resolve remote metadata")
	}

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		var input struct {
			Hashes []string `json:"hashes"`
		}
		if req.URL.Path != "/index/bulk/hashes" || json.NewDecoder(req.Body).Decode(&input) != nil || !slices.Equal(input.Hashes, oids) {
			t.Errorf("unexpected bulk lookup %s: %v", req.URL.Path, input.Hashes)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		results := make(map[string][]any, len(oids))
		for _, oid := range oids {
			results[oid] = []any{map[string]any{
				"did": oid, "hashes": map[string]string{"sha256": expected[oid]},
				"controlled_access": []string{"/organization/org/project/proj"},
			}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer server.Close()
	client, err := syclient.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	conn := &drs.Connection{Client: client, Organization: "org", ProjectId: "proj"}
	if err := savePlaceholderChecksums(t.Context(), conn, files, nil, objectsRoot, recordsRoot); err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("lookup requests = %d, want 1", got)
	}
	if local, missing := splitCachedPullFiles(files, recordsRoot); len(local) != len(files) || len(missing) != 0 {
		t.Fatal("cached placeholders with saved checksums should work offline")
	}
	for _, file := range files {
		obj, err := record.ReadObject(recordsRoot, file.Oid)
		if err != nil || objectSHA256(obj) != expected[file.Oid] || file.SHA256 != expected[file.Oid] {
			t.Fatalf("placeholder %s: record=%+v, file SHA=%s, err=%v", file.Oid, obj, file.SHA256, err)
		}
	}
}
