package inventory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/calypr/git-drs/pkg/gitrepo/pointer"
)

// LfsFileInfo represents a Git LFS pointer discovered in Git history or CLI output.
type LfsFileInfo struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	Checkout    bool   `json:"checkout"`
	Downloaded  bool   `json:"downloaded"`
	IsPointer   bool   `json:"is_pointer,omitempty"`
	OidType     string `json:"oid_type"`
	Oid         string `json:"oid"`
	Version     string `json:"version"`
	SHA256      string `json:"sha256,omitempty"`
	Placeholder bool   `json:"placeholder,omitempty"`
}

func IsLFSTracked(path string) (bool, error) {
	if path == "" {
		return false, fmt.Errorf("path is empty")
	}

	cmd := exec.Command("git", "check-attr", "filter", "--", filepath.ToSlash(path))
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return false, fmt.Errorf("git check-attr failed: %w (%s)", err, out.String())
	}

	fields := strings.Split(out.String(), ":")
	if len(fields) < 3 {
		return false, nil
	}
	return isTrackedFilter(strings.TrimSpace(fields[2])), nil
}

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

// GetTrackedLfsFiles scans the current checkout and returns files that are LFS
// tracked according to Git attributes. Pointer metadata is taken from the
// worktree when still present, or from the index when the worktree has already
// been hydrated.
func GetTrackedLfsFiles(logger *slog.Logger) (map[string]LfsFileInfo, error) {
	repoDir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return GetTrackedLfsFilesAt(logger, repoDir)
}

