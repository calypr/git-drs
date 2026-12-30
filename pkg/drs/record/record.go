package record

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/bytedance/sonic"
	drsapi "github.com/calypr/syfon/apigen/drs"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	syfoncommon "github.com/calypr/syfon/client/access"
	"github.com/calypr/syfon/client/hash"
	"github.com/google/uuid"
)

// UUIDNamespace is the legacy deterministic UUID namespace used to derive
// local DRS IDs from "<projectID>:<sha256>". It intentionally uses the DNS
// namespace UUID value because existing deployed git-drs records were generated
// with this exact namespace. Do not change it without a DRS ID migration plan.
var UUIDNamespace = uuid.MustParse("6ba7b810-9dad-11d1-80b4-00c04fd430c8")

func NormalizeOid(raw string) string {
	return hash.NormalizeChecksum(raw)
}

// PlaceholderChecksumValue keeps the synthetic OID out of Syfon's SHA-256
// lookup path, which only searches checksums explicitly typed as sha256.
func PlaceholderChecksumValue(oid string) string {
	normalized := NormalizeOid(oid)
	if len(normalized) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(normalized); err != nil {
		return ""
	}
	return "git-drs-placeholder/" + normalized
}

// IsPlaceholderChecksumValue also accepts the original raw-OID representation.
func IsPlaceholderChecksumValue(value, oid string) bool {
	normalized := NormalizeOid(oid)
	if normalized == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(value), normalized) ||
		strings.EqualFold(strings.TrimSpace(value), PlaceholderChecksumValue(normalized))
}

// HasPlaceholderChecksum reports whether the record carries the synthetic OID.
func HasPlaceholderChecksum(obj *drsapi.DrsObject, oid string) bool {
	if obj == nil {
		return false
	}
	for _, checksum := range obj.Checksums {
		if strings.EqualFold(strings.TrimSpace(checksum.Type), "git-drs-placeholder") && IsPlaceholderChecksumValue(checksum.Checksum, oid) {
			return true
		}
	}
	return false
}

type Builder struct {
	Bucket        string
	Project       string
	Organization  string
	StoragePrefix string
	Provider      string
	AccessScheme  string
}

func NewBuilder(bucket, project string) Builder {
	return Builder{Bucket: bucket, Project: project}
}

func (b Builder) Build(fileName string, checksum string, size int64, drsID string) (*drsapi.DrsObject, error) {
	prefix := strings.Trim(strings.TrimSpace(b.StoragePrefix), "/")
	return BuildWithPrefix(fileName, checksum, size, drsID, b.Bucket, b.Organization, b.Project, prefix)
}

func BuildWithPrefix(fileName string, checksum string, size int64, drsID string, bucket string, org string, project string, prefix string) (*drsapi.DrsObject, error) {
	return BuildWithOptions(fileName, checksum, size, drsID, LocationOptions{
		Bucket:        bucket,
		Organization:  org,
		Project:       project,
		StoragePrefix: prefix,
	})
}

func ConvertToInternalRecord(obj *drsapi.DrsObject, organization string, project string) internalapi.InternalRecord {
	if obj == nil {
		return internalapi.InternalRecord{}
	}
	hashes := make(internalapi.HashInfo, len(obj.Checksums))
	for _, checksum := range obj.Checksums {
		typ := strings.TrimSpace(checksum.Type)
		val := strings.TrimSpace(checksum.Checksum)
		if typ == "" || val == "" {
			continue
		}
		hashes[typ] = val
	}
	record := internalapi.InternalRecord{
		Did:              strings.TrimSpace(obj.Id),
		AccessMethods:    obj.AccessMethods,
		ControlledAccess: obj.ControlledAccess,
		Description:      obj.Description,
		Name:             obj.Name,
		Hashes:           &hashes,
		Size:             &obj.Size,
		Version:          obj.Version,
	}
	if organization = strings.TrimSpace(organization); organization != "" {
		record.Organization = &organization
	}
	if project = strings.TrimSpace(project); project != "" {
		record.Project = &project
	}
	return record
}

type LocationOptions struct {
	Bucket        string
	Organization  string
	Project       string
	StoragePrefix string
	Provider      string
	AccessScheme  string
}

func BuildWithOptions(fileName string, checksum string, size int64, drsID string, opts LocationOptions) (*drsapi.DrsObject, error) {
	checksum = hash.NormalizeChecksum(checksum)
	if checksum == "" {
		return nil, fmt.Errorf("checksum is required")
	}

	obj := &drsapi.DrsObject{
		Id:      drsID,
		SelfUri: "drs://" + drsID,
		Size:    size,
		Name:    &fileName,
		Checksums: []drsapi.Checksum{
			{Type: "sha256", Checksum: checksum},
		},
	}

	if opts.Bucket == "" {
		return obj, nil
	}

	prefix := strings.Trim(strings.TrimSpace(opts.StoragePrefix), "/")

	accessURL, methodType, err := BuildAccessURL(opts.Bucket, prefix, checksum, opts.Provider, opts.AccessScheme)
	if err != nil {
		return nil, err
	}

	am := drsapi.AccessMethod{
		Type:      drsapi.AccessMethodType(methodType),
		AccessUrl: &drsapi.AccessURL{Url: accessURL},
	}
	ams := []drsapi.AccessMethod{am}
	obj.AccessMethods = &ams
	if authzMap := syfoncommon.AuthzMapFromScope(opts.Organization, opts.Project); authzMap != nil {
		controlled := syfoncommon.AuthzMapToControlledAccess(authzMap)
		obj.ControlledAccess = &controlled
	}
	return obj, nil
}

