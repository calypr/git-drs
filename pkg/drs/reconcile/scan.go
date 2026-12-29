package reconcile

import (
	"context"
	"fmt"
	"strings"

	drsobject "github.com/calypr/git-drs/pkg/drs/record"
	drsapi "github.com/calypr/syfon/apigen/drs"
	syservices "github.com/calypr/syfon/client/services"
	"github.com/google/uuid"
)

func listSourceRecordPage(ctx context.Context, src indexAPI, org, project string, batchSize int, startAfter string) ([]copyRecord, error) {
	listResp, err := src.List(ctx, syservices.ListRecordsOptions{
		Organization: org,
		ProjectID:    project,
		Limit:        batchSize,
		Start:        startAfter,
	})
	if err != nil {
		return nil, fmt.Errorf("source list failed for %s/%s start-after %q: %w", org, project, startAfter, err)
	}
	if listResp.Records == nil {
		return nil, nil
	}
	return *listResp.Records, nil
}

func lastCopyRecordDID(records []copyRecord) string {
	for i := len(records) - 1; i >= 0; i-- {
		if did := strings.TrimSpace(records[i].Did); did != "" {
			return did
		}
	}
	return ""
}

func copyRecordFromLocalObject(obj *drsapi.DrsObject) copyRecord {
	if obj == nil {
		return copyRecord{}
	}
	hashes := copyHashInfo{}
	for _, checksum := range obj.Checksums {
		typ := strings.TrimSpace(checksum.Type)
		sum := strings.TrimSpace(checksum.Checksum)
		if typ == "" || sum == "" {
			continue
		}
		hashes[typ] = sum
	}

	record := copyRecord{
		AccessMethods:    obj.AccessMethods,
		ControlledAccess: obj.ControlledAccess,
		CreatedTime:      stringTimePointer(obj.CreatedTime.String()),
		Description:      obj.Description,
		Did:              strings.TrimSpace(obj.Id),
		Name:             obj.Name,
		Size:             int64Pointer(obj.Size),
		Version:          obj.Version,
	}
	if len(hashes) > 0 {
		record.Hashes = &hashes
	}
	if obj.UpdatedTime != nil {
		record.UpdatedTime = stringTimePointer(obj.UpdatedTime.String())
	}
	return record
}

func rewriteCopyRecordScope(record copyRecord, org, project, resource string) copyRecord {
	record.Organization = stringPointer(org)
	record.Project = stringPointer(project)
	if strings.TrimSpace(record.Did) == "" {
		if sha := copyRecordSHA256(record); sha != "" {
			record.Did = uuid.NewSHA1(drsobject.UUIDNamespace, []byte(fmt.Sprintf("%s:%s", project, drsobject.NormalizeOid(sha)))).String()
		}
	}
	if resource == "" {
		record.ControlledAccess = nil
		return record
	}
	record.ControlledAccess = &[]string{resource}
	return record
}

func stringPointer(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func stringTimePointer(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" || value == "0001-01-01 00:00:00 +0000 UTC" {
		return nil
	}
	return &value
}

func int64Pointer(value int64) *int64 {
	return &value
}