// GetTrackedLfsFilesAt scans from a caller-selected repository directory.
func GetTrackedLfsFilesAt(logger *slog.Logger, repoDir string) (map[string]LfsFileInfo, error) {
	if logger == nil {
		return nil, fmt.Errorf("logger is required")
	}
	logger.Debug("Scanning current worktree for LFS-tracked files")
	ctx := context.Background()
	paths, err := listTrackedWorktreeFiles(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	return trackedLfsFilesFromPaths(ctx, repoDir, paths)
}

// GetTrackedLfsFilesInDirectory inventories only tracked files in the selected directory.
func GetTrackedLfsFilesInDirectory(ctx context.Context, repoDir, directory string, recursive bool) (map[string]LfsFileInfo, error) {
	args := []string{"ls-files", "-z", "--"}
	if directory != "." {
		args = append(args, ":(literal)"+directory+"/")
	}
	out, err := runGitCommand(ctx, repoDir, args...)
	if err != nil {
		return nil, fmt.Errorf("git ls-files failed: %w", err)
	}
	var paths []string
	for _, path := range strings.Split(out, "\x00") {
		if path != "" && (recursive || filepath.ToSlash(filepath.Dir(path)) == directory) {
			paths = append(paths, path)
		}
	}
	return trackedLfsFilesFromPaths(ctx, repoDir, paths)
}

func trackedLfsFilesFromPaths(ctx context.Context, repoDir string, paths []string) (map[string]LfsFileInfo, error) {
	tracked, err := filterLfsTrackedPaths(ctx, repoDir, paths)
	if err != nil {
		return nil, err
	}
	files := make(map[string]LfsFileInfo, len(tracked))
	indexMisses := make([]string, 0, len(tracked))
	for _, path := range tracked {
		if info, ok := readWorktreePointerInfo(repoDir, path); ok {
			files[path] = info
			continue
		}
		indexMisses = append(indexMisses, path)
	}
	indexFiles, err := ReadIndexPointers(ctx, repoDir, indexMisses)
	if err != nil {
		return nil, err
	}
	for path, pointer := range indexFiles {
		files[path] = pointer.Info
	}
	return files, nil
}

type IndexPointer struct {
	Info    LfsFileInfo
	Content string
}

// ReadIndexPointers returns pointers for exact paths whose index
// entries are stage-zero regular files. Paths are matched as raw Git path
// bytes and never passed as command-line arguments.
func ReadIndexPointers(ctx context.Context, repoDir string, paths []string) (map[string]IndexPointer, error) {
	files := make(map[string]IndexPointer, len(paths))
	if len(paths) == 0 {
		return files, nil
	}

	wanted := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		wanted[filepath.ToSlash(path)] = struct{}{}
	}
	index, err := runGitCommand(ctx, repoDir, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, fmt.Errorf("git ls-files --stage failed: %w", err)
	}

	pathOIDs := make(map[string]string, len(paths))
	for _, entry := range strings.Split(index, "\x00") {
		metadata, path, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		if _, ok := wanted[path]; !ok {
			continue
		}
		fields := strings.Fields(metadata)
		if len(fields) != 3 || fields[2] != "0" || (fields[0] != "100644" && fields[0] != "100755") {
			continue
		}
		pathOIDs[path] = fields[1]
	}
	if len(pathOIDs) == 0 {
		return files, nil
	}

	pathsByOID := make(map[string][]string, len(pathOIDs))
	objectIDs := make([]string, 0, len(pathOIDs))
	seenOIDs := make(map[string]struct{}, len(pathOIDs))
	for path, oid := range pathOIDs {
		pathsByOID[oid] = append(pathsByOID[oid], path)
		if _, ok := seenOIDs[oid]; !ok {
			seenOIDs[oid] = struct{}{}
			objectIDs = append(objectIDs, oid)
		}
	}

	err = scanSmallGitBlobs(ctx, repoDir, objectIDs, func(oid string, payload []byte) {
		if !bytes.Contains(payload, []byte("version ")) {
			return
		}
		blob := string(payload)
		pointer, ok := pointer.Parse(blob)
		if !ok {
			return
		}
		for _, path := range pathsByOID[oid] {
			files[path] = IndexPointer{Content: blob, Info: LfsFileInfo{
				Name:        path,
				Size:        pointer.Size,
				IsPointer:   false,
				OidType:     pointer.OidType,
				Oid:         pointer.Oid,
				Version:     pointer.Version,
				SHA256:      pointer.SHA256,
				Placeholder: pointer.Placeholder,
			}}
		}
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// GetTrackedLfsFileAt reads one exact repository-relative path from the
// current worktree. It checks the path's Git attributes and index entry
// directly, so callers that select one path do not need a full inventory.
func GetTrackedLfsFileAt(ctx context.Context, repoDir, path string) (LfsFileInfo, bool, error) {
	if repoDir == "" {
		return LfsFileInfo{}, false, fmt.Errorf("repository root is required")
	}
	if path == "" {
		return LfsFileInfo{}, false, fmt.Errorf("path is empty")
	}

	path = filepath.ToSlash(path)
	if path == "." || filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, "../") {
		return LfsFileInfo{}, false, nil
	}
	pathspec := ":(literal)" + path
	index, err := runGitCommand(ctx, repoDir, "ls-files", "--stage", "-z", "--", pathspec)
	if err != nil {
		return LfsFileInfo{}, false, fmt.Errorf("git ls-files failed for %q: %w", path, err)
	}

	var indexed bool
	var stageZeroOID string
	for _, entry := range strings.Split(index, "\x00") {
		metadata, indexedPath, ok := strings.Cut(entry, "\t")
		if !ok || indexedPath != path {
			continue
		}
		indexed = true
		fields := strings.Fields(metadata)
		if len(fields) == 3 && fields[2] == "0" && (fields[0] == "100644" || fields[0] == "100755") {
			stageZeroOID = fields[1]
		}
	}
	if !indexed {
		return LfsFileInfo{}, false, nil
	}

	attributes, err := runGitCommand(ctx, repoDir, "check-attr", "-z", "filter", "--", path)
	if err != nil {
		return LfsFileInfo{}, false, fmt.Errorf("git check-attr failed for %q: %w", path, err)
	}
	fields := strings.Split(attributes, "\x00")
	if len(fields) < 3 || fields[0] != path || fields[1] != "filter" || !isTrackedFilter(fields[2]) {
		return LfsFileInfo{}, false, nil
	}

	if info, ok := readWorktreePointerInfo(repoDir, path); ok {
		return info, true, nil
	}
	if stageZeroOID == "" {
		return LfsFileInfo{}, false, nil
	}
	blob, err := runGitCommand(ctx, repoDir, "cat-file", "blob", stageZeroOID)
	if err != nil {
		return LfsFileInfo{}, false, nil
	}
	pointer, ok := pointer.Parse(blob)
	if !ok {
		return LfsFileInfo{}, false, nil
	}
	return LfsFileInfo{
		Name:        path,
		Size:        pointer.Size,
		IsPointer:   false,
		OidType:     pointer.OidType,
		Oid:         pointer.Oid,
		Version:     pointer.Version,
		SHA256:      pointer.SHA256,
		Placeholder: pointer.Placeholder,
	}, true, nil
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

func listTrackedWorktreeFiles(ctx context.Context, repoDir string) ([]string, error) {
	out, err := runGitCommand(ctx, repoDir, "ls-files", "-z")
	if err != nil {
		return nil, fmt.Errorf("git ls-files failed: %w", err)
	}
	raw := strings.Split(out, "\x00")
	paths := make([]string, 0, len(raw))
	for _, entry := range raw {
		if entry == "" {
			continue
		}
		paths = append(paths, entry)
	}
	return paths, nil
}

func filterLfsTrackedPaths(ctx context.Context, repoDir string, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}

	cmd := exec.CommandContext(ctx, "git", "check-attr", "-z", "--stdin", "filter")
	cmd.Dir = repoDir
	cmd.Stdin = strings.NewReader(strings.Join(paths, "\x00") + "\x00")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("git check-attr failed: %s", msg)
	}

	raw := strings.Split(stdout.String(), "\x00")
	filtered := make([]string, 0, len(paths))
	for i := 0; i+2 < len(raw); i += 3 {
		path := raw[i]
		attr := strings.TrimSpace(raw[i+1])
		value := strings.TrimSpace(raw[i+2])
		if path == "" || attr != "filter" {
			continue
		}
		if isTrackedFilter(value) {
			filtered = append(filtered, path)
		}
	}
	return filtered, nil
}

func isTrackedFilter(value string) bool {
	switch strings.TrimSpace(value) {
	case "lfs", "drs":
		return true
	default:
		return false
	}
}

func readWorktreePointerInfo(repoDir, path string) (LfsFileInfo, bool) {
	file, err := os.Open(filepath.Join(repoDir, filepath.FromSlash(path)))
	if err != nil {
		return LfsFileInfo{}, false
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > pointer.MaxFileBytes {
		return LfsFileInfo{}, false
	}
	payload, err := io.ReadAll(io.LimitReader(file, pointer.MaxFileBytes+1))
	if err != nil || int64(len(payload)) > pointer.MaxFileBytes {
		return LfsFileInfo{}, false
	}
	pointer, ok := pointer.Parse(string(payload))
	if !ok {
		return LfsFileInfo{}, false
	}
	return LfsFileInfo{
		Name:        path,
		Size:        pointer.Size,
		IsPointer:   true,
		OidType:     pointer.OidType,
		Oid:         pointer.Oid,
		Version:     pointer.Version,
		SHA256:      pointer.SHA256,
		Placeholder: pointer.Placeholder,
	}, true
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

func runGitCommand(ctx context.Context, repoDir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repoDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("%s", msg)
	}
	return stdout.String(), nil
}
