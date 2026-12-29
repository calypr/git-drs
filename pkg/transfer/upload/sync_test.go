package upload

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/calypr/git-drs/pkg/drs"
	drsrecord "github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/git"
	"github.com/calypr/git-drs/pkg/lfs"

	"github.com/calypr/git-drs/pkg/logger"
	"github.com/calypr/git-drs/tests/testutils"
	drsapi "github.com/calypr/syfon/apigen/drs"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	syclient "github.com/calypr/syfon/client"
)

func TestBatchSyncSessionNormalizeFilesDeduplicatesByOID(t *testing.T) {
	session := &batchSyncSession{}
	oid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	session.normalizeFiles(map[string]lfs.LfsFileInfo{
		"data/a.dat": {
			Name: "data/a.dat",
			Oid:  oid,
		},
		"data/b.dat": {
			Name: "data/b.dat",
			Oid:  oid,
		},
		"data/c.dat": {
			Name: "data/c.dat",
			Oid:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		},
	})

	if len(session.filesByOID) != 2 {
		t.Fatalf("expected two unique oids, got %+v", session.filesByOID)
	}
	if len(session.oids) != 2 {
		t.Fatalf("expected two sorted oids, got %+v", session.oids)
	}
	if _, ok := session.filesByOID[oid]; !ok {
		t.Fatalf("missing normalized oid %s in %+v", oid, session.filesByOID)
	}
	if got := session.filesByOID[oid].paths; !reflect.DeepEqual(got, []string{"data/a.dat", "data/b.dat"}) {
		t.Fatalf("worktree aliases for oid %s = %v", oid, got)
	}
}

func TestBatchSyncSessionNormalizeFilesExcludesDRSURIReferences(t *testing.T) {
	session := &batchSyncSession{}
	checksum := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	session.normalizeFiles(map[string]lfs.LfsFileInfo{
		"data/checksum.dat": {
			Name: "data/checksum.dat",
			Oid:  checksum,
		},
		"data/parsed-reference.dat": {
			Name: "data/parsed-reference.dat",
			Oid:  "//authority.example/object-with-sha256",
		},
		"data/canonical-reference.dat": {
			Name: "data/canonical-reference.dat",
			Oid:  "drs://authority.example/another-object",
		},
	})

	if len(session.oids) != 1 || session.oids[0] != checksum {
		t.Fatalf("expected only checksum OID in push synchronization, got %+v", session.oids)
	}
	if len(session.filesByOID) != 1 {
		t.Fatalf("expected only checksum file in push synchronization, got %+v", session.filesByOID)
	}
}

