package upload

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/calypr/git-drs/pkg/drs/lookup"
	drsrecord "github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/logger"
	drsapi "github.com/calypr/syfon/apigen/drs"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	syaccess "github.com/calypr/syfon/client/access"
	"github.com/calypr/syfon/client/hash"
	"github.com/google/uuid"
)

type pushRegistration struct {
	oid    string
	record internalapi.InternalRecord
}

const metadataLookupBatchSize = 500
const metadataExistenceBatchSize = 10000
const metadataRegisterBatchSize = 250

func (s *batchSyncSession) lookupScopedPresence() (map[string]bool, error) {
	if s.noScopedPresence {
		return nil, nil
	}
	if strings.TrimSpace(s.rt.Scope.Organization) == "" || strings.TrimSpace(s.rt.Scope.Project) == "" {
		s.debug("bulk missing sha256 check requires an organization and project; using legacy metadata lookup")
		return nil, nil
	}
	present := make(map[string]bool, len(s.oids))
	batches := chunkStrings(s.oids, metadataExistenceBatchSize)
	for idx, batch := range batches {
		s.status("DRS: checking remote metadata existence batch %d/%d (%d object(s))", idx+1, len(batches), len(batch))
		s.debug("metadata existence lookup batch", "batch", idx+1, "batches", len(batches), "size", len(batch))
		missing, err := lookup.MissingSHA256ForScope(s.ctx, s.rt.API.Client, s.rt.API.Organization, s.rt.API.ProjectId, batch)
		if err != nil {
			if errors.Is(err, lookup.ErrBulkMissingSHA256Unsupported) {
				s.noScopedPresence = true
				s.status("DRS: remote Syfon does not support bulk SHA-256 existence checks; falling back to legacy metadata lookup")
				s.debug("bulk missing sha256 endpoint unsupported; using legacy metadata lookup")
				return nil, nil
			}
			return nil, fmt.Errorf("batch metadata existence check failed: %w", err)
		}
		missingSet := make(map[string]struct{}, len(missing))
		for _, oid := range missing {
			missingSet[strings.ToLower(drsrecord.NormalizeOid(oid))] = struct{}{}
		}
		for _, oid := range batch {
			_, isMissing := missingSet[strings.ToLower(drsrecord.NormalizeOid(oid))]
			present[oid] = !isMissing
		}
	}
	return present, nil
}

func (s *batchSyncSession) lookupMetadata(scopedPresence map[string]bool) error {
	s.existingByHash = make(map[string][]drsapi.DrsObject, len(s.oids))
	s.presentInScope = make(map[string]bool, len(s.oids))
	if scopedPresence == nil {
		return s.lookupMetadataLegacy()
	}
	for _, oid := range s.oids {
		s.presentInScope[oid] = scopedPresence[oid]
	}

	missingOIDs := make([]string, 0)
	for _, oid := range s.oids {
		if !s.presentInScope[oid] {
			missingOIDs = append(missingOIDs, oid)
		}
	}
	if len(missingOIDs) > 0 {
		s.status("DRS: checking reusable metadata for %d missing object(s)", len(missingOIDs))
		for idx, batch := range chunkStrings(missingOIDs, metadataLookupBatchSize) {
			s.debug("reusable metadata lookup batch", "batch", idx+1, "batches", (len(missingOIDs)+metadataLookupBatchSize-1)/metadataLookupBatchSize, "size", len(batch))
			objectsByHash, err := lookup.ObjectsByHashes(s.ctx, s.rt.API.Client, batch)
			if err != nil {
				return fmt.Errorf("reusable metadata lookup failed: %w", err)
			}
			for _, oid := range batch {
				s.existingByHash[oid] = append(s.existingByHash[oid], objectsByHash[oid]...)
			}
		}
	}

	urlOIDs := make([]string, 0)
	for _, oid := range s.oids {
		if !s.presentInScope[oid] {
			continue
		}
		pending, err := hasPendingPushUpload(s.rt, oid)
		if err != nil {
			return fmt.Errorf("check pending upload for oid %s: %w", oid, err)
		}
		if s.rt.Tuning.ForceUpload || pending {
			urlOIDs = append(urlOIDs, oid)
			continue
		}
		if localObj := s.localRecord(oid); localObj != nil && firstAccessURL(localObj) != "" {
			urlOIDs = append(urlOIDs, oid)
		}
	}
	for _, batch := range chunkStrings(urlOIDs, metadataLookupBatchSize) {
		objectsByHash, err := lookup.ObjectsByHashesForScope(s.ctx, s.rt.API.Client, s.rt.API.Organization, s.rt.API.ProjectId, batch)
		if err != nil {
			return fmt.Errorf("targeted metadata lookup failed: %w", err)
		}
		for _, oid := range batch {
			s.existingByHash[oid] = objectsByHash[oid]
		}
	}
	return nil
}