func BuildAccessURL(bucket string, prefix string, key string, provider string, accessScheme string) (string, string, error) {
	bucket = strings.TrimSpace(bucket)
	key = strings.Trim(strings.TrimSpace(key), "/")
	if bucket == "" {
		return "", "", fmt.Errorf("bucket is required")
	}
	if key == "" {
		return "", "", fmt.Errorf("key is required")
	}

	scheme := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(accessScheme)), "://")
	if scheme == "" {
		scheme = schemeFromProvider(provider)
	}

	if u, err := url.Parse(bucket); err == nil && u.Scheme != "" {
		scheme = strings.ToLower(u.Scheme)
		bucket = u.Host
		basePath := strings.Trim(u.Path, "/")
		if basePath != "" {
			if prefix == "" {
				prefix = basePath
			} else {
				prefix = strings.Trim(basePath+"/"+strings.Trim(prefix, "/"), "/")
			}
		}
	}

	if scheme == "" {
		scheme = "s3"
	}
	methodType := accessMethodTypeForScheme(scheme)
	path := key
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix != "" {
		path = prefix + "/" + key
	}
	return fmt.Sprintf("%s://%s/%s", scheme, bucket, path), methodType, nil
}

func schemeFromProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "s3", "aws", "minio":
		return "s3"
	case "gcs", "gcp", "google", "gs":
		return "gs"
	case "azure", "azblob", "blob":
		return "az"
	default:
		return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(provider)), "://")
	}
}

func accessMethodTypeForScheme(scheme string) string {
	switch strings.ToLower(strings.TrimSuffix(strings.TrimSpace(scheme), "://")) {
	case "gcs", "gs":
		return string(drsapi.AccessMethodTypeGs)
	case "s3":
		return string(drsapi.AccessMethodTypeS3)
	default:
		return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(scheme), "://"))
	}
}

func objectPath(basePath string, oid string) (string, error) {
	if basePath == "" {
		return "", fmt.Errorf("object base path is required")
	}
	oid = strings.TrimSpace(oid)
	if len(oid) >= len("sha256:") && strings.EqualFold(oid[:len("sha256:")], "sha256:") {
		oid = oid[len("sha256:"):]
	}
	if len(oid) != 64 {
		return "", fmt.Errorf("error: %s is not a valid sha256 hash", oid)
	}
	if _, err := hex.DecodeString(oid); err != nil {
		return "", fmt.Errorf("error: %s is not a valid sha256 hash", oid)
	}
	oid = strings.ToLower(oid)
	basePath = filepath.Clean(basePath)
	objectPath := filepath.Join(basePath, oid[:2], oid[2:4], oid)
	rel, err := filepath.Rel(basePath, objectPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("error: object path escapes base path")
	}
	return objectPath, nil
}

func WriteObject(basePath string, drsObj *drsapi.DrsObject, oid string) error {
	drsObjBytes, err := sonic.ConfigFastest.Marshal(drsObj)
	if err != nil {
		return fmt.Errorf("error marshalling DRS object for oid %s: %v", oid, err)
	}

	drsObjPath, err := objectPath(basePath, oid)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(drsObjPath), 0o755); err != nil {
		return fmt.Errorf("error creating directory for %s: %v", drsObjPath, err)
	}

	if err := os.WriteFile(drsObjPath, drsObjBytes, 0o644); err != nil {
		return fmt.Errorf("error writing %s: %v", drsObjPath, err)
	}
	return nil
}

func ReadObject(basePath string, oid string) (*drsapi.DrsObject, error) {
	path, err := objectPath(basePath, oid)
	if err != nil {
		return nil, fmt.Errorf("error getting object path for oid %s: %w", oid, err)
	}

	drsObjBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("error reading DRS object for oid %s: %w", oid, err)
	}

	var drsObject drsapi.DrsObject
	if err := sonic.ConfigFastest.Unmarshal(drsObjBytes, &drsObject); err != nil {
		return nil, fmt.Errorf("error unmarshaling DRS object for oid %s: %w", oid, err)
	}

	return &drsObject, nil
}

var ErrNoSHA256 = errors.New("server returned DRS object without SHA-256 hash")

func NormalizeSHA256(value string) (string, error) {
	value = strings.TrimPrefix(strings.TrimSpace(value), "sha256:")
	if len(value) == 64 {
		if _, err := hex.DecodeString(value); err == nil {
			return strings.ToLower(value), nil
		}
	}
	return "", errors.New("expected a SHA-256 digest of 64 hexadecimal digits")
}

// ContentSHA256 rejects conflicting metadata regardless of checksum order.
func ContentSHA256(checksums []drsapi.Checksum) (string, error) {
	var digest string
	for _, sum := range checksums {
		switch strings.ToLower(strings.TrimSpace(sum.Type)) {
		case "sha256", "sha-256":
			value, err := NormalizeSHA256(sum.Checksum)
			if err != nil {
				return "", err
			}
			if digest != "" && digest != value {
				return "", errors.New("conflicting DRS SHA-256 checksums")
			}
			digest = value
		}
	}
	if digest == "" {
		return "", ErrNoSHA256
	}
	return digest, nil
}