func TestAddURLObjectDoesNotProduceUploadCandidate(t *testing.T) {
	t.Chdir(t.TempDir())
	oid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	accessMethods := []drsapi.AccessMethod{{
		Type:      drsapi.AccessMethodTypeS3,
		AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/external/object"},
	}}
	obj := &drsapi.DrsObject{
		Checksums:     []drsapi.Checksum{{Type: "sha256", Checksum: oid}},
		AccessMethods: &accessMethods,
	}
	if err := drsrecord.WriteObject(git.DRSObjectsPath, obj, oid); err != nil {
		t.Fatalf("write add-url object: %v", err)
	}
	session := &batchSyncSession{
		rt:             &pushRuntime{DRSObjectsRoot: git.DRSObjectsPath},
		oids:           []string{oid},
		filesByOID:     map[string]pushFile{oid: {info: lfs.LfsFileInfo{Oid: oid, Name: "data/external.dat"}, paths: []string{"data/external.dat"}}},
		uploadRequired: map[string]bool{oid: false},
	}
	if !hasResolvableAccessMethod(session.localRecord(oid)) {
		t.Fatal("expected local add-url metadata to provide a resolvable external payload")
	}
	candidates, err := session.identifyUploadCandidates()
	if err != nil {
		t.Fatalf("identifyUploadCandidates: %v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("add-url metadata scheduled upload candidates: %+v", candidates)
	}
}

func TestLocalRecordReusesReadsAndMissesWithinBatch(t *testing.T) {
	root := t.TempDir()
	session := &batchSyncSession{rt: &pushRuntime{DRSObjectsRoot: root}}
	oid := strings.Repeat("a", 64)
	if obj := session.localRecord(oid); obj != nil {
		t.Fatalf("unexpected local record: %+v", obj)
	}
	if err := drsrecord.WriteObject(root, &drsapi.DrsObject{Id: "first"}, oid); err != nil {
		t.Fatal(err)
	}
	if obj := session.localRecord(oid); obj != nil {
		t.Fatalf("miss was read again within the batch: %+v", obj)
	}

	clear(session.localRecords)
	first := session.localRecord(oid)
	if first == nil || first.Id != "first" {
		t.Fatalf("new batch did not read the record: %+v", first)
	}
	if err := drsrecord.WriteObject(root, &drsapi.DrsObject{Id: "second"}, oid); err != nil {
		t.Fatal(err)
	}
	if obj := session.localRecord(oid); obj != first {
		t.Fatalf("record was read again within the batch: %+v", obj)
	}
}

func TestPlaceholderMetadataUsesTemporaryChecksumType(t *testing.T) {
	oid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	realOID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	session := &batchSyncSession{
		rt:         &pushRuntime{Scope: pushScope{Organization: "example", Project: "tutorial"}},
		filesByOID: map[string]pushFile{oid: {info: lfs.LfsFileInfo{Oid: oid, Placeholder: true}}},
	}
	obj, err := scopedDRSObjectForPush(session.rt, oid, "data/file.dat", 10, &drsapi.DrsObject{
		Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: realOID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	record := session.metadataRecordForOID(oid, obj)
	if record.Hashes == nil || (*record.Hashes)["git-drs-placeholder"] != drsrecord.PlaceholderChecksumValue(oid) {
		t.Fatalf("placeholder hashes = %+v", record.Hashes)
	}
	if (*record.Hashes)["sha256"] != realOID {
		t.Fatalf("learned sha256 was not preserved: %+v", *record.Hashes)
	}
	temporary := session.metadataRecordForOID(oid, &drsapi.DrsObject{Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}}})
	if _, mislabeled := (*temporary.Hashes)["sha256"]; mislabeled {
		t.Fatalf("temporary oid was labeled as a real sha256: %+v", *temporary.Hashes)
	}
	if !missingSHA256Checksum(obj, &drsapi.DrsObject{}) || missingSHA256Checksum(obj, &drsapi.DrsObject{Checksums: obj.Checksums}) {
		t.Fatal("learned sha256 synchronization detection failed")
	}
}

func TestClonedPlaceholderKeepsRemoteMetadata(t *testing.T) {
	t.Chdir(t.TempDir())
	oid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	realOID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	controlled := []string{"/organization/example/project/tutorial"}
	methods := []drsapi.AccessMethod{{
		Type:      drsapi.AccessMethodTypeGlobus,
		AccessUrl: &drsapi.AccessURL{Url: "globus://source/data/file.dat"},
	}}
	match := drsapi.DrsObject{
		Id:               "remote-object",
		Size:             10,
		Checksums:        []drsapi.Checksum{{Type: "git-drs-placeholder", Checksum: oid}, {Type: "sha256", Checksum: realOID}},
		ControlledAccess: &controlled,
		AccessMethods:    &methods,
	}
	session := &batchSyncSession{
		ctx:            t.Context(),
		rt:             &pushRuntime{Scope: pushScope{Organization: "example", Project: "tutorial", Bucket: "target"}},
		filesByOID:     map[string]pushFile{oid: {info: lfs.LfsFileInfo{Oid: oid, Name: "data/file.dat", Size: 10, Placeholder: true}, paths: []string{"data/file.dat"}}},
		oids:           []string{oid},
		drsObjByOID:    make(map[string]*drsapi.DrsObject),
		existingByHash: map[string][]drsapi.DrsObject{oid: {match}},
		presentInScope: make(map[string]bool),
		uploadRequired: make(map[string]bool),
	}
	if _, err := session.planMetadataRegistration(); err != nil {
		t.Fatal(err)
	}
	if got := session.drsObjByOID[oid]; got == nil || got.Id != match.Id || firstAccessURL(got) != firstAccessURL(&match) {
		t.Fatalf("remote placeholder metadata was not retained: %+v", got)
	}
}

func TestPushChecksAlreadyRegisteredObjectsAlongsideUploadBatches(t *testing.T) {
	t.Run("new push", func(t *testing.T) {
		checkRegisteredObjectRequests(t, metadataRegisterBatchSize+1, false, []int{metadataRegisterBatchSize, 1})
	})
	t.Run("acknowledged commit", func(t *testing.T) {
		checkRegisteredObjectRequests(t, 4478, true, []int{4478})
	})
	t.Run("acknowledged commit above server limit", func(t *testing.T) {
		checkRegisteredObjectRequests(t, 10001, true, []int{10000, 1})
	})
}

func checkRegisteredObjectRequests(t *testing.T, count int, recheck bool, wantCounts []int) {
	t.Helper()
	testutils.SetupTestGitRepo(t)
	files := make(map[string]lfs.LfsFileInfo)
	for i := 1; i <= count; i++ {
		oid := fmt.Sprintf("%064x", i)
		files[oid] = lfs.LfsFileInfo{Oid: oid, Name: oid, Size: 1, IsPointer: true}
	}
	var requests []string
	var checkedCounts []int
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{
		Transport: pushRetryRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests = append(requests, r.URL.Path)
			response := httptest.NewRecorder()
			response.Header().Set("Content-Type", "application/json")
			if r.URL.Path != "/index/bulk/sha256/missing" {
				response.WriteHeader(http.StatusBadRequest)
				return response.Result(), nil
			}
			var request internalapi.BulkMissingSHA256Request
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				return nil, err
			}
			checkedCounts = append(checkedCounts, len(request.Sha256))
			fmt.Fprintf(response, `{"checked":%d,"missing_sha256":[]}`, len(request.Sha256))
			return response.Result(), nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	drs := &drs.Connection{Client: client, Organization: "org", ProjectId: "target", BucketName: "bucket", Logger: logger.NewNoOpLogger()}
	if err := Sync(t.Context(), drs, files, Options{ObjectsRoot: git.LFSObjectsPath, DRSObjectsRoot: git.DRSObjectsPath, Recheck: recheck}, nil); err != nil {
		t.Fatal(err)
	}
	if len(requests) != len(wantCounts) {
		t.Fatalf("metadata requests = %v, want %d scoped existence request(s) and no record lookups", requests, len(wantCounts))
	}
	if !reflect.DeepEqual(checkedCounts, wantCounts) {
		t.Fatalf("scoped existence request sizes = %v, want %v", checkedCounts, wantCounts)
	}
	t.Logf("checked %d checksums in %d presence requests", count, len(checkedCounts))
}

func TestPushCompletesEarlierBatchBeforeLaterPresenceFailure(t *testing.T) {
	testutils.SetupTestGitRepo(t)
	files := make(map[string]lfs.LfsFileInfo)
	for i := 1; i <= metadataRegisterBatchSize+1; i++ {
		oid := fmt.Sprintf("%064x", i)
		files[oid] = lfs.LfsFileInfo{Oid: oid, Name: oid, Size: 1, IsPointer: true}
		if i > metadataRegisterBatchSize {
			continue
		}
		methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeS3, AccessUrl: &drsapi.AccessURL{Url: "s3://source-bucket/" + oid}}}
		obj := &drsapi.DrsObject{
			Id:            "did-" + oid,
			Checksums:     []drsapi.Checksum{{Type: "sha256", Checksum: oid}},
			AccessMethods: &methods,
		}
		if err := drsrecord.WriteObject(git.DRSObjectsPath, obj, oid); err != nil {
			t.Fatalf("write local add-url object: %v", err)
		}
	}

	presenceCalls := 0
	registrationCalls := 0
	registeredCount := 0
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{
		Transport: pushRetryRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			response := httptest.NewRecorder()
			response.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/index/bulk/sha256/missing":
				presenceCalls++
				var request internalapi.BulkMissingSHA256Request
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					return nil, err
				}
				if presenceCalls == 1 {
					if len(request.Sha256) != metadataRegisterBatchSize {
						t.Errorf("first presence request size = %d, want %d", len(request.Sha256), metadataRegisterBatchSize)
					}
					if err := json.NewEncoder(response).Encode(struct {
						Checked int      `json:"checked"`
						Missing []string `json:"missing_sha256"`
					}{Checked: len(request.Sha256), Missing: request.Sha256}); err != nil {
						return nil, err
					}
				} else {
					response.WriteHeader(http.StatusBadRequest)
					_, _ = response.Write([]byte(`{"detail":"late presence failure"}`))
				}
			case "/index/bulk/hashes":
				_, _ = response.Write([]byte(`{"results":{}}`))
			case "/index/bulk":
				registrationCalls++
				var request internalapi.BulkCreateRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					return nil, err
				}
				registeredCount = len(request.Records)
				controlled := []string{"/organization/org/project/target"}
				for i := range request.Records {
					request.Records[i].Organization = nil
					request.Records[i].Project = nil
					request.Records[i].ControlledAccess = &controlled
				}
				response.WriteHeader(http.StatusCreated)
				if err := json.NewEncoder(response).Encode(struct {
					Records []internalapi.InternalRecord `json:"records"`
				}{Records: request.Records}); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			return response.Result(), nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	drs := &drs.Connection{Client: client, Organization: "org", ProjectId: "target", BucketName: "bucket", Logger: logger.NewNoOpLogger()}
	err = Sync(t.Context(), drs, files, Options{ObjectsRoot: git.LFSObjectsPath, DRSObjectsRoot: git.DRSObjectsPath}, nil)
	if err == nil || !strings.Contains(err.Error(), "batch metadata existence check failed") {
		t.Fatalf("Sync error = %v, want late presence failure", err)
	}
	if presenceCalls != 2 {
		t.Fatalf("presence requests = %d, want first completed batch and failing second batch", presenceCalls)
	}
	if registrationCalls != 1 || registeredCount != metadataRegisterBatchSize {
		t.Fatalf("registrations = %d requests / %d records, want one completed %d-record batch", registrationCalls, registeredCount, metadataRegisterBatchSize)
	}
}