func (s *batchSyncSession) lookupMetadataLegacy() error {
	batches := chunkStrings(s.oids, metadataLookupBatchSize)
	for idx, batch := range batches {
		s.status("DRS: checking remote metadata batch %d/%d (%d checksum(s), one Syfon request)", idx+1, len(batches), len(batch))
		s.debug("metadata lookup batch", "batch", idx+1, "batches", len(batches), "size", len(batch))
		objectsByHash, err := lookup.ObjectsByHashes(s.ctx, s.rt.API.Client, batch)
		if err != nil {
			return fmt.Errorf("batch hash lookup failed: %w", err)
		}
		for _, oid := range batch {
			s.existingByHash[oid] = append(s.existingByHash[oid], objectsByHash[oid]...)
		}
	}
	for _, oid := range s.oids {
		if match, err := lookup.FindMatchingRecord(s.existingByHash[oid], s.rt.Scope.Organization, s.rt.Scope.Project); err == nil && match != nil {
			s.presentInScope[oid] = true
		}
	}
	return nil
}

func chunkStrings(items []string, size int) [][]string {
	if len(items) == 0 {
		return nil
	}
	if size <= 0 || len(items) <= size {
		return [][]string{items}
	}
	chunks := make([][]string, 0, (len(items)+size-1)/size)
	for start := 0; start < len(items); start += size {
		end := start + size
		if end > len(items) {
			end = len(items)
		}
		chunks = append(chunks, items[start:end])
	}
	return chunks
}

func (s *batchSyncSession) planMetadataRegistration() ([]pushRegistration, error) {
	var registrations []pushRegistration
	register := func(oid string, obj *drsapi.DrsObject) {
		registrations = append(registrations, pushRegistration{oid: oid, record: s.metadataRecordForOID(oid, obj)})
	}

	for idx, oid := range s.oids {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		if idx > 0 && idx%500 == 0 {
			s.debug("processing metadata object", "object", idx, "total", len(s.oids))
		}
		recs, lookedUp := s.existingByHash[oid]
		if s.presentInScope[oid] && !lookedUp && !s.rt.Tuning.ForceUpload {
			continue
		}
		pendingUpload, err := hasPendingPushUpload(s.rt, oid)
		if err != nil {
			return nil, fmt.Errorf("check pending upload for oid %s: %w", oid, err)
		}
		obj, err := s.getOrCreateDRSObjectCandidate(oid)
		if err != nil {
			return nil, err
		}
		s.drsObjByOID[oid] = obj

		if s.presentInScope[oid] {
			match, matchErr := lookup.FindMatchingRecord(recs, s.rt.Scope.Organization, s.rt.Scope.Project)
			if matchErr != nil || match == nil {
				if s.rt.Tuning.ForceUpload {
					return nil, fmt.Errorf("force upload requires the existing scoped record for oid %s", oid)
				}
				return nil, fmt.Errorf("cannot resolve the existing scoped record for oid %s", oid)
			}
			s.drsObjByOID[oid] = match
			if localObj := s.localRecord(oid); localObj != nil {
				if localURL := firstAccessURL(localObj); localURL != "" && localURL != firstAccessURL(match) {
					obj.Id = match.Id
					s.drsObjByOID[oid] = obj
					register(oid, obj)
				}
			}
			s.uploadRequired[oid] = s.rt.Tuning.ForceUpload || pendingUpload
			continue
		}
		if len(recs) == 0 {
			// add-url deliberately does not place payload bytes in the local LFS
			// cache. Its locally stored DRS object is nevertheless actionable
			// because it points at an existing external object. Register that
			// metadata without scheduling an upload.
			if hasResolvableAccessMethod(s.localRecord(oid)) {
				s.drsObjByOID[oid] = obj
				register(oid, obj)
				s.uploadRequired[oid] = pendingUpload
				continue
			}

			register(oid, obj)
			s.uploadRequired[oid] = true
			continue
		}
		if match, err := lookup.FindMatchingRecord(recs, s.rt.Scope.Organization, s.rt.Scope.Project); err == nil && match != nil {
			s.presentInScope[oid] = true
			// The record is normally already registered in this scope, so avoid
			// rewriting it on every push. An explicit local access URL (for
			// example one created by add-url) is an intentional metadata change,
			// however, and must be propagated even when the server can already
			// resolve the object by checksum.
			localObj := s.localRecord(oid)
			localSHA256 := objectSHA256(obj)
			if s.filesByOID[oid].info.Placeholder && localObj == nil && (localSHA256 == "" || strings.EqualFold(localSHA256, oid)) {
				s.drsObjByOID[oid] = match
				s.uploadRequired[oid] = s.rt.Tuning.ForceUpload || pendingUpload
				continue
			}
			localURL := firstAccessURL(obj)
			if localObj != nil {
				localURL = firstAccessURL(localObj)
			}
			placeholderRegistered := !s.filesByOID[oid].info.Placeholder || drsrecord.HasPlaceholderChecksum(match, oid)
			remoteSHA256 := objectSHA256(match)
			if localSHA256 != "" && remoteSHA256 != "" && !strings.EqualFold(localSHA256, remoteSHA256) {
				return nil, fmt.Errorf("local sha256 %s conflicts with remote sha256 %s for placeholder oid %s", localSHA256, remoteSHA256, oid)
			}
			if (localURL != "" && localURL != firstAccessURL(match)) || !placeholderRegistered || missingSHA256Checksum(obj, match) {
				s.drsObjByOID[oid] = obj
				register(oid, obj)
				s.uploadRequired[oid] = s.rt.Tuning.ForceUpload || pendingUpload
			} else {
				s.drsObjByOID[oid] = match
				s.uploadRequired[oid] = s.rt.Tuning.ForceUpload || pendingUpload
			}
			continue
		}

		reusable := s.findReusableRecord(recs)
		if reusable != nil && !s.rt.Tuning.ForceUpload {
			reuseObj, err := s.buildReusableScopedObject(oid, reusable)
			if err != nil {
				return nil, err
			}
			s.drsObjByOID[oid] = reuseObj
			register(oid, reuseObj)
			s.uploadRequired[oid] = pendingUpload
			continue
		}

		register(oid, obj)
		s.uploadRequired[oid] = true
	}

	return registrations, nil
}

