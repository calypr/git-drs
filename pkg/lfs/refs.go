package lfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"

	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

// GetLfsFilesForRefs scans arbitrary refs or SHAs and returns the LFS pointer
// files present in those trees.
func GetLfsFilesForRefs(refs []string, logger *slog.Logger) (map[string]LfsFileInfo, error) {
	if logger == nil {
		return nil, fmt.Errorf("logger is required")
	}
	repoDir, err := os.Getwd()
	if err != nil {
		return nil, err
	}

	ctx := context.Background()
	lfsFileMap := make(map[string]LfsFileInfo)
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if _, ok := seen[ref]; ok {
			continue
		}
		seen[ref] = struct{}{}
		if err := addFilesFromRef(ctx, repoDir, ref, lfsFileMap); err != nil {
			return nil, err
		}
	}
	return lfsFileMap, nil
}

// GetReachablePointerFilesForRef scans a Git ref/tree and returns valid Git
// LFS/DRS pointer blobs reachable from that tree.
func GetReachablePointerFilesForRef(ref string, logger *slog.Logger) (map[string]LfsFileInfo, error) {
	repoDir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return GetReachablePointerFilesForRefInRepository(context.Background(), repoDir, ref, logger)
}

// GetReachablePointerFilesForRefInRepository scans pointer blobs from ref in
// repositoryRoot. It reads Git objects rather than worktree files, so the
// result is stable when some or all LFS files have been hydrated.
func GetReachablePointerFilesForRefInRepository(ctx context.Context, repositoryRoot, ref string, logger *slog.Logger) (map[string]LfsFileInfo, error) {
	if logger == nil {
		return nil, fmt.Errorf("logger is required")
	}
	if repositoryRoot == "" {
		return nil, fmt.Errorf("repository root is required")
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = "HEAD"
	}
	files := make(map[string]LfsFileInfo)
	if err := addFilesFromRef(ctx, repositoryRoot, ref, files); err != nil {
		return nil, err
	}
	return files, nil
}

func AddReachablePlaceholders(ctx context.Context, ref string, files map[string]LfsFileInfo) error {
	repoDir, err := os.Getwd()
	if err != nil {
		return err
	}
	paths, err := grepRefPaths(ctx, repoDir, ref, pointer.PlaceholderMarker)
	if err != nil {
		return fmt.Errorf("git grep failed for %s: %w", ref, err)
	}
	candidates := make(map[string]LfsFileInfo, len(paths))
	if err := addFilesFromPaths(ctx, repoDir, ref, paths, candidates); err != nil {
		return err
	}
	for path, file := range candidates {
		if file.Placeholder {
			files[path] = file
		}
	}
	return nil
}
func addFilesFromRef(ctx context.Context, repoDir, ref string, lfsFileMap map[string]LfsFileInfo) error {
	paths, err := grepRefPaths(ctx, repoDir, ref, "https://git-lfs.github.com/spec/v1", "https://calypr.github.io/spec/v1")
	if err != nil {
		return fmt.Errorf("git grep failed for %s: %w", ref, err)
	}
	return addFilesFromPaths(ctx, repoDir, ref, paths, lfsFileMap)
}

func addFilesFromPaths(ctx context.Context, repoDir, ref string, paths []string, lfsFileMap map[string]LfsFileInfo) error {
	if len(paths) == 0 {
		return nil
	}

	blobs, err := readRefBlobsBatch(ctx, repoDir, ref, paths)
	if err != nil {
		return fmt.Errorf("git cat-file batch failed for %s: %w", ref, err)
	}
	for path, blob := range blobs {
		pointer, ok := pointer.Parse(blob)
		if !ok {
			continue
		}
		lfsFileMap[path] = LfsFileInfo{
			Name:        path,
			Size:        pointer.Size,
			IsPointer:   true,
			OidType:     pointer.OidType,
			Oid:         pointer.Oid,
			Version:     pointer.Version,
			SHA256:      pointer.SHA256,
			Placeholder: pointer.Placeholder,
		}
	}

	return nil
}

func readRefBlobsBatch(ctx context.Context, repoDir, ref string, paths []string) (map[string]string, error) {
	if len(paths) == 0 {
		return map[string]string{}, nil
	}
	tree, err := runGitCommand(ctx, repoDir, "ls-tree", "-r", "-z", "--full-tree", ref)
	if err != nil {
		return nil, fmt.Errorf("git ls-tree for %s: %w", ref, err)
	}
	wanted := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		wanted[path] = struct{}{}
	}
	objectIDs := make(map[string]string, len(paths))
	for _, entry := range strings.Split(tree, "\x00") {
		metadata, path, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		if _, ok := wanted[path]; !ok {
			continue
		}
		fields := strings.Fields(metadata)
		if len(fields) == 3 && fields[1] == "blob" {
			objectIDs[path] = fields[2]
		}
	}
	pathsByOID := make(map[string][]string, len(paths))
	specs := make([]string, 0, len(paths))
	for _, path := range paths {
		oid, ok := objectIDs[path]
		if !ok {
			return nil, fmt.Errorf("pointer path %q is absent from ref %s", path, ref)
		}
		if len(pathsByOID[oid]) == 0 {
			specs = append(specs, oid)
		}
		pathsByOID[oid] = append(pathsByOID[oid], path)
	}

	blobs := make(map[string]string, len(paths))
	err = scanSmallGitBlobs(ctx, repoDir, specs, func(oid string, data []byte) {
		blob := string(data)
		for _, path := range pathsByOID[oid] {
			blobs[path] = blob
		}
	})
	return blobs, err
}
func grepRefPaths(ctx context.Context, repoDir, ref string, patterns ...string) ([]string, error) {
	args := []string{"grep", "-z", "-l", "-F"}
	for _, pattern := range patterns {
		args = append(args, "-e", pattern)
	}
	args = append(args, ref, "--")
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repoDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s", msg)
	}

	raw := strings.Split(stdout.String(), "\x00")
	paths := make([]string, 0, len(raw))
	prefix := ref + ":"
	for _, entry := range raw {
		if entry == "" {
			continue
		}
		path := entry
		if strings.HasPrefix(path, prefix) {
			path = strings.TrimPrefix(path, prefix)
		}
		paths = append(paths, path)
	}
	return paths, nil
}