func TestRegistrationResponseMustConfirmRequestedIdentityAndPreservesReceipt(t *testing.T) {
	const (
		oid       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		wrongHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	root := t.TempDir()
	objectsRoot := filepath.Join(root, "drs", "objects")
	methods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeS3, AccessUrl: &drsapi.AccessURL{Url: "s3://source-bucket/object"}}}
	localObject := &drsapi.DrsObject{
		Id:            "requested-did",
		Size:          5,
		Checksums:     []drsapi.Checksum{{Type: "sha256", Checksum: oid}},
		AccessMethods: &methods,
	}
	if err := drsrecord.WriteObject(objectsRoot, localObject, oid); err != nil {
		t.Fatal(err)
	}

	var receipt string
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{
		Transport: pushRetryRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			response := httptest.NewRecorder()
			response.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/index/bulk/sha256/missing":
				_, _ = response.Write([]byte(`{"checked":1,"missing_sha256":["` + oid + `"]}`))
			case "/index/bulk/hashes":
				_, _ = response.Write([]byte(`{"results":{}}`))
			case "/index/bulk":
				var request internalapi.BulkCreateRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					return nil, err
				}
				if len(request.Records) != 1 || request.Records[0].Hashes == nil {
					return nil, fmt.Errorf("unexpected registration request: %+v", request)
				}
				(*request.Records[0].Hashes)["sha256"] = wrongHash
				response.WriteHeader(http.StatusCreated)
				if err := json.NewEncoder(response).Encode(struct {
					Records []internalapi.InternalRecord `json:"records"`
				}{Records: request.Records}); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			return response.Result(), nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	rt := &pushRuntime{
		API:            &drs.Connection{Client: client, Organization: "org", ProjectId: "project"},
		Logger:         logger.NewNoOpLogger(),
		Scope:          pushScope{Organization: "org", Project: "project", Bucket: "bucket"},
		ObjectsRoot:    filepath.Join(root, "lfs", "objects"),
		DRSObjectsRoot: objectsRoot,
	}
	file := lfs.LfsFileInfo{Oid: oid, Name: "data/payload.bin", Size: 5, IsPointer: true}
	if err := markPendingPushUpload(rt, oid); err != nil {
		t.Fatal(err)
	}
	obj, err := scopedDRSObjectForPush(rt, oid, file.Name, file.Size, localObject)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err = uploadedPushReceiptPath(rt, oid, file, obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(receipt), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(receipt, []byte("uploaded"), 0o600); err != nil {
		t.Fatal(err)
	}
	session := &batchSyncSession{
		ctx:            t.Context(),
		rt:             rt,
		filesByOID:     map[string]pushFile{oid: {info: file, paths: []string{file.Name}}},
		drsObjByOID:    make(map[string]*drsapi.DrsObject),
		existingByHash: make(map[string][]drsapi.DrsObject),
		uploadRequired: make(map[string]bool),
	}
	if err := session.syncObjects([]string{oid}, nil); err == nil || !strings.Contains(err.Error(), "unrequested or mismatched record") {
		t.Fatalf("syncObjects error = %v, want ambiguous registration identity error", err)
	}
	if _, err := os.Stat(receipt); err != nil {
		t.Fatalf("ambiguous registration removed upload receipt: %v", err)
	}
}

