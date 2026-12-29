package add

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/calypr/git-drs/pkg/drs/connection"

	"github.com/calypr/git-drs/pkg/drs/config"
	"github.com/calypr/git-drs/pkg/gitrepo/setup"
	"github.com/calypr/git-drs/pkg/logger"
	syclient "github.com/calypr/syfon/client"
	syconf "github.com/calypr/syfon/client/config"
)

// gen3Options selects a repository-local remote and its credential source.
type gen3Options struct {
	RemoteName string
	CredFile   string
	Token      string
	Bucket     string
	Scope      string
	Logger     *slog.Logger
}

// configureGen3 sets up the Git repository and stores the Gen3 remote and credential profile.
func configureGen3(opts gen3Options) error {
	remoteName, credFile, fenceToken := opts.RemoteName, opts.CredFile, opts.Token
	selectedBucket, scopeArg, logg := opts.Bucket, opts.Scope, opts.Logger
	if logg == nil {
		logg = slog.Default()
	}
	if remoteName == "" {
		return fmt.Errorf("remote name is required")
	}
	if err := setup.EnsureInitialized(logg); err != nil {
		return fmt.Errorf("failed to initialize repository: %w", err)
	}
	organization, project, err := config.ParseScope(scopeArg)
	if err != nil {
		return err
	}

	var accessToken, apiKey, keyID, apiEndpoint string
	configure := syconf.NewConfigure(logg)
	switch {
	case fenceToken != "":
		accessToken = fenceToken
		var err error
		apiEndpoint, err = config.ParseAPIEndpointFromToken(accessToken)
		if err != nil {
			return fmt.Errorf("failed to parse API endpoint from provided access token: %w", err)
		}

	case credFile != "":
		cred, err := configure.Import(credFile, "")
		if err != nil {
			return fmt.Errorf("failed to read credentials file %s: %w", credFile, err)
		}
		accessToken = cred.AccessToken
		apiKey = cred.APIKey
		keyID = cred.KeyID

		apiEndpoint, err = config.ParseAPIEndpointFromToken(cred.APIKey)
		if err != nil {
			return fmt.Errorf("failed to parse API endpoint from API key in credentials file: %w", err)
		}

	default:
		existing, err := configure.Load(remoteName)
		if err != nil {
			return fmt.Errorf("failed to load %s config: %w", remoteName, err)
		} else {
			accessToken = existing.AccessToken
			apiKey = existing.APIKey
			keyID = existing.KeyID
			apiEndpoint = existing.APIEndpoint
		}
	}

	if apiEndpoint == "" {
		return fmt.Errorf("could not determine Gen3 API endpoint")
	}

	cred := &syconf.Credential{
		Profile:            remoteName,
		APIEndpoint:        apiEndpoint,
		APIKey:             apiKey,
		KeyID:              keyID,
		AccessToken:        accessToken, // may be stale
		UseShepherd:        "false",
		MinShepherdVersion: "",
	}
	if err := configure.EnsureExists(); err != nil {
		return fmt.Errorf("prepare Gen3 credential store: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := connection.EnsureValidCredential(ctx, cred, logg); err != nil {
		return fmt.Errorf("failed to verify/refresh Gen3 credential: %w", connection.WrapCredentialValidationError(remoteName, err))
	}

	scope, err := config.ResolveBucketScope(organization, project, "", "")
	if err != nil {
		scope, err = resolveGen3BucketScope(context.Background(), apiEndpoint, strings.TrimSpace(cred.AccessToken), organization, project, selectedBucket)
		if err != nil {
			return fmt.Errorf("failed resolving bucket mapping for organization=%q project=%q: %w", organization, project, err)
		}
	}
	resolvedBucket := strings.TrimSpace(scope.Bucket)
	resolvedStoragePrefix := strings.TrimSpace(scope.Prefix)
	if resolvedBucket == "" {
		return fmt.Errorf("no bucket mapping found for organization=%q project=%q", organization, project)
	}

	if err := persistGen3Remote(remoteName, organization, project, apiEndpoint, scope, func() error {
		return configure.Save(cred)
	}); err != nil {
		return err
	}
	logg.Debug(fmt.Sprintf("Remote added/updated: %s → %s (project: %s, bucket: %s, storage_prefix: %s)", remoteName, apiEndpoint, project, resolvedBucket, resolvedStoragePrefix))

	logg.Debug(fmt.Sprintf("Gen3 profile '%s' configured and token refreshed successfully", remoteName))
	return nil
}

func persistGen3Remote(remoteName, organization, project, endpoint string, scope config.ResolvedBucketScope, saveCredential func() error) error {
	remote := config.Remote(remoteName)
	remoteGen3 := config.RemoteSelect{
		Gen3: &config.Gen3Remote{
			Endpoint:      endpoint,
			ProjectID:     project,
			Organization:  organization,
			Bucket:        strings.TrimSpace(scope.Bucket),
			StoragePrefix: strings.TrimSpace(scope.Prefix),
		},
	}

	if _, err := config.UpdateRemote(remote, remoteGen3); err != nil {
		return fmt.Errorf("failed to update remote config: %w", err)
	}
	if err := saveCredential(); err != nil {
		return fmt.Errorf("failed to configure/update Gen3 profile: %w", err)
	}
	if err := config.ConfigureDRSRemote(remoteName, endpoint); err != nil {
		return err
	}
	return nil
}

func resolveGen3BucketScope(ctx context.Context, endpoint, token, organization, project, preferredBucket string) (config.ResolvedBucketScope, error) {
	if strings.TrimSpace(endpoint) == "" {
		return config.ResolvedBucketScope{}, fmt.Errorf("missing API endpoint for server bucket lookup")
	}
	if strings.TrimSpace(token) == "" {
		return config.ResolvedBucketScope{}, fmt.Errorf("missing access token for server bucket lookup")
	}

	client, err := syclient.New(endpoint,
		syclient.WithHTTPClient(http.DefaultClient),
		syclient.WithBearerToken(token),
	)
	if err != nil {
		return config.ResolvedBucketScope{}, fmt.Errorf("build bucket list client: %w", err)
	}
	logger.DebugHTTPClient(client.HTTPClient())
	return connection.ResolveBucketScope(ctx, client, organization, project, preferredBucket)
}
