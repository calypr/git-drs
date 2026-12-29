package precommit

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/calypr/git-drs/internal/precommit_cache"
)

func handleUpsert(ctx context.Context, cache *precommit_cache.Cache, path, now string) error {
	oid, isLFS, err := stagedLFSOID(ctx, path)
	if err != nil {
		return fmt.Errorf("read staged pointer for %q: %w", path, err)
	}
	if !isLFS {
		_, _, clearErr := clearPathBookkeeping(cache, path, now)
		return clearErr
	}

	prev, prevExists, err := precommit_cache.ReadPathEntry(cache, path)
	if err != nil {
		return err
	}

	if err := precommit_cache.WritePathEntry(cache, precommit_cache.PathEntry{
		Path:      path,
		LFSOID:    oid,
		UpdatedAt: now,
	}); err != nil {
		return err
	}

	contentChanged := prevExists && prev != nil && prev.LFSOID != oid
	if err := precommit_cache.UpsertOIDPath(cache, oid, "", path, "", now, contentChanged); err != nil {
		return err
	}
	if contentChanged {
		if err := precommit_cache.RemoveOIDPath(cache, prev.LFSOID, path, now); err != nil {
			return fmt.Errorf("remove stale OID path mapping for %s: %w", path, err)
		}
	}

	return nil
}

func handleDelete(cache *precommit_cache.Cache, tombsDir, path, now string) error {
	_, ok, err := clearPathBookkeeping(cache, path, now)
	if err != nil || !ok {
		return err
	}

	tombFile := filepath.Join(tombsDir, precommit_cache.EncodePath(path)+".json")
	if err := precommit_cache.WriteJSONAtomic(tombFile, map[string]string{
		"path":       path,
		"deleted_at": now,
	}); err != nil {
		return fmt.Errorf("write tombstone for %s: %w", path, err)
	}

	return nil
}

func clearPathBookkeeping(cache *precommit_cache.Cache, path, now string) (*precommit_cache.PathEntry, bool, error) {
	entry, ok, err := precommit_cache.ReadPathEntry(cache, path)
	if err != nil {
		return nil, false, err
	}
	if err := precommit_cache.RemovePathEntry(cache, path); err != nil {
		return nil, false, fmt.Errorf("remove path entry for %s: %w", path, err)
	}
	if ok && entry.LFSOID != "" {
		if err := precommit_cache.RemoveOIDPath(cache, entry.LFSOID, path, now); err != nil {
			return nil, false, fmt.Errorf("remove OID path mapping for %s: %w", path, err)
		}
	}
	return entry, ok, nil
}