func TestRegistrationIdentityAllowsCanonicalDIDForRequestedHashAndScope(t *testing.T) {
	oid := strings.Repeat("a", 64)
	organization, project := "org", "project"
	hashes := internalapi.HashInfo{"sha256": oid}
	requested := internalapi.InternalRecord{Did: "requested-did", Organization: &organization, Project: &project, Hashes: &hashes}
	registered := internalapi.InternalRecord{Did: "canonical-did", Organization: &organization, Project: &project, Hashes: &hashes}
	if !sameRegistrationIdentity(requested, registered) {
		t.Fatal("matching requested hash and scope did not accept canonical DID")
	}
	wrongScope := "other-project"
	registered.Project = &wrongScope
	if sameRegistrationIdentity(requested, registered) {
		t.Fatal("registration identity accepted a different project")
	}
	registered.Organization, registered.Project = nil, nil
	for _, test := range []struct {
		name      string
		resources []string
		want      bool
	}{
		{name: "project confirmed by Syfon", resources: []string{"/organization/org/project/project"}, want: true},
		{name: "organization only", resources: []string{"/organization/org"}},
		{name: "another project", resources: []string{"/organization/org/project/other-project"}},
		{name: "no scope evidence"},
	} {
		t.Run(test.name, func(t *testing.T) {
			registered.ControlledAccess = &test.resources
			if got := sameRegistrationIdentity(requested, registered); got != test.want {
				t.Fatalf("registration identity match = %v, want %v", got, test.want)
			}
		})
	}
}

