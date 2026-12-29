package add

import (
	"fmt"
	"strings"

	"github.com/calypr/git-drs/pkg/drs"
)

func persistLocalRemote(remoteName, url, organization, project string, scope drs.ResolvedBucketScope) (*drs.Config, error) {
	remoteSelect := drs.RemoteSelect{
		Local: &drs.LocalRemote{
			BaseURL:       url,
			ProjectID:     project,
			Bucket:        strings.TrimSpace(scope.Bucket),
			Organization:  organization,
			StoragePrefix: strings.TrimSpace(scope.Prefix),
		},
	}

	newConfig, err := drs.UpdateRemote(drs.Remote(remoteName), remoteSelect)
	if err != nil {
		return nil, err
	}
	if err := drs.ConfigureDRSRemote(remoteName, url); err != nil {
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
	if err := drs.SetRemoteBasicAuth(remoteName, username, password); err != nil {
		return fmt.Errorf("failed to configure local basic auth for remote %q: %w", remoteName, err)
	}
	return nil
}