func (s *batchSyncSession) registerMetadata(registrations []pushRegistration) error {
	if len(registrations) == 0 {
		return nil
	}
	toRegister := make([]internalapi.InternalRecord, 0, len(registrations))
	for _, registration := range registrations {
		toRegister = append(toRegister, registration.record)
	}

	if s.reporter != nil {
		s.reporter.OnMetadataPlan(MetadataPlanSummary{TotalObjects: len(toRegister)})
		s.reporter.OnMetadataProgress(MetadataProgressEvent{
			Completed: 0,
			Total:     len(toRegister),
			Phase:     MetadataProgressRegistering,
		})
	}

	logger.RepositoryLogger(s.rt.Logger).InfoContext(s.ctx, "registering missing metadata", "records", len(toRegister))
	for start := 0; start < len(toRegister); start += metadataRegisterBatchSize {
		end := start + metadataRegisterBatchSize
		if end > len(toRegister) {
			end = len(toRegister)
		}
		batch := toRegister[start:end]
		registered, err := s.rt.API.Client.InternalAPI().InternalBulkCreateWithResponse(s.ctx, internalapi.InternalBulkCreateJSONRequestBody(
			internalapi.BulkCreateRequest{Records: batch},
		))
		if err != nil {
			return fmt.Errorf("bulk register failed for batch %d-%d: %w", start+1, end, err)
		}
		if registered.JSON201 == nil {
			return fmt.Errorf("bulk register failed for batch %d-%d: unexpected response %d", start+1, end, registered.StatusCode())
		}
		if registered.JSON201.Records == nil || len(*registered.JSON201.Records) != len(batch) {
			return fmt.Errorf("bulk register failed for batch %d-%d: incomplete record response", start+1, end)
		}
		matched := make([]bool, len(batch))
		for _, rec := range *registered.JSON201.Records {
			matchIndex := -1
			for i, requested := range batch {
				if !matched[i] && sameRegistrationIdentity(requested, rec) {
					matchIndex = i
					break
				}
			}
			if matchIndex < 0 {
				return fmt.Errorf("bulk register failed for batch %d-%d: response included an unrequested or mismatched record", start+1, end)
			}
			matched[matchIndex] = true
			if obj := s.drsObjByOID[registrations[start+matchIndex].oid]; obj != nil && strings.TrimSpace(obj.Id) == "" {
				obj.Id = strings.TrimSpace(rec.Did)
			}
		}
		for _, wasMatched := range matched {
			if !wasMatched {
				return fmt.Errorf("bulk register failed for batch %d-%d: response did not confirm every requested record", start+1, end)
			}
		}
		if s.reporter != nil {
			s.reporter.OnMetadataProgress(MetadataProgressEvent{
				Completed: end,
				Total:     len(toRegister),
				Phase:     MetadataProgressRegistering,
			})
		}
	}
	if s.reporter != nil {
		s.reporter.OnMetadataProgress(MetadataProgressEvent{
			Completed: len(toRegister),
			Total:     len(toRegister),
			Phase:     MetadataProgressCompleted,
		})
	}
	return nil
}

