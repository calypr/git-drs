package reconcile

import (
	"context"
	"fmt"
	"log/slog"

	drsapi "github.com/calypr/syfon/apigen/drs"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	syaccess "github.com/calypr/syfon/client/access"
)

// Options controls batching and how existing records are written.
type Options struct {
	BatchSize         int
	OverwriteName     bool
	OverwriteExisting bool
}

// Target is a Syfon index or a local DRS metadata directory.
type Target struct{ api indexAPI }

// RemoteTarget reconciles records into the supplied Syfon index.
func RemoteTarget(client *internalapi.ClientWithResponses) Target {
	if client == nil {
		return Target{}
	}
	return Target{api: newRawIndexAPI(client)}
}

// CopyFromRemote streams a scoped source index into target in batches.
// A non-nil includedSHA256 restricts the copy to matching lowercase SHA-256 checksums.
func CopyFromRemote(ctx context.Context, logger *slog.Logger, source *internalapi.ClientWithResponses, target Target, org, project string, options Options, includedSHA256 map[string]struct{}) (Stats, error) {
	if source == nil || target.api == nil {
		return Stats{}, fmt.Errorf("record copy requires a source and target")
	}
	return copyProjectRecordsFromSourceIndexWithFilter(ctx, logger, newRawIndexAPI(source), target.api, org, project, options.BatchSize, options.OverwriteName, options.OverwriteExisting, includedSHA256)
}

// CopyFromObjects applies the requested scope to local metadata and copies it to target.
func CopyFromObjects(ctx context.Context, logger *slog.Logger, source []*drsapi.DrsObject, target Target, org, project string, options Options) (Stats, error) {
	if target.api == nil {
		return Stats{}, fmt.Errorf("record copy requires a target")
	}
	records, err := scopedRecords(source, org, project)
	if err != nil {
		return Stats{}, err
	}
	return copyProjectRecordsWithOptions(ctx, logger, records, target.api, org, project, options.BatchSize, options.OverwriteName, options.OverwriteExisting)
}

func scopedRecords(source []*drsapi.DrsObject, org, project string) ([]copyRecord, error) {
	resource, err := syaccess.ResourcePath(org, project)
	if err != nil {
		return nil, fmt.Errorf("invalid scope %s/%s: %w", org, project, err)
	}
	records := make([]copyRecord, 0, len(source))
	for _, obj := range source {
		records = append(records, rewriteCopyRecordScope(copyRecordFromLocalObject(obj), org, project, resource))
	}
	return records, nil
}
