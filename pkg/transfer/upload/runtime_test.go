package upload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	drsapi "github.com/calypr/syfon/apigen/drs"
	sycommon "github.com/calypr/syfon/client/common"
	sytransfer "github.com/calypr/syfon/client/transfer"
)

type uploadMetadataBackend struct {
	resolveMetadata sycommon.FileMetadata
	initMetadata    sycommon.FileMetadata
	uploadTarget    string
	initCalled      bool
}

func (b *uploadMetadataBackend) Logger() sytransfer.TransferLogger {
	return sytransfer.NoOpLogger{}
}

func (b *uploadMetadataBackend) Upload(_ context.Context, target string, body io.Reader, _ int64) error {
	b.uploadTarget = target
	_, err := io.Copy(io.Discard, body)
	return err
}

func (b *uploadMetadataBackend) MultipartInit(context.Context, string) (string, error) {
	return "fallback-upload-id", nil
}

func (b *uploadMetadataBackend) MultipartPart(_ context.Context, _ string, _ string, _ int, body io.Reader) (string, error) {
	_, err := io.Copy(io.Discard, body)
	return "etag", err
}

func (b *uploadMetadataBackend) MultipartComplete(context.Context, string, string, []sytransfer.MultipartPart) error {
	return nil
}

func (b *uploadMetadataBackend) ResolveUploadURL(_ context.Context, _ string, _ string, metadata sycommon.FileMetadata, _ string) (string, error) {
	b.resolveMetadata = metadata
	return "https://upload.example/single", nil
}

func (b *uploadMetadataBackend) InitMultipartUploadWithMetadata(_ context.Context, _ string, _ string, _ string, metadata sycommon.FileMetadata) (string, string, error) {
	b.initCalled = true
	b.initMetadata = metadata
	return "multipart-upload-id", "object-key", nil
}

func uploadTestObject(size int64) *drsapi.DrsObject {
	sum := sha256.Sum256([]byte("payload"))
	return &drsapi.DrsObject{
		Id:   "did:example:upload",
		Size: size,
		Checksums: []drsapi.Checksum{{
			Type:     "sha256",
			Checksum: hex.EncodeToString(sum[:]),
		}},
	}
}

func writeUploadTestFile(t *testing.T, contents string) string {
	t.Helper()
	path := t.TempDir() + "/payload"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write upload test file: %v", err)
	}
	return path
}

func TestUploadFileForObjectPassesScopeToSingleResolver(t *testing.T) {
	backend := &uploadMetadataBackend{}
	path := writeUploadTestFile(t, "payload")
	rt := &pushRuntime{
		Backend:        backend,
		Logger:         slog.Default(),
		DRSObjectsRoot: t.TempDir(),
		Scope: pushScope{
			Organization: " org ",
			Project:      " project ",
		},
		Tuning: Tuning{MultiPartThreshold: 1024},
	}

	if err := uploadFileForCandidate(rt, context.Background(), uploadCandidate{obj: uploadTestObject(7), sources: []string{path}}); err != nil {
		t.Fatalf("uploadFileForObject: %v", err)
	}

	want := sycommon.FileMetadata{Authorizations: map[string][]string{"org": {"project"}}}
	if !reflect.DeepEqual(backend.resolveMetadata, want) {
		t.Fatalf("single upload metadata = %#v, want %#v", backend.resolveMetadata, want)
	}
	if backend.uploadTarget != "https://upload.example/single" {
		t.Fatalf("single upload target = %q", backend.uploadTarget)
	}
}

func TestUploadFileForObjectPassesScopeToMultipartInitializer(t *testing.T) {
	backend := &uploadMetadataBackend{}
	path := writeUploadTestFile(t, "payload")
	rt := &pushRuntime{
		Backend:        backend,
		Logger:         slog.Default(),
		DRSObjectsRoot: t.TempDir(),
		Scope: pushScope{
			Organization: "org",
			Project:      "project",
		},
		Tuning: Tuning{MultiPartThreshold: 1},
	}

	if err := uploadFileForCandidate(rt, context.Background(), uploadCandidate{obj: uploadTestObject(7), sources: []string{path}}); err != nil {
		t.Fatalf("uploadFileForObject: %v", err)
	}

	want := sycommon.FileMetadata{Authorizations: map[string][]string{"org": {"project"}}}
	if !backend.initCalled {
		t.Fatal("multipart initializer was not called")
	}
	if !reflect.DeepEqual(backend.initMetadata, want) {
		t.Fatalf("multipart metadata = %#v, want %#v", backend.initMetadata, want)
	}
}

func TestScopedUploadMetadataRequiresCompleteScope(t *testing.T) {
	tests := []struct {
		name  string
		scope pushScope
		want  sycommon.FileMetadata
	}{
		{name: "empty"},
		{name: "organization only", scope: pushScope{Organization: "org"}},
		{name: "project only", scope: pushScope{Project: "project"}},
		{name: "whitespace organization", scope: pushScope{Organization: "  ", Project: "project"}},
		{name: "whitespace project", scope: pushScope{Organization: "org", Project: "  "}},
		{
			name:  "full scope",
			scope: pushScope{Organization: " org ", Project: " project "},
			want:  sycommon.FileMetadata{Authorizations: map[string][]string{"org": {"project"}}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := scopedUploadMetadata(&pushRuntime{Scope: test.scope}); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("scopedUploadMetadata = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestUploadFileForObjectRequiresBackend(t *testing.T) {
	path := writeUploadTestFile(t, "payload")
	rt := &pushRuntime{Logger: slog.Default()}

	err := uploadFileForCandidate(rt, context.Background(), uploadCandidate{obj: uploadTestObject(7), sources: []string{path}})
	if err == nil || !strings.Contains(err.Error(), "upload backend is required") {
		t.Fatalf("uploadFileForObject error = %v, want missing backend error", err)
	}
}

func TestStageVerifiedUploadSourceCleansPartialSnapshotOnChecksumMismatch(t *testing.T) {
	source := writeUploadTestFile(t, "changed payload")
	snapshotDir := filepath.Join(t.TempDir(), "staging")
	snapshot := filepath.Join(snapshotDir, "payload")
	wantChecksum := sha256.Sum256([]byte("expected payload"))

	err := stageVerifiedUploadSource(t.Context(), []string{source}, snapshot, hex.EncodeToString(wantChecksum[:]), int64(len("changed payload")))
	if err == nil || !strings.Contains(err.Error(), "changed or does not match SHA-256") {
		t.Fatalf("stageVerifiedUploadSource error = %v, want checksum mismatch", err)
	}
	if _, err := os.Stat(snapshot); !os.IsNotExist(err) {
		t.Fatalf("failed stage left a published snapshot, stat error = %v", err)
	}
	entries, err := os.ReadDir(snapshotDir)
	if err != nil {
		t.Fatalf("read staging directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed stage left temporary files: %v", entries)
	}
}
