package add

import (
	"fmt"
	"strings"

	"github.com/calypr/git-drs/pkg/gitrepo"
	"github.com/calypr/git-drs/pkg/remote/config"
)

func persistLocalRemote(remoteName, url, organization, project string, scope gitrepo.ResolvedBucketScope) (*config.Config, error) {
	remoteSelect := config.RemoteSelect{
		Local: &config.LocalRemote{
			BaseURL:       url,
			ProjectID:     project,
			Bucket:        strings.TrimSpace(scope.Bucket),
			Organization:  organization,
			StoragePrefix: strings.TrimSpace(scope.Prefix),
		},
	}

	newConfig, err := config.UpdateRemote(config.Remote(remoteName), remoteSelect)
	if err != nil {
		return nil, err
	}
	if err := gitrepo.ConfigureDRSRemote(remoteName, url); err != nil {
		return nil, err
	}
	return newConfig, nil
}

func configureLocalBasicAuth(remoteName, username, password string) error {
	username = strings.TrimSpace(username)
	password = strings.TrimSpace(password)
	if username == "" && password == "" {
		return nil
	}
	if username == "" || password == "" {
		return fmt.Errorf("both --username and --password are required when configuring local basic auth")
	}
	if err := gitrepo.SetRemoteBasicAuth(remoteName, username, password); err != nil {
		return fmt.Errorf("failed to configure local basic auth for remote %q: %w", remoteName, err)
	}
	return nil
}