func TestPushLookupFindsReusableRecordOutsideTargetScope(t *testing.T) {
	missingOID := strings.Repeat("a", 64)
	presentOID := strings.Repeat("b", 64)
	controlled := []string{"/organization/other/project/source"}
	methods := []drsapi.AccessMethod{{
		Type:      drsapi.AccessMethodTypeS3,
		AccessUrl: &drsapi.AccessURL{Url: "s3://source-bucket/object"},
	}}
	hashes := internalapi.HashInfo{"sha256": missingOID}
	var globalQueries [][]string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/index/bulk/sha256/missing":
			var request internalapi.BulkMissingSHA256Request
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode scoped request: %v", err)
				return
			}
			if request.Organization != "org" || request.Project != "target" || !reflect.DeepEqual(request.Sha256, []string{missingOID, presentOID}) {
				t.Errorf("scoped request = %+v", request)
			}
			_, _ = w.Write([]byte(`{"checked":2,"missing_sha256":["` + missingOID + `"]}`))
		case "/index/bulk/hashes":
			var request internalapi.BulkHashesRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode global request: %v", err)
				return
			}
			globalQueries = append(globalQueries, request.Hashes)
			if err := json.NewEncoder(w).Encode(struct {
				Results map[string][]internalapi.InternalRecord `json:"results"`
			}{Results: map[string][]internalapi.InternalRecord{
				missingOID: {{Did: "reusable", ControlledAccess: &controlled, AccessMethods: &methods, Hashes: &hashes}},
			}}); err != nil {
				t.Errorf("encode global response: %v", err)
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})

	httpClient := &http.Client{Transport: pushRetryRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		return response.Result(), nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	session := &batchSyncSession{
		ctx:  t.Context(),
		rt:   &pushRuntime{API: &drs.Connection{Client: client, Organization: "org", ProjectId: "target"}, Scope: pushScope{Organization: "org", Project: "target", Bucket: "target-bucket"}},
		oids: []string{missingOID, presentOID},
	}
	presence, err := session.lookupScopedPresence()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.lookupMetadata(presence); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(globalQueries, [][]string{{missingOID}}) {
		t.Fatalf("global queries = %v, want only the OID missing in target scope", globalQueries)
	}
	if session.presentInScope[missingOID] || !session.presentInScope[presentOID] {
		t.Fatalf("scope presence = %v", session.presentInScope)
	}
	if reusable := session.findReusableRecord(session.existingByHash[missingOID]); reusable == nil || firstAccessURL(reusable) != "s3://source-bucket/object" {
		t.Fatalf("missing OID has no reusable source record: %+v", reusable)
	}
}

