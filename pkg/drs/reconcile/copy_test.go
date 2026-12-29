package reconcile

import (
	"context"
	"errors"
	"strings"
	"testing"

	drsapi "github.com/calypr/syfon/apigen/drs"
	syservices "github.com/calypr/syfon/client/services"
)

type fakeIndexAPI struct {
	listResp          copyListRecordsResponse
	listFn            func(opts syservices.ListRecordsOptions) copyListRecordsResponse
	bulkDocsResp      []copyRecord
	bulkHashResp      copyBulkHashesResponse
	createBulkReq     []copyBulkCreateRequest
	createBulkErr     error
	overwriteBulkReq  []copyBulkOverwriteRequest
	overwriteBulkResp copyBulkOverwriteResponse
	overwriteBulkErr  error
}

func (f *fakeIndexAPI) List(ctx context.Context, opts syservices.ListRecordsOptions) (copyListRecordsResponse, error) {
	if f.listFn != nil {
		return f.listFn(opts), nil
	}
	return f.listResp, nil
}

func (f *fakeIndexAPI) BulkDocuments(ctx context.Context, dids []string) ([]copyRecord, error) {
	return f.bulkDocsResp, nil
}

func (f *fakeIndexAPI) BulkHashes(ctx context.Context, hashes []string) (copyBulkHashesResponse, error) {
	return f.bulkHashResp, nil
}

func (f *fakeIndexAPI) CreateBulk(ctx context.Context, req copyBulkCreateRequest) (copyListRecordsResponse, error) {
	f.createBulkReq = append(f.createBulkReq, req)
	if f.createBulkErr != nil {
		return copyListRecordsResponse{}, f.createBulkErr
	}
	return copyListRecordsResponse{Records: &req.Records}, nil
}

func (f *fakeIndexAPI) OverwriteBulk(ctx context.Context, req copyBulkOverwriteRequest) (copyBulkOverwriteResponse, error) {
	f.overwriteBulkReq = append(f.overwriteBulkReq, req)
	if f.overwriteBulkErr != nil {
		return copyBulkOverwriteResponse{}, f.overwriteBulkErr
	}
	if f.overwriteBulkResp.Processed == 0 {
		return copyBulkOverwriteResponse{Processed: len(req.Records), Created: len(req.Records)}, nil
	}
	return f.overwriteBulkResp, nil
}

func TestMergeExistingRecord_UnionsControlledAccessAndAccessMethodsOnly(t *testing.T) {
	dstName := "target-display"
	desc := "keep target description"
	leftCA := []string{"/organization/A/project/P1"}
	rightCA := []string{"/organization/A/project/P1", "/organization/A/project/P2"}
	leftMethods := []drsapi.AccessMethod{{
		Type:      drsapi.AccessMethodTypeS3,
		AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/one"},
	}}
	rightMethods := []drsapi.AccessMethod{
		leftMethods[0],
		{
			Type:      drsapi.AccessMethodTypeHttps,
			AccessUrl: &drsapi.AccessURL{Url: "https://example.org/two"},
		},
	}

	merged, changed := mergeExistingRecord(
		copyRecord{
			Did:              "did-1",
			Name:             &dstName,
			Description:      &desc,
			ControlledAccess: &leftCA,
			AccessMethods:    &leftMethods,
		},
		copyRecord{
			Did:              "did-1",
			ControlledAccess: &rightCA,
			AccessMethods:    &rightMethods,
		},
		false,
	)

	if !changed {
		t.Fatalf("expected merge to report a change")
	}
	if merged.Name == nil || *merged.Name != dstName {
		t.Fatalf("expected target metadata to be preserved, got %+v", merged.Name)
	}
	if merged.Description == nil || *merged.Description != desc {
		t.Fatalf("expected target description to be preserved")
	}
	if merged.ControlledAccess == nil || len(*merged.ControlledAccess) != 2 {
		t.Fatalf("expected merged controlled access union, got %+v", merged.ControlledAccess)
	}
	if merged.AccessMethods == nil || len(*merged.AccessMethods) != 2 {
		t.Fatalf("expected merged access method union, got %+v", merged.AccessMethods)
	}
}

