package pull

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/lookup"
	drsrecord "github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/logger"
	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/calypr/syfon/client/hash"
)

func objectSHA256(obj *drsapi.DrsObject) string {
	if obj == nil {
		return ""
	}
	for _, checksum := range obj.Checksums {
		checksumType := strings.ToLower(strings.TrimSpace(checksum.Type))
		if checksumType != "sha256" && checksumType != "sha-256" {
			continue
		}
		sha256 := strings.ToLower(hash.NormalizeChecksum(checksum.Checksum))
		if len(sha256) == 64 && strings.Trim(sha256, "0123456789abcdef") == "" {
			return sha256
		}
	}
	return ""
}

type placeholderMetadata struct {
	local  *drsapi.DrsObject
	remote *drsapi.DrsObject
}

func splitCachedPullFiles(files []pointerFile, recordsRoot string) (local, needsMetadata []pointerFile) {
	if !hasPlaceholderPointer(files) {
		return files, nil
	}
	for _, file := range files {
		if file.Placeholder {
			record, err := drsrecord.ReadObject(recordsRoot, file.Oid)
			if err != nil || objectSHA256(record) == "" {
				needsMetadata = append(needsMetadata, file)
				continue
			}
		}
		local = append(local, file)
	}
	return local, needsMetadata
}

func savePlaceholderChecksums(ctx context.Context, drsCtx *drs.Connection, files []pointerFile, downloads map[string]pullDownloadResult, objectsRoot, drsObjectsRoot string) error {
	const lookupBatchSize = 128
	var placeholders []*pointerFile
	for i := range files {
		if files[i].Placeholder {
			placeholders = append(placeholders, &files[i])
		}
	}
	saved := make(map[string]string)
	for batch := range slices.Chunk(placeholders, lookupBatchSize) {
		if err := ctx.Err(); err != nil {
			return err
		}
		metadata := make(map[string]placeholderMetadata)
		var misses []string
		for _, file := range batch {
			if saved[file.Oid] != "" {
				continue
			}
			if _, exists := metadata[file.Oid]; exists {
				continue
			}
			local, err := drsrecord.ReadObject(drsObjectsRoot, file.Oid)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				logger.GetLogger().DebugContext(ctx, "could not read local placeholder record", "oid", file.Oid, "error", err)
			}
			remote := downloads[file.Oid].record
			metadata[file.Oid] = placeholderMetadata{local: local, remote: remote}
			if remote == nil && objectSHA256(local) == "" {
				misses = append(misses, file.Oid)
			}
		}
		if len(misses) > 0 && drsCtx != nil && drsCtx.Client != nil {
			found, err := lookup.ObjectsByHashesForScope(ctx, drsCtx.Client, drsCtx.Organization, drsCtx.ProjectId, misses)
			if err != nil {
				return fmt.Errorf("resolve placeholder metadata before saving sha256: %w", err)
			}
			for _, oid := range misses {
				if len(found[oid]) == 0 {
					return fmt.Errorf("resolve placeholder oid %s before saving sha256: no matching Syfon record", oid)
				}
				entry := metadata[oid]
				entry.remote = &found[oid][0]
				metadata[oid] = entry
			}
		}
		for _, file := range batch {
			actual := saved[file.Oid]
			if actual == "" {
				var err error
				actual, err = savePlaceholderChecksum(*file, metadata[file.Oid], objectsRoot, drsObjectsRoot)
				if err != nil {
					return err
				}
				saved[file.Oid] = actual
			}
			file.SHA256 = actual
		}
	}
	return nil
}

func savePlaceholderChecksum(file pointerFile, metadata placeholderMetadata, objectsRoot, drsObjectsRoot string) (string, error) {
	obj := metadata.local
	if obj == nil {
		obj = metadata.remote
	}
	if obj == nil {
		return "", fmt.Errorf("resolve placeholder oid %s before saving sha256: metadata unavailable", file.Oid)
	}
	cachePath, err := cache.ObjectPath(objectsRoot, file.Oid)
	if err != nil {
		return "", err
	}
	actual := file.SHA256
	var hashedInfo os.FileInfo
	if actual == "" {
		hashedInfo, err = os.Stat(cachePath)
		if err != nil {
			return "", fmt.Errorf("stat cache for placeholder oid %s: %w", file.Oid, err)
		}
		actual, err = calculateFileSHA256(cachePath)
		if err != nil {
			return "", fmt.Errorf("calculate sha256 for placeholder oid %s: %w", file.Oid, err)
		}
	}
	for _, record := range []*drsapi.DrsObject{metadata.local, metadata.remote} {
		if expected := objectSHA256(record); expected != "" && !strings.EqualFold(expected, actual) {
			return "", fmt.Errorf("downloaded placeholder oid %s has sha256 %s, expected %s", file.Oid, actual, expected)
		}
	}
	checksums := make([]drsapi.Checksum, 0, len(obj.Checksums)+1)
	for _, checksum := range obj.Checksums {
		checksumType := strings.ToLower(strings.TrimSpace(checksum.Type))
		if checksumType != "sha256" && checksumType != "sha-256" {
			checksums = append(checksums, checksum)
		}
	}
	updated := *obj
	updated.Checksums = append(checksums, drsapi.Checksum{Type: "sha256", Checksum: actual})
	if err := drsrecord.WriteObject(drsObjectsRoot, &updated, file.Oid); err != nil {
		return "", fmt.Errorf("save sha256 for placeholder oid %s: %w", file.Oid, err)
	}
	if hashedInfo != nil {
		object := cache.Object{OID: file.Oid, Size: file.Size, SHA256: actual}
		object.RememberVerified(cachePath, hashedInfo)
	}
	return actual, nil
}
