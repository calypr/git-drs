package lfs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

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
