package addurl

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/calypr/git-drs/pkg/gitrepo/pointer"

	"github.com/calypr/git-drs/pkg/drs/record"
)

func drsobjectBuilder(bucket, organization, project, storagePrefix string) record.Builder {
	builder := record.NewBuilder(bucket, project)
	builder.Organization = organization
	builder.StoragePrefix = storagePrefix
	return builder
}

func writePointerFile(pathArg, oid string, sizeBytes int64) error {
	pointer := pointer.FormatLFS(oid, sizeBytes)
	if pathArg == "" {
		return fmt.Errorf("empty worktree path")
	}
	safePath := filepath.Clean(pathArg)
	dir := filepath.Dir(safePath)
	if dir != "." && dir != "/" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	f, err := os.OpenFile(safePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", safePath, err)
	}
	if _, err := f.WriteString(pointer); err != nil {
		_ = f.Close()
		_ = os.Remove(safePath)
		return fmt.Errorf("write %s: %w", safePath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(safePath)
		return fmt.Errorf("close %s: %w", safePath, err)
	}

	if _, err := fmt.Fprintf(os.Stderr, "Added Git LFS pointer file at %s\n", safePath); err != nil {
		return fmt.Errorf("stderr write: %w", err)
	}
	return nil
}
