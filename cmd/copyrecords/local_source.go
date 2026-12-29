package copyrecords

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	drsobject "github.com/calypr/git-drs/pkg/drs/record"
	gitcache "github.com/calypr/git-drs/pkg/gitrepo/cache"
	gitinventory "github.com/calypr/git-drs/pkg/gitrepo/inventory"
	gitpaths "github.com/calypr/git-drs/pkg/gitrepo/paths"
	gitpointer "github.com/calypr/git-drs/pkg/gitrepo/pointer"

	"github.com/calypr/git-drs/pkg/logger"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

var (
	loadTrackedLfsFiles = func(logger *slog.Logger) (map[string]gitinventory.LfsFileInfo, error) {
		root, err := gitpaths.WorktreeRoot(context.Background())
		if err != nil {
			return nil, fmt.Errorf("resolve repository root: %w", err)
		}
		return gitinventory.GetTrackedLfsFilesAt(logger, root)
	}
	readLocalDRSObject = func(oid string) (*drsapi.DrsObject, error) {
		root, err := gitpaths.ResolveDRSObjectsDir(context.Background())
		if err != nil {
			return nil, fmt.Errorf("resolve local DRS objects: %w", err)
		}
		return drsobject.ReadObject(root, oid)
	}
)

func loadLocalSource(ctx context.Context, include []string) ([]*drsapi.DrsObject, error) {
	worktree, err := gitpaths.WorktreeRoot(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve repository root: %w", err)
	}
	objectsRoot, err := gitcache.ResolveObjectsRoot(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve LFS objects root: %w", err)
	}

	inventory, err := loadTrackedLfsFiles(logger.NewNoOpLogger())
	if err != nil {
		return nil, fmt.Errorf("load tracked LFS files: %w", err)
	}
	include, err = normalizeIncludedPaths(include)
	if err != nil {
		return nil, err
	}

	out := make([]*drsapi.DrsObject, 0, len(inventory))
	seenOIDs := make(map[string]struct{}, len(inventory))
	for path, info := range inventory {
		if !isIncludedLocalPath(path, include) {
			continue
		}
		oid := strings.TrimSpace(strings.TrimPrefix(info.Oid, "sha256:"))
		if oid == "" {
			continue
		}
		if _, seen := seenOIDs[oid]; seen {
			continue
		}
		seenOIDs[oid] = struct{}{}

		obj, err := readLocalDRSObject(oid)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read local DRS metadata for tracked oid %s at %s: %w", oid, path, err)
			}
			obj, err = localDRSObjectFromPayload(ctx, worktree, path, info, oid, objectsRoot)
			if err != nil {
				return nil, fmt.Errorf("tracked oid %s for path %s is missing local DRS metadata and no matching local payload was found: %w", oid, path, err)
			}
			fmt.Fprintf(os.Stderr, "copy-records: reconstructed missing local metadata for %s from verified payload\n", path)
		}
		out = append(out, obj)
	}
	return out, nil
}

func includedLocalSHA256(include []string) (map[string]struct{}, error) {
	include, err := normalizeIncludedPaths(include)
	if err != nil {
		return nil, err
	}
	inventory, err := loadTrackedLfsFiles(logger.NewNoOpLogger())
	if err != nil {
		return nil, fmt.Errorf("load tracked LFS files for --include-path: %w", err)
	}
	hashes := make(map[string]struct{})
	matchedPaths := 0
	for path, info := range inventory {
		if !isIncludedLocalPath(path, include) {
			continue
		}
		matchedPaths++
		oid := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(info.Oid, "sha256:")))
		if gitpointer.IsDRSURI(oid) {
			oid = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(info.SHA256, "sha256:")))
		}
		if oid != "" {
			hashes[oid] = struct{}{}
		}
	}
	if matchedPaths == 0 {
		return nil, fmt.Errorf("--include-path matched no tracked files in the current repository")
	}
	if len(hashes) == 0 {
		return nil, fmt.Errorf("files matched by --include-path have no SHA-256 checksums")
	}
	return hashes, nil
}

func normalizeIncludedPaths(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		path := filepath.ToSlash(filepath.Clean(raw))
		path = strings.TrimPrefix(path, "./")
		if path == "" || path == "." {
			return nil, fmt.Errorf("invalid --include-path %q: expected a repository-relative file or directory", raw)
		}
		if filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, "../") {
			return nil, fmt.Errorf("invalid --include-path %q: path must stay within the repository", raw)
		}
		out = append(out, strings.TrimSuffix(path, "/"))
	}
	return out, nil
}

func isIncludedLocalPath(path string, include []string) bool {
	if len(include) == 0 {
		return true
	}
	path = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(path)), "./")
	for _, prefix := range include {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

func localDRSObjectFromPayload(ctx context.Context, worktree, path string, info gitinventory.LfsFileInfo, oid, cacheRoot string) (*drsapi.DrsObject, error) {
	payloadPath := path
	if !filepath.IsAbs(payloadPath) {
		payloadPath = filepath.Join(worktree, path)
	}
	candidates := []string{payloadPath}
	if cachePath, err := gitcache.ObjectPath(cacheRoot, oid); err == nil {
		candidates = append([]string{cachePath}, candidates...)
	}
	for _, candidate := range candidates {
		stat, err := os.Stat(candidate)
		if os.IsNotExist(err) || (err == nil && (stat.IsDir() || stat.Size() != info.Size)) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("stat payload %s: %w", candidate, err)
		}
		matches, err := gitcache.FileMatchesSHA256Context(ctx, candidate, oid)
		if err != nil {
			return nil, fmt.Errorf("hash payload %s: %w", candidate, err)
		}
		if matches {
			name := filepath.Base(path)
			return &drsapi.DrsObject{Name: &name, Size: stat.Size(), Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}}, nil
		}
	}
	return nil, fmt.Errorf("expected sha256 %s and size %d", oid, info.Size)
}
