package lfs

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

type IndexPointer struct {
	Info    LfsFileInfo
	Content string
}

// ReadIndexPointers returns pointers for exact paths whose index
// entries are stage-zero regular files. Paths are matched as raw Git path
// bytes after an optional literal pathspec filter for small selections.
func ReadIndexPointers(ctx context.Context, repoDir string, paths []string) (map[string]IndexPointer, error) {
	files := make(map[string]IndexPointer, len(paths))
	if len(paths) == 0 {
		return files, nil
	}

	wanted := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		wanted[filepath.ToSlash(path)] = struct{}{}
	}
	index, err := listPointerIndexEntries(ctx, repoDir, wanted)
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

func listPointerIndexEntries(ctx context.Context, repoDir string, wanted map[string]struct{}) (string, error) {
	const maxPathspecs = 128
	const maxPathspecBytes = 16 << 10
	args := []string{"ls-files", "--stage", "-z"}
	if len(wanted) <= maxPathspecs {
		filtered := append(args, "--")
		pathspecBytes := 0
		for path := range wanted {
			pathspec := ":(literal)" + path
			pathspecBytes += len(pathspec) + 1
			if path == "" || strings.ContainsRune(path, 0) || pathspecBytes > maxPathspecBytes {
				return runGitCommand(ctx, repoDir, args...)
			}
			filtered = append(filtered, pathspec)
		}
		index, err := runGitCommand(ctx, repoDir, filtered...)
		if err == nil || ctx.Err() != nil {
			return index, err
		}
		// Git may reject paths outside the worktree or beyond a symlink.
		// The full listing can still return matches for the other paths.
	}
	return runGitCommand(ctx, repoDir, args...)
}
