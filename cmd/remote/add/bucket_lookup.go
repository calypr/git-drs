package add

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/calypr/git-drs/pkg/drs/config"

	"github.com/calypr/git-drs/pkg/drs/connection"
	"github.com/calypr/git-drs/pkg/logger"
	syclient "github.com/calypr/syfon/client"
)

func resolveBucketScopeFromLocalServer(ctx context.Context, endpoint, username, password, organization, project, preferredBucket string) (config.ResolvedBucketScope, error) {
	if strings.TrimSpace(endpoint) == "" {
		return config.ResolvedBucketScope{}, fmt.Errorf("missing API endpoint for server bucket lookup")
	}

	client, err := syclient.New(endpoint,
		syclient.WithHTTPClient(http.DefaultClient),
		syclient.WithBasicAuth(username, password),
	)
	if err != nil {
		return config.ResolvedBucketScope{}, fmt.Errorf("build bucket list client: %w", err)
	}
	logger.DebugHTTPClient(client.HTTPClient())
	return connection.ResolveBucketScope(ctx, client, organization, project, preferredBucket)
}
