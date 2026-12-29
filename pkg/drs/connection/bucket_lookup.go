package connection

import (
	"context"
	"fmt"
	"strings"

	"github.com/calypr/git-drs/pkg/drs/config"

	bucketapi "github.com/calypr/syfon/apigen/bucketapi"
	syclient "github.com/calypr/syfon/client"
	syfoncommon "github.com/calypr/syfon/client/access"
)

// ResolveBucketScope uses an authenticated Syfon SDK client to find a bucket
// visible for the requested project or organization.
func ResolveBucketScope(ctx context.Context, client *syclient.Client, organization, project, preferredBucket string) (config.ResolvedBucketScope, error) {
	if client == nil {
		return config.ResolvedBucketScope{}, fmt.Errorf("bucket list client is required")
	}
	payload, err := client.Buckets().List(ctx)
	if err != nil {
		return config.ResolvedBucketScope{}, fmt.Errorf("request bucket list: %w", err)
	}

	bucket, err := resolveBucketFromPayload(payload, organization, project, preferredBucket)
	if err != nil {
		return config.ResolvedBucketScope{}, err
	}
	return config.ResolvedBucketScope{Bucket: bucket}, nil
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