func sameRegistrationIdentity(requested, registered internalapi.InternalRecord) bool {
	if requested.Hashes == nil || len(*requested.Hashes) == 0 {
		return false
	}
	if !sameRegistrationScope(requested, registered) {
		return false
	}
	if registered.Hashes == nil {
		return false
	}
	for checksumType, checksum := range *requested.Hashes {
		if (*registered.Hashes)[checksumType] != checksum {
			return false
		}
	}
	return true
}

func sameRegistrationScope(requested, registered internalapi.InternalRecord) bool {
	if sameOptionalString(requested.Organization, registered.Organization) && sameOptionalString(requested.Project, registered.Project) {
		return true
	}
	// Syfon bulk create can return scope through controlled_access alone.
	if registered.Organization != nil || registered.Project != nil || requested.Organization == nil || registered.ControlledAccess == nil {
		return false
	}
	project := ""
	if requested.Project != nil {
		project = *requested.Project
	}
	resource, err := syaccess.ResourcePath(*requested.Organization, project)
	if err != nil || resource == "" {
		return false
	}
	return slices.ContainsFunc(*registered.ControlledAccess, func(value string) bool {
		return syaccess.NormalizeAccessResource(value) == resource
	})
}

func sameOptionalString(requested, registered *string) bool {
	if requested == nil {
		return registered == nil
	}
	return registered != nil && *requested == *registered
}

func (s *batchSyncSession) metadataRecordForOID(oid string, obj *drsapi.DrsObject) internalapi.InternalRecord {
	record := drsrecord.ConvertToInternalRecord(obj, s.rt.Scope.Organization, s.rt.Scope.Project)
	if s.filesByOID[oid].info.Placeholder {
		hashes := internalapi.HashInfo{"git-drs-placeholder": drsrecord.PlaceholderChecksumValue(oid)}
		if record.Hashes != nil {
			for checksumType, checksum := range *record.Hashes {
				if strings.EqualFold(strings.TrimSpace(checksumType), "git-drs-placeholder") {
					continue
				}
				if strings.EqualFold(checksumType, "sha256") && drsrecord.NormalizeOid(checksum) == oid {
					continue
				}
				hashes[checksumType] = checksum
			}
		}
		record.Hashes = &hashes
	}
	return record
}

func missingSHA256Checksum(local, remote *drsapi.DrsObject) bool {
	want := objectSHA256(local)
	return want != "" && objectSHA256(remote) == ""
}

func objectSHA256(obj *drsapi.DrsObject) string {
	if obj == nil {
		return ""
	}
	for _, checksum := range obj.Checksums {
		checksumType := strings.ToLower(strings.TrimSpace(checksum.Type))
		if checksumType == "sha256" || checksumType == "sha-256" {
			return hash.NormalizeChecksum(checksum.Checksum)
		}
	}
	return ""
}

func (s *batchSyncSession) findReusableRecord(records []drsapi.DrsObject) *drsapi.DrsObject {
	for i := range records {
		record := records[i]
		if hasResolvableAccessMethod(&record) {
			return &record
		}
	}
	return nil
}

func (s *batchSyncSession) buildReusableScopedObject(oid string, existing *drsapi.DrsObject) (*drsapi.DrsObject, error) {
	file := s.filesByOID[oid].info
	obj, err := scopedDRSObjectForPush(s.rt, oid, file.Name, file.Size, existing)
	if err != nil {
		return nil, fmt.Errorf("failed to build scoped reusable object for oid %s: %w", oid, err)
	}
	if existing != nil && existing.AccessMethods != nil {
		obj.AccessMethods = existing.AccessMethods
	}
	return obj, nil
}

