package add

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/calypr/git-drs/pkg/drslog"
	"github.com/calypr/git-drs/pkg/gitrepo"
	"github.com/calypr/git-drs/pkg/remote"
	syclient "github.com/calypr/syfon/client"
)

func resolveBucketScopeFromLocalServer(ctx context.Context, endpoint, username, password, organization, project, preferredBucket string) (gitrepo.ResolvedBucketScope, error) {
	if strings.TrimSpace(endpoint) == "" {
		return gitrepo.ResolvedBucketScope{}, fmt.Errorf("missing API endpoint for server bucket lookup")
	}

	client, err := syclient.New(endpoint,
		syclient.WithHTTPClient(http.DefaultClient),
		syclient.WithBasicAuth(username, password),
	)
	if err != nil {
		return gitrepo.ResolvedBucketScope{}, fmt.Errorf("build bucket list client: %w", err)
	}
	drslog.DebugHTTPClient(client.HTTPClient())
	return remote.ResolveBucketScope(ctx, client, organization, project, preferredBucket)
}