func TestForceUploadKeepsExistingScopedDID(t *testing.T) {
	t.Chdir(t.TempDir())
	oid := strings.Repeat("a", 64)
	controlled := []string{"/organization/org/project/target"}
	hashes := internalapi.HashInfo{"sha256": oid}
	lookupCalls := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/index/bulk/sha256/missing":
			_, _ = w.Write([]byte(`{"checked":1,"missing_sha256":[]}`))
		case "/index/bulk/hashes":
			lookupCalls++
			if err := json.NewEncoder(w).Encode(struct {
				Results map[string][]internalapi.InternalRecord `json:"results"`
			}{Results: map[string][]internalapi.InternalRecord{
				oid: {{Did: "imported-scoped-did", ControlledAccess: &controlled, Hashes: &hashes}},
			}}); err != nil {
				t.Errorf("encode scoped response: %v", err)
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	httpClient := &http.Client{Transport: pushRetryRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		return response.Result(), nil
	})}
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	session := &batchSyncSession{
		ctx: t.Context(),
		rt: &pushRuntime{
			API:            &drs.Connection{Client: client, Organization: "org", ProjectId: "target"},
			Scope:          pushScope{Organization: "org", Project: "target"},
			Tuning:         Tuning{ForceUpload: true},
			DRSObjectsRoot: t.TempDir(),
		},
		filesByOID:     map[string]pushFile{oid: {info: lfs.LfsFileInfo{Oid: oid, Name: "data/file.bin", Size: 10}, paths: []string{"data/file.bin"}}},
		oids:           []string{oid},
		drsObjByOID:    make(map[string]*drsapi.DrsObject),
		uploadRequired: make(map[string]bool),
	}
	presence, err := session.lookupScopedPresence()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.lookupMetadata(presence); err != nil {
		t.Fatal(err)
	}
	if _, err := session.planMetadataRegistration(); err != nil {
		t.Fatal(err)
	}
	if lookupCalls != 1 {
		t.Fatalf("scoped metadata lookups = %d, want 1", lookupCalls)
	}
	if obj := session.drsObjByOID[oid]; obj == nil || obj.Id != "imported-scoped-did" || !session.uploadRequired[oid] {
		t.Fatalf("force upload targeted %+v, required=%v", obj, session.uploadRequired[oid])
	}
}

