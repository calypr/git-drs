package drs

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/calypr/git-drs/pkg/git"
	bucketapi "github.com/calypr/syfon/apigen/bucketapi"
	syclient "github.com/calypr/syfon/client"
	syfoncommon "github.com/calypr/syfon/client/access"
)

type ResolvedBucketScope struct {
	Bucket string
	Prefix string
}

// ResolveBucketScope returns the effective bucket/prefix for an org+project.
// It prefers explicit bucket-map entries and validates conflicts with any
// configured fallback values.
func ResolveBucketScope(organization, project, configuredBucket, configuredPrefix string) (ResolvedBucketScope, error) {
	organization = strings.TrimSpace(organization)
	project = strings.TrimSpace(project)
	configuredBucket = strings.TrimSpace(configuredBucket)
	configuredPrefix = strings.Trim(strings.TrimSpace(configuredPrefix), "/")

	if organization == "" {
		if configuredBucket == "" {
			return ResolvedBucketScope{}, fmt.Errorf("bucket is required when organization is empty")
		}
		return ResolvedBucketScope{
			Bucket: configuredBucket,
			Prefix: configuredPrefix,
		}, nil
	}

	orgMapping, hasOrgMapping, err := GetBucketMapping(organization, "")
	if err != nil {
		return ResolvedBucketScope{}, fmt.Errorf("resolve bucket mapping for organization=%q: %w", organization, err)
	}

	var projectMapping BucketMapping
	hasProjectMapping := false
	if project != "" {
		projectMapping, hasProjectMapping, err = getExactBucketMapping(organization, project)
		if err != nil {
			return ResolvedBucketScope{}, fmt.Errorf("resolve bucket mapping for organization=%q project=%q: %w", organization, project, err)
		}
	}

	if hasOrgMapping {
		bucket := strings.TrimSpace(orgMapping.Bucket)
		if bucket == "" {
			return ResolvedBucketScope{}, fmt.Errorf("bucket mapping for organization=%q is missing bucket", organization)
		}
		return ResolvedBucketScope{
			Bucket: bucket,
			Prefix: joinBucketPrefixes(orgMapping.Prefix, projectMapping.Prefix),
		}, nil
	}

	if hasProjectMapping {
		bucket := strings.TrimSpace(projectMapping.Bucket)
		if bucket == "" {
			return ResolvedBucketScope{}, fmt.Errorf("bucket mapping for organization=%q project=%q is missing bucket", organization, project)
		}
		return ResolvedBucketScope{
			Bucket: bucket,
			Prefix: strings.Trim(strings.TrimSpace(projectMapping.Prefix), "/"),
		}, nil
	}

	if configuredBucket == "" {
		if project != "" {
			return ResolvedBucketScope{}, fmt.Errorf("no bucket mapping found for organization=%q project=%q; configure one first with `git drs bucket add-organization --organization %s --path <scheme>://<bucket>/<prefix>` or `git drs bucket add-project --organization %s --project %s --path <scheme>://<bucket>/<prefix>`", organization, project, organization, organization, project)
		}
		return ResolvedBucketScope{}, fmt.Errorf("no bucket mapping found for organization=%q; configure one first with `git drs bucket add-organization --organization %s --path <scheme>://<bucket>/<prefix>`", organization, organization)
	}
	return ResolvedBucketScope{
		Bucket: configuredBucket,
		Prefix: configuredPrefix,
	}, nil
}

func getExactBucketMapping(org, project string) (BucketMapping, bool, error) {
	org = strings.TrimSpace(org)
	project = strings.TrimSpace(project)
	if org == "" || project == "" {
		return BucketMapping{}, false, nil
	}
	bucket, err := git.ConfigString(projectBucketKey(org, project, "bucket"))
	if err != nil {
		return BucketMapping{}, false, err
	}
	if strings.TrimSpace(bucket) == "" {
		return BucketMapping{}, false, nil
	}
	prefix, err := git.ConfigString(projectBucketKey(org, project, "prefix"))
	if err != nil {
		return BucketMapping{}, false, err
	}
	return BucketMapping{
		Bucket: strings.TrimSpace(bucket),
		Prefix: strings.Trim(strings.TrimSpace(prefix), "/"),
	}, true, nil
}

func joinBucketPrefixes(parts ...string) string {
	joined := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.Trim(strings.TrimSpace(part), "/")
		if part != "" {
			joined = append(joined, part)
		}
	}
	return strings.Join(joined, "/")
}

type BucketMapping struct {
	Bucket string
	Prefix string
}

var bucketMapKeyPartSanitizer = regexp.MustCompile(`[^a-z0-9_-]+`)

func normalizeBucketMapKeyPart(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	v = strings.ReplaceAll(v, ".", "_")
	v = bucketMapKeyPartSanitizer.ReplaceAllString(v, "_")
	v = strings.Trim(v, "_")
	return v
}

func orgBucketKey(org, field string) string {
	return fmt.Sprintf("drs.bucketmap.orgs.%s.%s", normalizeBucketMapKeyPart(org), field)
}

