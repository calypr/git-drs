// dedup-lfs shares storage between existing LFS cache objects and working files.
package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"

	"github.com/calypr/git-drs/pkg/git"
	"github.com/calypr/git-drs/pkg/lfs"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/transfer/download"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: go run ./scripts/dedup-lfs <repository>")
	}
	if err := os.Chdir(args[0]); err != nil {
		return err
	}
	root, err := git.WorktreeRoot(ctx)
	if err != nil {
		return err
	}
	objects, err := cache.ResolveObjectsRoot(ctx)
	if err != nil {
		return err
	}
	rawPaths, err := exec.CommandContext(ctx, "git", "-C", root, "ls-files", "-z", "--cached").Output()
	if err != nil {
		return fmt.Errorf("list tracked files: %w", err)
	}
	paths := strings.Split(strings.TrimSuffix(string(rawPaths), "\x00"), "\x00")
	indexed, err := lfs.ReadIndexPointers(ctx, root, paths)
	if err != nil {
		return err
	}
	fmt.Printf("Checking %d LFS pointers in %s\n", len(indexed), root)

	seen := make(map[string]struct{})
	counts := make(map[string]int)
	for _, path := range slices.Sorted(maps.Keys(indexed)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		info := indexed[path].Info
		if _, ok := seen[info.Oid]; ok {
			counts["skipped additional paths for cloned objects"]++
			continue
		}
		status, err := dedup(ctx, root, objects, info)
		if err != nil {
			return fmt.Errorf("%q: %w", path, err)
		}
		counts[status]++
		if status == "cloned" {
			seen[info.Oid] = struct{}{}
		}
	}
	for _, status := range slices.Sorted(maps.Keys(counts)) {
		fmt.Printf("%d %s\n", counts[status], status)
	}
	return nil
}

func dedup(ctx context.Context, root, objects string, info lfs.LfsFileInfo) (string, error) {
	checksum := info.SHA256
	if info.OidType == "sha256" && !info.Placeholder {
		checksum = info.Oid
	}
	if checksum == "" {
		return "skipped without a trusted SHA-256", nil
	}
	worktree, err := git.SafeWorktreePath(root, info.Name)
	if err != nil {
		return "skipped unsafe worktree paths", nil
	}
	objectPath, err := cache.ObjectPath(objects, info.Oid)
	if err != nil {
		return "", err
	}
	for _, path := range []string{worktree, objectPath} {
		stat, err := os.Lstat(path)
		if os.IsNotExist(err) || (err == nil && (!stat.Mode().IsRegular() || stat.Size() != info.Size)) {
			return "skipped missing or size-mismatched files", nil
		}
		if err != nil {
			return "", err
		}
	}

	clone, cleanup := cache.TryCloneTempFromPath(worktree, filepath.Dir(objectPath))
	if clone == nil {
		return "skipped where cloning was unavailable", nil
	}
	defer cleanup()
	defer clone.Close()
	valid, err := cache.FileMatchesSHA256Context(ctx, clone.Name(), checksum)
	if err != nil {
		return "", err
	}
	if !valid {
		return "skipped SHA-256 mismatches", nil
	}

	lock, err := cache.TryLockDownload(ctx, objectPath)
	if err != nil {
		return "", err
	}
	if lock == nil {
		return "skipped active downloads", nil
	}
	defer lock.Close()
	before, err := os.Lstat(objectPath)
	if os.IsNotExist(err) || (err == nil && (!before.Mode().IsRegular() || before.Size() != info.Size)) {
		return "skipped missing or size-mismatched files", nil
	}
	if err != nil {
		return "", err
	}
	if download.IncompleteDownloadCheckpoint(objectPath, info.Size) {
		return "skipped active downloads", nil
	}
	valid, err = cache.FileMatchesSHA256Context(ctx, objectPath, checksum)
	if os.IsNotExist(err) {
		return "skipped files that changed during the scan", nil
	}
	if err != nil {
		return "", err
	}
	if !valid {
		return "skipped SHA-256 mismatches", nil
	}
	if err := clone.Chmod(before.Mode().Perm()); err != nil {
		return "", err
	}
	if err := clone.Close(); err != nil {
		return "", err
	}
	after, err := os.Lstat(objectPath)
	if os.IsNotExist(err) || (err == nil && (!os.SameFile(before, after) || before.Mode() != after.Mode() || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()))) {
		return "skipped files that changed during the scan", nil
	}
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.Rename(clone.Name(), objectPath); err != nil {
		return "", err
	}
	return "cloned", nil
}