func TestForceUploadRejectsMissingScopedRecord(t *testing.T) {
	t.Chdir(t.TempDir())
	oid := strings.Repeat("a", 64)
	session := &batchSyncSession{
		ctx: t.Context(),
		rt: &pushRuntime{
			Scope:          pushScope{Organization: "org", Project: "target"},
			Tuning:         Tuning{ForceUpload: true},
			DRSObjectsRoot: t.TempDir(),
		},
		filesByOID:     map[string]pushFile{oid: {info: lfs.LfsFileInfo{Oid: oid, Name: "data/file.bin", Size: 10}, paths: []string{"data/file.bin"}}},
		oids:           []string{oid},
		drsObjByOID:    make(map[string]*drsapi.DrsObject),
		existingByHash: make(map[string][]drsapi.DrsObject),
		presentInScope: map[string]bool{oid: true},
		uploadRequired: make(map[string]bool),
	}
	if _, err := session.planMetadataRegistration(); err == nil || !strings.Contains(err.Error(), "existing scoped record") {
		t.Fatalf("force upload error = %v, want missing scoped record error", err)
	}
}

func TestSyncObjectsResumesRetargetedUploadFromTargetReceipt(t *testing.T) {
	const (
		oid     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		payload = "retarget payload"
	)
	root := t.TempDir()
	objectsRoot := filepath.Join(root, "drs", "objects")
	controlled := []string{"/organization/org/project/project"}
	hashes := internalapi.HashInfo{"sha256": oid}
	oldMethods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeS3, AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/old-key"}}}
	newMethods := []drsapi.AccessMethod{{Type: drsapi.AccessMethodTypeS3, AccessUrl: &drsapi.AccessURL{Url: "s3://bucket/new-key"}}}
	localObject := &drsapi.DrsObject{
		Id:               "did:example:retargeted",
		Size:             int64(len(payload)),
		Checksums:        []drsapi.Checksum{{Type: "sha256", Checksum: oid}},
		AccessMethods:    &newMethods,
		ControlledAccess: &controlled,
	}
	if err := drsrecord.WriteObject(objectsRoot, localObject, oid); err != nil {
		t.Fatalf("write local DRS object: %v", err)
	}

	var registeredURL string
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{
		Transport: pushRetryRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			response := httptest.NewRecorder()
			response.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/index/bulk/sha256/missing":
				_, _ = response.Write([]byte(`{"checked":1,"missing_sha256":[]}`))
			case "/index/bulk/hashes":
				remote := internalapi.InternalRecord{Did: localObject.Id, ControlledAccess: &controlled, Hashes: &hashes, AccessMethods: &oldMethods}
				if err := json.NewEncoder(response).Encode(struct {
					Results map[string][]internalapi.InternalRecord `json:"results"`
				}{Results: map[string][]internalapi.InternalRecord{oid: {remote}}}); err != nil {
					return nil, err
				}
			case "/index/bulk":
				var request internalapi.BulkCreateRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					return nil, err
				}
				if len(request.Records) != 1 || request.Records[0].AccessMethods == nil || len(*request.Records[0].AccessMethods) == 0 {
					return nil, fmt.Errorf("unexpected retarget registration: %+v", request.Records)
				}
				registeredURL = (*request.Records[0].AccessMethods)[0].AccessUrl.Url
				response.WriteHeader(http.StatusCreated)
				if err := json.NewEncoder(response).Encode(struct {
					Records []internalapi.InternalRecord `json:"records"`
				}{Records: request.Records}); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			return response.Result(), nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	rt := &pushRuntime{
		API:            &drs.Connection{Client: client, Endpoint: "http://example.test", Organization: "org", ProjectId: "project"},
		Logger:         logger.NewNoOpLogger(),
		Scope:          pushScope{Organization: "org", Project: "project", Bucket: "bucket"},
		DRSObjectsRoot: objectsRoot,
	}
	file := lfs.LfsFileInfo{Oid: oid, Name: "data/file.bin", Size: int64(len(payload)), IsPointer: true}
	if err := markPendingPushUpload(rt, oid); err != nil {
		t.Fatalf("mark interrupted upload pending: %v", err)
	}
	receipt, err := uploadedPushReceiptPath(rt, oid, file, localObject)
	if err != nil {
		t.Fatal(err)
	}
	receipt += ".target-v2"
	if err := writePushMarker(receipt); err != nil {
		t.Fatalf("write target receipt: %v", err)
	}

	// Simulate a process that stopped after publishing the receipt but
	// before cleaning up its staged payload.
	snapshot, err := verifiedUploadSnapshotPath(rt, uploadCandidate{oid: oid, file: file, obj: localObject}, oid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(snapshot), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapshot, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	lockPath, err := verifiedUploadSnapshotLockPath(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}

	session := &batchSyncSession{
		ctx:            t.Context(),
		rt:             rt,
		filesByOID:     map[string]pushFile{oid: {info: file, paths: []string{file.Name}}},
		drsObjByOID:    make(map[string]*drsapi.DrsObject),
		existingByHash: make(map[string][]drsapi.DrsObject),
		uploadRequired: make(map[string]bool),
	}
	if err := session.syncObjects([]string{oid}, nil); err != nil {
		t.Fatalf("syncObjects: %v", err)
	}
	if _, err := os.Stat(snapshot); !os.IsNotExist(err) {
		t.Fatalf("snapshot after receipt-led registration: %v", err)
	}

	if registeredURL != "s3://bucket/new-key" {
		t.Fatalf("registered access URL = %q, want retargeted URL", registeredURL)
	}
	if _, err := os.Stat(receipt); !os.IsNotExist(err) {
		t.Fatalf("completed target receipt was not removed after registration, stat error = %v", err)
	}
}

func TestOlderSyfonPresenceEndpointIsProbedOncePerPush(t *testing.T) {
	oid := strings.Repeat("a", 64)
	var presenceRequests, legacyRequests int
	client, err := syclient.New("http://example.test", syclient.WithHTTPClient(&http.Client{
		Transport: pushRetryRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			response := httptest.NewRecorder()
			response.Header().Set("Content-Type", "application/json")
			switch req.URL.Path {
			case "/index/bulk/sha256/missing":
				presenceRequests++
				response.WriteHeader(http.StatusNotFound)
			case "/index/bulk/hashes":
				legacyRequests++
				results := map[string][]internalapi.InternalRecord{
					oid: {{
						Did:              "existing-object",
						ControlledAccess: &[]string{"/organization/org/project/project"},
					}},
				}
				if err := json.NewEncoder(response).Encode(map[string]any{"results": results}); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
			}
			return response.Result(), nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	session := &batchSyncSession{
		ctx: t.Context(),
		rt: &pushRuntime{
			API:   &drs.Connection{Client: client, Organization: "org", ProjectId: "project"},
			Scope: pushScope{Organization: "org", Project: "project"},
		},
		oids: []string{oid},
	}
	for range 3 {
		presence, err := session.lookupScopedPresence()
		if err != nil || presence != nil {
			t.Fatalf("presence = %v, error = %v, want legacy fallback", presence, err)
		}
		if err := session.lookupMetadata(presence); err != nil {
			t.Fatal(err)
		}
		if !session.presentInScope[oid] || len(session.existingByHash[oid]) != 1 {
			t.Fatalf("legacy lookup failed to recover the scoped record: %+v", session.existingByHash)
		}
	}
	if presenceRequests != 1 || legacyRequests != 3 {
		t.Fatalf("requests: presence=%d legacy=%d, want 1 and 3", presenceRequests, legacyRequests)
	}
}
