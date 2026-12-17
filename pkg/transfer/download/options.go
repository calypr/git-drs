package download

import (
	"context"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/lookup"
	"github.com/calypr/git-drs/pkg/drs/terra"
)

// Options describes access policy and local cache paths for one download operation.
type Options struct {
	HTTPConcurrency          int
	AccessMethodPolicy       string
	CommandAccessMethod      string
	GlobusDefaultDestination string
	GlobusCollections        map[string]string
	GlobusDestinationPaths   map[string]string
	AllowedGlobusSources     []string
	LFSObjectsRoot           string
	RepositoryRoot           string
	contentResolver          *lookup.ContentResolver
}

// NewOptions combines saved download policy and the current checkout paths.
func NewOptions(remote drs.RemoteSelect, objectsRoot, repositoryRoot string) Options {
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

// WithContentResolver reuses the same lookup discovery and snapshot across batches.
func (o Options) WithContentResolver(ctx context.Context, remote *drs.Connection, resolver terra.Resolver) Options {
	o.contentResolver = lookup.NewContentResolver(ctx, remote, resolver)
	return o
}

func (o Options) lookupContent(ctx context.Context, remote *drs.Connection, resolver terra.Resolver) *lookup.ContentResolver {
	if o.contentResolver != nil {
		return o.contentResolver
	}
	return lookup.NewContentResolver(ctx, remote, resolver)
}
