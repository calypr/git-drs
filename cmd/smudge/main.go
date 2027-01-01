package smudge

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/terra"
	"github.com/calypr/git-drs/pkg/git"
	"github.com/calypr/git-drs/pkg/git/filter"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/lfs/pointer"
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/calypr/git-drs/pkg/transfer/download"
	"github.com/spf13/cobra"
)

// Cmd implements `git drs smudge`, which mirrors `git lfs smudge` behavior.
var Cmd = &cobra.Command{
	Use:   "smudge -- <path>",
	Short: "Smudge a file by converting an LFS pointer to file content (invoked by git)",
	Long: `By default, git drs smudge passes input through unchanged, even when
the local LFS cache contains the file. When hydration is enabled, it replaces
pointers with cached content or downloads missing files from the configured
DRS remote. Without a remote, uncached pointers pass through unchanged.

This command mirrors 'git lfs smudge' and is intended to be configured as the
git smudge filter:

  git config filter.drs.smudge 'git-drs smudge -- %f'`,
	Hidden: true,
	Args:   cobra.ExactArgs(1),
	RunE:   runSmudge,
}

func runSmudge(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	pathname := args[0]
	logger := logger.GetLogger()
	logger.Debug("smudge: starting", "pathname", pathname)
	objectsRoot, err := cache.ResolveObjectsRoot(ctx)
	if err != nil {
		return fmt.Errorf("smudge: resolve LFS objects root: %w", err)
	}

	downloadOnMiss := func(context.Context) (filter.SmudgeDownloadFunc, error) {
		cfg, err := drs.LoadConfig()
		if err != nil {
			return nil, fmt.Errorf("smudge: load config: %w", err)
		}

		remote, err := cfg.GetDefaultRemote()
		if err != nil {
			if errors.Is(err, drs.ErrNoDefaultRemote) {
				return nil, nil
			}
			return nil, fmt.Errorf("smudge: get default remote: %w", err)
		}

		return func(ctx context.Context, oid, cachePath string) error {
			drsCtx, err := drs.New(cfg, remote, logger)
			if err != nil {
				return fmt.Errorf("smudge: create DRS client: %w", err)
			}
			if drsCtx.RemoteType == drs.TerraServerType {
				terraResolver, err := terra.New(ctx, drsCtx.Endpoint, drsCtx.HubEndpoint)
				if err != nil {
					return fmt.Errorf("smudge: create Terra resolver: %w", err)
				}
				return download.TerraToCache(ctx, terraResolver, pointer.NormalizeDRSURI(oid), cachePath)
			}

			worktreeRoot, err := git.WorktreeRoot(ctx)
			if err != nil {
				return fmt.Errorf("smudge: resolve worktree root: %w", err)
			}
			options := download.NewOptions(cfg.Remotes[remote], objectsRoot, worktreeRoot)
			return download.ToCache(download.WithResumableDownload(ctx), drsCtx, options, oid, cachePath)
		}, nil
	}

	return filter.SmudgeCheckout(ctx, objectsRoot, pathname, os.Stdin, os.Stdout, logger, downloadOnMiss)
}