// localRecord caches the original record, including misses, for one push batch.
func (s *batchSyncSession) localRecord(oid string) *drsapi.DrsObject {
	if obj, ok := s.localRecords[oid]; ok {
		return obj
	}
	obj, err := drsrecord.ReadObject(s.rt.DRSObjectsRoot, oid)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.debug("could not read local DRS record", "oid", oid, "error", err)
	}
	if s.localRecords == nil {
		s.localRecords = make(map[string]*drsapi.DrsObject)
	}
	s.localRecords[oid] = obj
	return obj
}

func (s *batchSyncSession) getOrCreateDRSObjectCandidate(oid string) (*drsapi.DrsObject, error) {
	file := s.filesByOID[oid].info
	if localObj := s.localRecord(oid); localObj != nil {
		obj, err := scopedDRSObjectForPush(s.rt, oid, file.Name, file.Size, localObj)
		if err != nil {
			return nil, err
		}
		// add-url records carry an explicit source URL that must survive the
		// normal scoped-object normalization used for push.
		if firstAccessURL(localObj) != "" {
			obj.AccessMethods = localObj.AccessMethods
		}
		return obj, nil
	}
	size := file.Size
	obj, err := scopedDRSObjectForPush(s.rt, oid, file.Name, size, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build drs object for oid %s: %w", oid, err)
	}
	return obj, nil
}

func scopedDRSObjectForPush(rt *pushRuntime, oid string, path string, size int64, existing *drsapi.DrsObject) (*drsapi.DrsObject, error) {
	if rt == nil {
		return existing, nil
	}
	if existing != nil && size < 0 {
		size = existing.Size
	}

	name := strings.TrimSpace(filepath.Base(path))
	if name == "" || name == "." {
		if existing != nil && existing.Name != nil && strings.TrimSpace(*existing.Name) != "" {
			name = strings.TrimSpace(*existing.Name)
		}
	}
	if name == "" || name == "." {
		name = oid
	}

	did := uuid.NewSHA1(drsrecord.UUIDNamespace, []byte(fmt.Sprintf("%s:%s", rt.Scope.Project, drsrecord.NormalizeOid(oid)))).String()
	if existing != nil && existing.Id != "" {
		did = existing.Id
	}

	obj, err := drsrecord.BuildWithPrefix(name, oid, size, did, rt.Scope.Bucket, rt.Scope.Organization, rt.Scope.Project, rt.Scope.StoragePref)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return obj, nil
	}

	if shouldPreserveExistingAccessMethodsForPush(existing, obj, oid) {
		obj.AccessMethods = existing.AccessMethods
	}

	obj.Aliases = existing.Aliases
	obj.Checksums = existing.Checksums
	obj.Contents = existing.Contents
	obj.Description = existing.Description
	obj.MimeType = existing.MimeType
	if existing.Version != nil {
		obj.Version = existing.Version
	}
	if !existing.CreatedTime.IsZero() {
		obj.CreatedTime = existing.CreatedTime
	}
	if existing.UpdatedTime != nil {
		obj.UpdatedTime = existing.UpdatedTime
	}
	return obj, nil
}

func shouldPreserveExistingAccessMethodsForPush(existing *drsapi.DrsObject, generated *drsapi.DrsObject, oid string) bool {
	existingURL := firstAccessURL(existing)
	if existingURL == "" {
		return false
	}
	generatedURL := firstAccessURL(generated)
	if existingURL == generatedURL {
		return true
	}
	existingBucket, existingKey, existingOK := parseStorageURL(existingURL)
	if !existingOK {
		return true
	}
	generatedBucket, generatedKey, generatedOK := parseStorageURL(generatedURL)
	normalizedOID := strings.Trim(strings.TrimPrefix(strings.TrimSpace(oid), "sha256:"), "/")
	existingKey = strings.Trim(existingKey, "/")
	if strings.EqualFold(existingBucket, "objects") {
		return false
	}
	if generatedOK && existingKey == "" {
		return false
	}
	if generatedOK && !strings.EqualFold(existingBucket, generatedBucket) && existingKey == normalizedOID {
		return false
	}
	if generatedOK && existingKey == generatedKey && strings.EqualFold(existingBucket, generatedBucket) {
		return true
	}
	return true
}

func firstAccessURL(obj *drsapi.DrsObject) string {
	if obj == nil || obj.AccessMethods == nil || len(*obj.AccessMethods) == 0 {
		return ""
	}
	am := (*obj.AccessMethods)[0]
	if am.AccessUrl == nil {
		return ""
	}
	return strings.TrimSpace(am.AccessUrl.Url)
}

func parseStorageURL(raw string) (bucket string, key string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "s3", "gs", "azblob":
		return u.Host, strings.Trim(u.Path, "/"), true
	default:
		return "", "", false
	}
}