func projectBucketKey(org, project, field string) string {
	return fmt.Sprintf("drs.bucketmap.projects.%s.%s.%s", normalizeBucketMapKeyPart(org), normalizeBucketMapKeyPart(project), field)
}

func SetBucketMapping(org, project, bucket, prefix string) error {
	org = strings.TrimSpace(org)
	project = strings.TrimSpace(project)
	bucket = strings.TrimSpace(bucket)
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if org == "" {
		return fmt.Errorf("organization is required")
	}
	if bucket == "" {
		return fmt.Errorf("bucket is required")
	}

	configs := map[string]string{}
	prefixKey := ""
	if project != "" {
		configs[projectBucketKey(org, project, "bucket")] = bucket
		prefixKey = projectBucketKey(org, project, "prefix")
		if prefix != "" {
			configs[prefixKey] = prefix
		}
	} else {
		configs[orgBucketKey(org, "bucket")] = bucket
		prefixKey = orgBucketKey(org, "prefix")
		if prefix != "" {
			configs[prefixKey] = prefix
		}
	}
	if err := git.SetConfig(configs); err != nil {
		return err
	}
	if prefix == "" && prefixKey != "" {
		return git.UnsetConfig([]string{prefixKey})
	}
	return nil
}

func GetBucketMapping(org, project string) (BucketMapping, bool, error) {
	org = strings.TrimSpace(org)
	project = strings.TrimSpace(project)
	if org == "" {
		return BucketMapping{}, false, nil
	}

	// Project-specific mapping takes precedence.
	if project != "" {
		mapping, found, err := getExactBucketMapping(org, project)
		if err != nil {
			return BucketMapping{}, false, err
		}
		if found {
			return mapping, true, nil
		}
	}

	// Fallback: organization-level mapping.
	bucket, err := git.ConfigString(orgBucketKey(org, "bucket"))
	if err != nil {
		return BucketMapping{}, false, err
	}
	if strings.TrimSpace(bucket) == "" {
		return BucketMapping{}, false, nil
	}
	prefix, err := git.ConfigString(orgBucketKey(org, "prefix"))
	if err != nil {
		return BucketMapping{}, false, err
	}
	return BucketMapping{
		Bucket: strings.TrimSpace(bucket),
		Prefix: strings.Trim(strings.TrimSpace(prefix), "/"),
	}, true, nil
}

// ResolveBucketScope uses an authenticated Syfon SDK client to find a bucket
// visible for the requested project or organization.
func DiscoverBucketScope(ctx context.Context, client *syclient.Client, organization, project, preferredBucket string) (ResolvedBucketScope, error) {
	if client == nil {
		return ResolvedBucketScope{}, fmt.Errorf("bucket list client is required")
	}
	payload, err := client.Buckets().List(ctx)
	if err != nil {
		return ResolvedBucketScope{}, fmt.Errorf("request bucket list: %w", err)
	}

	bucket, err := resolveBucketFromPayload(payload, organization, project, preferredBucket)
	if err != nil {
		return ResolvedBucketScope{}, err
	}
	return ResolvedBucketScope{Bucket: bucket}, nil
}

func resolveBucketFromPayload(payload bucketapi.BucketsResponse, organization, project, preferredBucket string) (string, error) {
	projectResource, err := syfoncommon.ResourcePath(organization, project)
	if err != nil {
		return "", err
	}
	orgResource, err := syfoncommon.ResourcePath(organization, "")
	if err != nil {
		return "", err
	}

	for _, resource := range []string{projectResource, orgResource} {
		matches := MatchesBucketResource(payload, resource)
		if len(matches) == 0 {
			continue
		}
		if preferredBucket = strings.TrimSpace(preferredBucket); preferredBucket != "" {
			for _, bucket := range matches {
				if strings.EqualFold(bucket, preferredBucket) {
					return bucket, nil
				}
			}
			return "", fmt.Errorf("selected bucket %q does not match resource %q; choose one of: %s", preferredBucket, resource, strings.Join(matches, ", "))
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		return "", fmt.Errorf("multiple visible server buckets matched resource %q: %s; rerun with --bucket <bucket>", resource, strings.Join(matches, ", "))
	}

	return "", fmt.Errorf("no visible server bucket matched organization=%q project=%q", organization, project)
}

// MatchesBucketResource returns the visible bucket names whose program claims match
// resource. Results are sorted and contain no duplicate bucket names.
func MatchesBucketResource(payload bucketapi.BucketsResponse, resource string) []string {
	resource = syfoncommon.NormalizeAccessResource(resource)
	if resource == "" {
		return nil
	}

	matches := make([]string, 0)
	for bucket, meta := range payload.S3BUCKETS {
		if meta.Programs == nil {
			continue
		}
		for _, candidate := range *meta.Programs {
			if syfoncommon.NormalizeAccessResource(candidate) == resource {
				matches = append(matches, bucket)
				break
			}
		}
	}

	slices.Sort(matches)
	return slices.Compact(matches)
}