func TestMergeExistingRecord_OverwritesNameWhenFlagEnabled(t *testing.T) {
	dstDisplayName := "target-display"
	srcDisplayName := "source-display"

	merged, changed := mergeExistingRecord(
		copyRecord{
			Did:  "did-1",
			Name: &dstDisplayName,
		},
		copyRecord{
			Did:  "did-1",
			Name: &srcDisplayName,
		},
		true,
	)

	if !changed {
		t.Fatalf("expected merge to report a change")
	}
	if merged.Name == nil || *merged.Name != srcDisplayName {
		t.Fatalf("expected source name to win, got %+v", merged.Name)
	}
}

func TestBuildMergedBatch_CreatesNewAndUpdatesExisting(t *testing.T) {
	srcCA := []string{"/organization/A/project/P1"}
	newCA := []string{"/organization/A/project/P2"}
	existingHash := copyHashInfo{"sha256": "sha-existing"}
	newHash := copyHashInfo{"sha256": "sha-new"}
	srcMethods := []drsapi.AccessMethod{{
		Type:      drsapi.AccessMethodTypeS3,
		AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/a"},
	}}
	newMethods := []drsapi.AccessMethod{{
		Type:      drsapi.AccessMethodTypeHttps,
		AccessUrl: &drsapi.AccessURL{Url: "https://example.org/b"},
	}}

	target := &fakeIndexAPI{
		bulkDocsResp: []copyRecord{
			{
				Did:              "did-existing",
				Hashes:           &existingHash,
				ControlledAccess: &srcCA,
				AccessMethods:    &srcMethods,
			},
		},
		bulkHashResp: copyBulkHashesResponse{
			Results: map[string][]copyRecord{
				"sha256:sha-existing": {{
					Did:              "did-existing",
					Hashes:           &existingHash,
					ControlledAccess: &srcCA,
					AccessMethods:    &srcMethods,
				}},
			},
		},
	}

	source := []copyRecord{
		{
			Did:              "did-existing",
			Hashes:           &existingHash,
			ControlledAccess: &newCA,
			AccessMethods:    &newMethods,
		},
		{
			Did:              "did-new",
			Hashes:           &newHash,
			ControlledAccess: &srcCA,
			AccessMethods:    &srcMethods,
		},
	}

	out, stats, err := buildMergedBatch(context.Background(), target, source, false)
	if err != nil {
		t.Fatalf("buildMergedBatch error: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("expected 2 output records, got %d", len(out))
	}
	if stats.Created != 1 || stats.Updated != 1 || stats.Unchanged != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestBuildMergedBatch_MergesIntoExistingChecksumSiblingWhenDIDDiffers(t *testing.T) {
	srcHash := copyHashInfo{"sha256": "same-sha"}
	dstCA := []string{"/organization/A/project/P1"}
	srcCA := []string{"/organization/A/project/P2"}
	dstMethods := []drsapi.AccessMethod{{
		Type:      drsapi.AccessMethodTypeS3,
		AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/existing"},
	}}
	srcMethods := []drsapi.AccessMethod{{
		Type:      drsapi.AccessMethodTypeHttps,
		AccessUrl: &drsapi.AccessURL{Url: "https://example.org/copied"},
	}}

	target := &fakeIndexAPI{
		bulkDocsResp: nil,
		bulkHashResp: copyBulkHashesResponse{
			Results: map[string][]copyRecord{
				"sha256:same-sha": {{
					Did:              "did-target",
					Hashes:           &srcHash,
					ControlledAccess: &dstCA,
					AccessMethods:    &dstMethods,
				}},
			},
		},
	}
	source := []copyRecord{{
		Did:              "did-source",
		Hashes:           &srcHash,
		ControlledAccess: &srcCA,
		AccessMethods:    &srcMethods,
	}}

	out, stats, err := buildMergedBatch(context.Background(), target, source, false)
	if err != nil {
		t.Fatalf("buildMergedBatch error: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("expected one merged output record, got %d", len(out))
	}
	if out[0].Did != "did-target" {
		t.Fatalf("expected checksum sibling DID to be preserved, got %q", out[0].Did)
	}
	if out[0].ControlledAccess == nil || len(*out[0].ControlledAccess) != 2 {
		t.Fatalf("expected merged controlled access, got %+v", out[0].ControlledAccess)
	}
	if out[0].AccessMethods == nil || len(*out[0].AccessMethods) != 2 {
		t.Fatalf("expected merged access methods, got %+v", out[0].AccessMethods)
	}
	if stats.Created != 0 || stats.Updated != 1 || stats.Unchanged != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestCopyProjectRecordsWithOptions_UsesBulkOverwrite(t *testing.T) {
	target := &fakeIndexAPI{overwriteBulkResp: copyBulkOverwriteResponse{
		Processed:       2,
		Created:         1,
		Replaced:        1,
		DIDMatched:      1,
		ChecksumMatched: 1,
	}}
	stats, err := copyProjectRecordsWithOptions(context.Background(), nil, []copyRecord{{Did: "did-1"}, {Did: "did-2"}}, target, "Org", "Project", 5000, false, true)
	if err != nil {
		t.Fatalf("copyProjectRecordsWithOptions returned error: %v", err)
	}
	if len(target.overwriteBulkReq) != 1 {
		t.Fatalf("expected one overwrite request, got %d", len(target.overwriteBulkReq))
	}
	req := target.overwriteBulkReq[0]
	if req.Organization != "Org" || req.Project != "Project" || len(req.Records) != 2 {
		t.Fatalf("unexpected overwrite request: %+v", req)
	}
	if stats.Created != 1 || stats.Updated != 1 || stats.Written != 2 || stats.Unchanged != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestCopyProjectRecordsFromSourceIndex_WritesEachPageBeforeScanningNextPage(t *testing.T) {
	sourceHash := copyHashInfo{"sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	sourceCA := []string{"/organization/HTAN_INT/project/BForePC"}
	listedPages := []int{}
	source := &fakeIndexAPI{
		listFn: func(opts syservices.ListRecordsOptions) copyListRecordsResponse {
			listedPages = append(listedPages, len(listedPages)+1)
			if opts.Start == "" {
				return copyListRecordsResponse{Records: &[]copyRecord{{
					Did:              "page-1-record",
					Hashes:           &sourceHash,
					ControlledAccess: &sourceCA,
				}}}
			}
			return copyListRecordsResponse{Records: &[]copyRecord{{
				Did:              "page-2-record",
				Hashes:           &sourceHash,
				ControlledAccess: &sourceCA,
			}}}
		},
	}
	targetErr := errors.New("target write failed")
	target := &fakeIndexAPI{createBulkErr: targetErr}

	_, err := copyProjectRecordsFromSourceIndexWithFilter(context.Background(), nil, source, target, "HTAN_INT", "BForePC", 1, false, false, nil)
	if err == nil {
		t.Fatal("expected target write error")
	}
	if !strings.Contains(err.Error(), "target write failed") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(target.createBulkReq) != 1 {
		t.Fatalf("expected one target write attempt, got %+v", target.createBulkReq)
	}
	if len(listedPages) != 1 || listedPages[0] != 1 {
		t.Fatalf("expected only page 1 to be scanned before target write failure, got pages %+v", listedPages)
	}
}

func TestLocalIndexAPIBulkHashesSurfacesReadErrors(t *testing.T) {
	read := func(string) (*drsapi.DrsObject, error) {
		return nil, errors.New("malformed local DRS metadata")
	}
	if _, err := (localIndexAPI{read: read}).BulkHashes(context.Background(), []string{"sha256:" + strings.Repeat("a", 64)}); err == nil || !strings.Contains(err.Error(), "malformed local DRS metadata") {
		t.Fatalf("expected metadata error, got %v", err)
	}
}

func TestLocalIndexAPI_MergesByChecksumAndWritesLocalDRSObject(t *testing.T) {

	oid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	targetCA := []string{"/organization/Org/project/Existing"}
	sourceCA := []string{"/organization/Org/project/New"}
	targetMethods := []drsapi.AccessMethod{{
		Type:      drsapi.AccessMethodTypeS3,
		AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/existing"},
	}}
	sourceMethods := []drsapi.AccessMethod{{
		Type:      drsapi.AccessMethodTypeHttps,
		AccessUrl: &drsapi.AccessURL{Url: "https://example.test/copied"},
	}}
	read := func(gotOID string) (*drsapi.DrsObject, error) {
		if gotOID != oid {
			t.Fatalf("unexpected read oid %q", gotOID)
		}
		name := "existing.bin"
		return &drsapi.DrsObject{
			Id:               "did-existing",
			Name:             &name,
			Checksums:        []drsapi.Checksum{{Type: "sha256", Checksum: oid}},
			ControlledAccess: &targetCA,
			AccessMethods:    &targetMethods,
			Size:             123,
		}, nil
	}
	var writtenOID string
	var writtenObj *drsapi.DrsObject
	write := func(gotOID string, obj *drsapi.DrsObject) error {
		writtenOID = gotOID
		writtenObj = obj
		return nil
	}

	source := []copyRecord{{
		Did:              "did-source",
		Hashes:           &copyHashInfo{"sha256": oid},
		ControlledAccess: &sourceCA,
		AccessMethods:    &sourceMethods,
	}}
	stats, err := copyProjectRecordsWithOptions(context.Background(), nil, source, localIndexAPI{read: read, write: write}, "Org", "New", 100, false, false)
	if err != nil {
		t.Fatalf("copyProjectRecords error: %v", err)
	}
	if stats.Updated != 1 || stats.Created != 0 || stats.Written != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if writtenOID != oid {
		t.Fatalf("expected write oid %q, got %q", oid, writtenOID)
	}
	if writtenObj == nil {
		t.Fatal("expected written object")
	}
	if writtenObj.Id != "did-existing" {
		t.Fatalf("expected existing DID to be preserved, got %q", writtenObj.Id)
	}
	if writtenObj.ControlledAccess == nil || len(*writtenObj.ControlledAccess) != 2 {
		t.Fatalf("expected merged controlled access, got %+v", writtenObj.ControlledAccess)
	}
	if writtenObj.AccessMethods == nil || len(*writtenObj.AccessMethods) != 2 {
		t.Fatalf("expected merged access methods, got %+v", writtenObj.AccessMethods)
	}
}

func TestLocalIndexAPI_SkipsRecordsWithoutValidSHA256(t *testing.T) {

	validOID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	written := []string{}
	write := func(gotOID string, obj *drsapi.DrsObject) error {
		written = append(written, gotOID)
		return nil
	}

	resp, err := (localIndexAPI{write: write}).CreateBulk(context.Background(), copyBulkCreateRequest{Records: []copyRecord{
		{
			Did:    "hashless-record",
			Hashes: &copyHashInfo{},
		},
		{
			Did:    "invalid-hash-record",
			Hashes: &copyHashInfo{"sha256": "not-a-valid-local-object-key"},
		},
		{
			Did:    "valid-record",
			Hashes: &copyHashInfo{"sha256": validOID},
		},
	}})
	if err != nil {
		t.Fatalf("CreateBulk error: %v", err)
	}
	if len(written) != 1 || written[0] != validOID {
		t.Fatalf("expected only valid oid to be written, got %+v", written)
	}
	if resp.Records == nil || len(*resp.Records) != 1 || (*resp.Records)[0].Did != "valid-record" {
		t.Fatalf("expected response to include only written records, got %+v", resp.Records)
	}
}

func TestScopedRecordsAppliesScopeAndPreservesAccess(t *testing.T) {
	methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeS3, AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/key"}}}
	source := &drsapi.DrsObject{
		Checksums:     []drsapi.Checksum{{Type: "sha256", Checksum: strings.Repeat("a", 64)}},
		AccessMethods: &methods,
		Size:          10,
	}
	records, err := scopedRecords([]*drsapi.DrsObject{source}, "Org", "Proj")
	if err != nil {
		t.Fatal(err)
	}
	got := records[0]
	if got.Did == "" || got.Organization == nil || *got.Organization != "Org" || got.Project == nil || *got.Project != "Proj" {
		t.Fatalf("record missing DID or requested scope: %+v", got)
	}
	if got.ControlledAccess == nil || len(*got.ControlledAccess) != 1 || (*got.ControlledAccess)[0] != "/organization/Org/project/Proj" {
		t.Fatalf("record missing requested access scope: %+v", got)
	}
	if got.AccessMethods == nil || len(*got.AccessMethods) != 1 || (*got.AccessMethods)[0].AccessUrl.Url != "s3://bucket/key" {
		t.Fatalf("record lost existing access method: %+v", got)
	}
}
