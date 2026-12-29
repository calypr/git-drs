package precommit

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/calypr/git-drs/pkg/gitrepo/pathcache"
)

func handleUpsert(ctx context.Context, cache *pathcache.Cache, path, now string) error {
	oid, isLFS, err := stagedLFSOID(ctx, path)
	if err != nil {
		return fmt.Errorf("read staged pointer for %q: %w", path, err)
	}
	if !isLFS {
		_, _, clearErr := clearPathBookkeeping(cache, path, now)
		return clearErr
	}

	prev, prevExists, err := pathcache.ReadPathEntry(cache, path)
	if err != nil {
		return err
	}

	if err := pathcache.WritePathEntry(cache, pathcache.PathEntry{
		Path:      path,
		LFSOID:    oid,
		UpdatedAt: now,
	}); err != nil {
		return err
	}

	contentChanged := prevExists && prev != nil && prev.LFSOID != oid
	if err := pathcache.UpsertOIDPath(cache, oid, "", path, "", now, contentChanged); err != nil {
		return err
	}
	if contentChanged {
		if err := pathcache.RemoveOIDPath(cache, prev.LFSOID, path, now); err != nil {
			return fmt.Errorf("remove stale OID path mapping for %s: %w", path, err)
		}
	}

	return nil
}

func handleDelete(cache *pathcache.Cache, tombsDir, path, now string) error {
	_, ok, err := clearPathBookkeeping(cache, path, now)
	if err != nil || !ok {
		return err
	}

	tombFile := filepath.Join(tombsDir, pathcache.EncodePath(path)+".json")
	if err := pathcache.WriteJSONAtomic(tombFile, map[string]string{
		"path":       path,
		"deleted_at": now,
	}); err != nil {
		return fmt.Errorf("write tombstone for %s: %w", path, err)
	}

	return nil
}

func clearPathBookkeeping(cache *pathcache.Cache, path, now string) (*pathcache.PathEntry, bool, error) {
	entry, ok, err := pathcache.ReadPathEntry(cache, path)
	if err != nil {
		return nil, false, err
	}
	if err := pathcache.RemovePathEntry(cache, path); err != nil {
		return nil, false, fmt.Errorf("remove path entry for %s: %w", path, err)
	}
	if ok && entry.LFSOID != "" {
		if err := pathcache.RemoveOIDPath(cache, entry.LFSOID, path, now); err != nil {
			return nil, false, fmt.Errorf("remove OID path mapping for %s: %w", path, err)
		}
	}
	return entry, ok, nil
}
