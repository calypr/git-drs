package download

import "github.com/calypr/git-drs/pkg/drs/config"

// Options describes access policy and local cache paths for one download operation.
type Options struct {
	AccessMethodPolicy       string
	CommandAccessMethod      string
	GlobusDefaultDestination string
	GlobusCollections        map[string]string
	GlobusDestinationPaths   map[string]string
	AllowedGlobusSources     []string
	LFSObjectsRoot           string
	RepositoryRoot           string
}

// NewOptions combines saved download policy and the current checkout paths.
func NewOptions(remote config.RemoteSelect, objectsRoot, repositoryRoot string) Options {
	return Options{
		AccessMethodPolicy:       remote.AccessMethod,
		GlobusDefaultDestination: remote.GlobusDefaultDestination,
		GlobusCollections:        remote.GlobusCollections,
		GlobusDestinationPaths:   remote.GlobusDestinationPaths,
		AllowedGlobusSources:     remote.AllowedGlobusSources,
		LFSObjectsRoot:           objectsRoot,
		RepositoryRoot:           repositoryRoot,
	}
}
