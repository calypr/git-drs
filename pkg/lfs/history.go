package lfs

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

// PointerInventoryForObjects returns every LFS/DRS pointer blob reachable from
// targets but not reachable from exclusions. The subtraction is performed on
// Git objects, rather than paths, so pointers introduced and later deleted
// inside the pending history are still discovered.
func PointerInventoryForObjects(ctx context.Context, targets, exclusions []string) (map[string]LfsFileInfo, error) {
	if len(targets) == 0 {
		return map[string]LfsFileInfo{}, nil
	}

	args := []string{"rev-list", "--objects", "--no-object-names"}
	args = append(args, targets...)
	if len(exclusions) > 0 {
		args = append(args, "--not")
		args = append(args, exclusions...)
	}
	out, err := runHistoryGit(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("git rev-list for LFS history: %w", err)
	}

	var objectIDs []string
	seen := make(map[string]struct{})
	for record := range bytes.SplitSeq(out, []byte{'\n'}) {
		if len(record) == 0 {
			continue
		}
		oid := string(record)
		if _, ok := seen[oid]; ok {
			continue
		}
		seen[oid] = struct{}{}
		objectIDs = append(objectIDs, oid)
	}
	if len(objectIDs) == 0 {
		return map[string]LfsFileInfo{}, nil
	}

	var pointers []pointerBlob
	err = scanSmallGitBlobs(ctx, "", objectIDs, func(oid string, data []byte) {
		if !bytes.Contains(data, []byte("version ")) {
			return
		}
		if parsed, ok := pointer.Parse(string(data)); ok {
			pointers = append(pointers, pointerBlob{blobOID: oid, Pointer: parsed})
		}
	})
	if err != nil {
		return nil, fmt.Errorf("scan Git history for pointers: %w", err)
	}
	pathsByOID, err := pathsForHistoricalPointers(ctx, targets, exclusions, pointers)
	if err != nil {
		return nil, err
	}
	files := make(map[string]LfsFileInfo, len(pointers))
	for _, pointer := range pointers {
		paths := pathsByOID[pointer.blobOID]
		if len(paths) == 0 {
			paths = []string{pointer.Oid}
		}
		for _, path := range paths {
			key := path
			if _, exists := files[key]; exists {
				// Git paths cannot contain NUL. Preserve each blob/path pair
				// even when several historical blobs share the same path.
				key = path + "\x00" + pointer.blobOID
			}
			files[key] = LfsFileInfo{
				Name:        path,
				Size:        pointer.Size,
				IsPointer:   true,
				OidType:     pointer.OidType,
				Oid:         pointer.Oid,
				Placeholder: pointer.Placeholder,
			}
		}
	}
	return files, nil
}

func pathsForHistoricalPointers(ctx context.Context, targets, exclusions []string, pointers []pointerBlob) (map[string][]string, error) {
	paths := make(map[string][]string, len(pointers))
	if len(pointers) == 0 {
		return paths, nil
	}
	seenPaths := make(map[string]map[string]struct{}, len(pointers))
	wanted := make(map[string]struct{}, len(pointers))
	for _, pointer := range pointers {
		wanted[pointer.blobOID] = struct{}{}
	}
	args := []string{"log", "--raw", "-z", "--no-abbrev", "--root", "--no-renames", "-m", "--format="}
	args = append(args, targets...)
	if len(exclusions) > 0 {
		args = append(args, "--not")
		args = append(args, exclusions...)
	}
	out, err := runHistoryGit(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("git log for LFS paths: %w", err)
	}
	records := bytes.Split(out, []byte{0})
	for i := 0; i+1 < len(records); i += 2 {
		metadata := strings.TrimSpace(string(records[i]))
		if !strings.HasPrefix(metadata, ":") {
			continue
		}
		fields := strings.Fields(metadata[1:])
		if len(fields) < 5 {
			continue
		}
		path := string(records[i+1])
		for _, oid := range []string{fields[2], fields[3]} {
			if _, ok := wanted[oid]; !ok {
				continue
			}
			if seenPaths[oid] == nil {
				seenPaths[oid] = make(map[string]struct{})
			}
			if _, exists := seenPaths[oid][path]; exists {
				continue
			}
			seenPaths[oid][path] = struct{}{}
			paths[oid] = append(paths[oid], path)
		}
	}
	return paths, nil
}

type pointerBlob struct {
	blobOID string
	pointer.Pointer
}

func runHistoryGit(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}
