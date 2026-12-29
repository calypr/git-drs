package copyrecords

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/calypr/git-drs/pkg/drs/connection"
	"github.com/calypr/git-drs/pkg/drs/reconcile"
	gitinventory "github.com/calypr/git-drs/pkg/gitrepo/inventory"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	syclient "github.com/calypr/syfon/client"

	"github.com/calypr/git-drs/pkg/drs/config"

	drsapi "github.com/calypr/syfon/apigen/drs"
)

func TestLoadLocalSourceRecords_DedupesTrackedOIDs(t *testing.T) {
	oldTracked := loadTrackedLfsFiles
	oldRead := readLocalDRSObject
	t.Cleanup(func() {
		loadTrackedLfsFiles = oldTracked
		readLocalDRSObject = oldRead
	})

	loadTrackedLfsFiles = func(_ *slog.Logger) (map[string]gitinventory.LfsFileInfo, error) {
		return map[string]gitinventory.LfsFileInfo{
			"data/a.bin": {Name: "data/a.bin", Oid: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Size: 10},
			"data/b.bin": {Name: "data/b.bin", Oid: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Size: 10},
		}, nil
	}
	loadCount := 0
	readLocalDRSObject = func(oid string) (*drsapi.DrsObject, error) {
		loadCount++
		name := "source.bin"
		methods := []drsapi.AccessMethod{{
			Type:      drsapi.AccessMethodTypeS3,
			AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/key"},
		}}
		return &drsapi.DrsObject{
			Id:            "did-1",
			Name:          &name,
			Checksums:     []drsapi.Checksum{{Type: "sha256", Checksum: oid}},
			Size:          10,
			AccessMethods: &methods,
		}, nil
	}

	records, err := loadLocalSource(t.Context(), nil)
	if err != nil {
		t.Fatalf("loadLocalSourceRecords error: %v", err)
	}
	if loadCount != 1 {
		t.Fatalf("expected one local object load, got %d", loadCount)
	}
	if len(records) != 1 {
		t.Fatalf("expected one deduped record, got %d", len(records))
	}
	rec := records[0]
	if rec.AccessMethods == nil || len(*rec.AccessMethods) != 1 {
		t.Fatalf("expected access methods preserved, got %+v", rec.AccessMethods)
	}
}

