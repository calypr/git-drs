package reconcile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/calypr/git-drs/pkg/drs/record"

	drsapi "github.com/calypr/syfon/apigen/drs"
	syservices "github.com/calypr/syfon/client/services"
)

type localIndexAPI struct {
	read  func(string) (*drsapi.DrsObject, error)
	write func(string, *drsapi.DrsObject) error
}

// LocalTarget reconciles records into an explicit local DRS metadata directory.
func LocalTarget(root string) Target {
	return Target{api: localIndexAPI{
		read:  func(oid string) (*drsapi.DrsObject, error) { return record.ReadObject(root, oid) },
		write: func(oid string, obj *drsapi.DrsObject) error { return record.WriteObject(root, obj, oid) },
	}}
}

func (localIndexAPI) List(ctx context.Context, opts syservices.ListRecordsOptions) (copyListRecordsResponse, error) {
	return copyListRecordsResponse{}, fmt.Errorf("local target does not support source listing")
}

func (localIndexAPI) BulkDocuments(ctx context.Context, dids []string) ([]copyRecord, error) {
	return nil, nil
}

func (l localIndexAPI) BulkHashes(ctx context.Context, hashes []string) (copyBulkHashesResponse, error) {
	results := make(map[string][]copyRecord, len(hashes))
	for _, raw := range hashes {
		query := strings.TrimSpace(raw)
		oid := strings.TrimPrefix(query, "sha256:")
		if oid == "" {
			continue
		}
		obj, err := l.read(oid)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return copyBulkHashesResponse{}, fmt.Errorf("read local DRS object for oid %s: %w", oid, err)
		}
		results[query] = []copyRecord{copyRecordFromLocalObject(obj)}
	}
	return copyBulkHashesResponse{Results: results}, nil
}

func (l localIndexAPI) CreateBulk(ctx context.Context, req copyBulkCreateRequest) (copyListRecordsResponse, error) {
	written := make([]copyRecord, 0, len(req.Records))
	skippedMissingHash := 0
	for _, rec := range req.Records {
		oid := localObjectKeyForCopyRecord(rec)
		if oid == "" {
			skippedMissingHash++
			continue
		}
		obj := localObjectFromCopyRecord(rec)
		if err := l.write(oid, obj); err != nil {
			return copyListRecordsResponse{}, fmt.Errorf("write local DRS object for oid %s: %w", oid, err)
		}
		written = append(written, rec)
	}
	if skippedMissingHash > 0 {
		fmt.Fprintf(os.Stderr, "copy-records: skipped %d source records that cannot be written locally because they have no valid sha256 hash\n", skippedMissingHash)
	}
	return copyListRecordsResponse{Records: &written}, nil
}

func (l localIndexAPI) OverwriteBulk(ctx context.Context, req copyBulkOverwriteRequest) (copyBulkOverwriteResponse, error) {
	resp, err := l.CreateBulk(ctx, copyBulkCreateRequest{Records: req.Records})
	if err != nil {
		return copyBulkOverwriteResponse{}, err
	}
	written := len(req.Records)
	if resp.Records != nil {
		written = len(*resp.Records)
	}
	return copyBulkOverwriteResponse{Processed: len(req.Records), Created: written}, nil
}

func localObjectKeyForCopyRecord(rec copyRecord) string {
	sum := copyRecordSHA256(rec)
	if len(sum) != hex.EncodedLen(sha256.Size) {
		return ""
	}
	var digest [sha256.Size]byte
	if _, err := hex.Decode(digest[:], []byte(sum)); err != nil {
		return ""
	}
	return sum
}

func localObjectFromCopyRecord(rec copyRecord) *drsapi.DrsObject {
	checksums := make([]drsapi.Checksum, 0)
	if rec.Hashes != nil {
		for typ, sum := range *rec.Hashes {
			typ = strings.TrimSpace(typ)
			sum = strings.TrimSpace(sum)
			if typ == "" || sum == "" {
				continue
			}
			checksums = append(checksums, drsapi.Checksum{Type: typ, Checksum: strings.TrimPrefix(sum, typ+":")})
		}
	}
	if len(checksums) == 0 {
		if sha := copyRecordSHA256(rec); sha != "" {
			checksums = append(checksums, drsapi.Checksum{Type: "sha256", Checksum: sha})
		}
	}

	obj := &drsapi.DrsObject{
		AccessMethods:    rec.AccessMethods,
		Checksums:        checksums,
		ControlledAccess: rec.ControlledAccess,
		Description:      rec.Description,
		Id:               strings.TrimSpace(rec.Did),
		Name:             rec.Name,
		SelfUri:          "drs://" + strings.TrimSpace(rec.Did),
		Version:          rec.Version,
	}
	if rec.Size != nil {
		obj.Size = *rec.Size
	}
	if created := parseCopyRecordTime(rec.CreatedTime); created != nil {
		obj.CreatedTime = *created
	}
	obj.UpdatedTime = parseCopyRecordTime(rec.UpdatedTime)
	return obj
}

func parseCopyRecordTime(raw *string) *time.Time {
	if raw == nil {
		return nil
	}
	value := strings.TrimSpace(*raw)
	if value == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05 -0700 MST"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return &parsed
		}
	}
	return nil
}
