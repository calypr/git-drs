package download

import (
	"context"
	"fmt"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/terra"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
	"github.com/calypr/git-drs/pkg/logger"
)

// PointerToCache resolves content digests without sending placeholders or explicit DRS URIs through a lookup table.
func PointerToCache(ctx context.Context, remote *drs.Connection, options Options, resolver terra.Resolver, oid, cachePath string, placeholder bool) error {
	contentResolver := options.lookupContent(ctx, remote, resolver)
	if resolver != nil {
		if placeholder {
			return fmt.Errorf("Terra cannot resolve placeholder pointers")
		}
		if pointer.IsDRSURI(oid) {
			return TerraToCache(ctx, resolver, pointer.NormalizeDRSURI(oid), cachePath)
		}
	} else {
		ctx = WithResumableDownload(ctx)
		if placeholder || pointer.IsDRSURI(oid) || !contentResolver.Enabled() {
			return ToCache(ctx, remote, options, oid, cachePath)
		}
	}
	matches, itemErrors, err := contentResolver.ResolveEach(ctx, []string{oid})
	if err != nil {
		return err
	}
	if err := itemErrors[oid]; err != nil {
		return err
	}
	match := matches[oid]
	if resolver != nil {
		return terraToCache(ctx, resolver, match.Terra.DRSURI, cachePath, match.Terra)
	}
	if match.Local {
		ctx = logger.WithoutHTTPDebug(ctx)
	}
	access, err := planResolvedAccess(ctx, remote, options, match.Object)
	if err != nil {
		return err
	}
	return resolvedToCache(ctx, remote, options, oid, cachePath, &match.Object, access)
}