func TestLoadLocalSourceRecords_MissingLocalObjectFailsClearly(t *testing.T) {
	oldTracked := loadTrackedLfsFiles
	oldRead := readLocalDRSObject
	t.Cleanup(func() {
		loadTrackedLfsFiles = oldTracked
		readLocalDRSObject = oldRead
	})

	loadTrackedLfsFiles = func(_ *slog.Logger) (map[string]gitinventory.LfsFileInfo, error) {
		return map[string]gitinventory.LfsFileInfo{
			"data/a.bin": {Name: "data/a.bin", Oid: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Size: 10},
		}, nil
	}
	readLocalDRSObject = func(oid string) (*drsapi.DrsObject, error) {
		return nil, os.ErrNotExist
	}

	_, err := loadLocalSource(t.Context(), nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if got := err.Error(); !strings.Contains(got, "tracked oid bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb for path data/a.bin is missing local DRS metadata and no matching local payload was found") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadLocalSourceRecords_ReconstructsMissingMetadataFromPayload(t *testing.T) {
	oldTracked := loadTrackedLfsFiles
	oldRead := readLocalDRSObject
	t.Cleanup(func() {
		loadTrackedLfsFiles = oldTracked
		readLocalDRSObject = oldRead
	})

	payload := []byte("local payload")
	oid := fmt.Sprintf("%x", sha256.Sum256(payload))
	path := filepath.Join(t.TempDir(), "data.bin")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	loadTrackedLfsFiles = func(_ *slog.Logger) (map[string]gitinventory.LfsFileInfo, error) {
		return map[string]gitinventory.LfsFileInfo{path: {Name: path, Oid: "sha256:" + oid, Size: int64(len(payload))}}, nil
	}
	readLocalDRSObject = func(string) (*drsapi.DrsObject, error) { return nil, os.ErrNotExist }

	records, err := loadLocalSource(t.Context(), nil)
	if err != nil {
		t.Fatalf("loadLocalSourceRecords error: %v", err)
	}
	if len(records) != 1 || len(records[0].Checksums) != 1 || records[0].Checksums[0].Checksum != oid || records[0].Name == nil || *records[0].Name != "data.bin" {
		t.Fatalf("unexpected reconstructed record: %+v", records)
	}
}

func TestLoadLocalSourceRecordsSurfacesMalformedMetadata(t *testing.T) {
	oldTracked := loadTrackedLfsFiles
	oldRead := readLocalDRSObject
	t.Cleanup(func() {
		loadTrackedLfsFiles = oldTracked
		readLocalDRSObject = oldRead
	})

	loadTrackedLfsFiles = func(_ *slog.Logger) (map[string]gitinventory.LfsFileInfo, error) {
		return map[string]gitinventory.LfsFileInfo{
			"data.bin": {Name: "data.bin", Oid: "sha256:" + strings.Repeat("a", 64), Size: 4},
		}, nil
	}
	readLocalDRSObject = func(string) (*drsapi.DrsObject, error) {
		return nil, errors.New("malformed local DRS metadata")
	}

	_, err := loadLocalSource(t.Context(), nil)
	if err == nil || !strings.Contains(err.Error(), "malformed local DRS metadata") {
		t.Fatalf("expected metadata error, got %v", err)
	}
}

func TestCopy_RejectsLocalSourceAndTarget(t *testing.T) {
	oldLoadCfg := loadCopyConfig
	t.Cleanup(func() {
		loadCopyConfig = oldLoadCfg
	})
	loadCopyConfig = func() (*config.Config, error) {
		return &config.Config{}, nil
	}

	err := copyRecords(t.Context(), slog.Default(), "local", "local", "Org/Proj", options{})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "source and target cannot both be local") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLocalSentinel_DoesNotShadowRemoteNamedLocal(t *testing.T) {
	cfg := &config.Config{Remotes: map[config.Remote]config.RemoteSelect{
		"local": {Local: &config.LocalRemote{BaseURL: "http://example.test"}},
	}}

	if isLocalSentinel(cfg, "local") {
		t.Fatal("configured remote named local must not be treated as repo-local")
	}
	if !isLocalSentinel(cfg, "@local") {
		t.Fatal("@local must always mean repo-local")
	}
}

func TestCopy_MissingSourceRemoteListsConfiguredRemotes(t *testing.T) {
	oldLoadCfg := loadCopyConfig
	t.Cleanup(func() {
		loadCopyConfig = oldLoadCfg
	})
	loadCopyConfig = func() (*config.Config, error) {
		return &config.Config{
			DefaultRemote: "origin",
			Remotes: map[config.Remote]config.RemoteSelect{
				"origin": {Local: &config.LocalRemote{BaseURL: "http://origin.example.test"}},
				"prod":   {Local: &config.LocalRemote{BaseURL: "http://prod.example.test"}},
			},
		}, nil
	}

	err := copyRecords(t.Context(), slog.Default(), "dev", "local", "Org/Proj", options{})
	if err == nil {
		t.Fatal("expected error")
	}
	got := err.Error()
	if !strings.Contains(got, `source remote "dev" not found`) ||
		!strings.Contains(got, "Available remotes: origin, prod") ||
		!strings.Contains(got, "git drs remote list") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCopyOpensOnlyTheRemoteSide(t *testing.T) {
	for _, tt := range []struct {
		name, source, target string
		localSource          bool
	}{
		{name: "local source", source: "@local", target: "dev", localSource: true},
		{name: "local target", source: "dev", target: "@local"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			oldConfig, oldRuntime := loadCopyConfig, newCopyRuntime
			oldTrack, oldRead := loadTrackedLfsFiles, readLocalDRSObject
			oldCopyObjects, oldCopyRemote := copyFromObjects, copyFromRemote
			t.Cleanup(func() {
				loadCopyConfig, newCopyRuntime = oldConfig, oldRuntime
				loadTrackedLfsFiles, readLocalDRSObject = oldTrack, oldRead
				copyFromObjects, copyFromRemote = oldCopyObjects, oldCopyRemote
			})
			loadCopyConfig = func() (*config.Config, error) {
				return &config.Config{Remotes: map[config.Remote]config.RemoteSelect{
					"dev": {Local: &config.LocalRemote{BaseURL: "http://example.test"}},
				}}, nil
			}
			sdk, err := syclient.New("http://example.test")
			if err != nil {
				t.Fatal(err)
			}
			var opened []config.Remote
			newCopyRuntime = func(_ *config.Config, name config.Remote, _ *slog.Logger) (*connection.Connection, error) {
				opened = append(opened, name)
				return &connection.Connection{Client: sdk}, nil
			}
			loadTrackedLfsFiles = func(*slog.Logger) (map[string]gitinventory.LfsFileInfo, error) {
				return map[string]gitinventory.LfsFileInfo{"file": {Oid: strings.Repeat("a", 64)}}, nil
			}
			readLocalDRSObject = func(string) (*drsapi.DrsObject, error) { return &drsapi.DrsObject{Id: "did-1"}, nil }
			var copied bool
			copyFromObjects = func(_ context.Context, _ *slog.Logger, source []*drsapi.DrsObject, _ reconcile.Target, org, project string, _ reconcile.Options) (reconcile.Stats, error) {
				if !tt.localSource || org != "Org" || project != "Proj" || len(source) != 1 || source[0].Id != "did-1" {
					t.Fatal("unexpected local source copy")
				}
				copied = true
				return reconcile.Stats{}, nil
			}
			copyFromRemote = func(_ context.Context, _ *slog.Logger, source *internalapi.ClientWithResponses, _ reconcile.Target, org, project string, _ reconcile.Options, _ map[string]struct{}) (reconcile.Stats, error) {
				if tt.localSource || org != "Org" || project != "Proj" || source != sdk.InternalAPI() {
					t.Fatal("unexpected remote source copy")
				}
				copied = true
				return reconcile.Stats{}, nil
			}

			if err := copyRecords(t.Context(), slog.Default(), tt.source, tt.target, "Org/Proj", options{}); err != nil {
				t.Fatal(err)
			}
			if !copied || len(opened) != 1 || opened[0] != "dev" {
				t.Fatalf("unexpected copy route: copied=%v remotes=%v", copied, opened)
			}
		})
	}
}
