// Package filter implements the git long-running filter-process protocol v2
// (https://git-scm.com/docs/gitattributes#_long_running_filter_process) for
// git-drs. It is configured as the filter.drs.process handler and intercepts
// smudge (checkout) and clean (stage) operations, wiring them directly to the
// DRS transfer stack without spawning a separate transfer agent.
//
// The command is hidden and invoked automatically by git when
//
//	filter.drs.process = git-drs filter
//
// is set in the repository config (written by `git drs init`).
package filter

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/terra"
	"github.com/calypr/git-drs/pkg/git"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	"github.com/calypr/git-drs/pkg/lfs/pointer"

	"github.com/calypr/git-drs/pkg/git/filter"

	"github.com/calypr/git-drs/pkg/logger"
	"github.com/calypr/git-drs/pkg/transfer/download"
	"github.com/spf13/cobra"
)

// Cmd is the hidden cobra command registered in cmd/root.go.
var Cmd = &cobra.Command{
	Use:     "filter",
	Aliases: []string{"filter-process"},
	Short:   "Run git-drs as a git long-running filter process (invoked by git)",
	Hidden:  true,
	Args:    cobra.NoArgs,
	RunE:    runFilter,
}

func runFilter(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	logger := logger.GetLogger()
	logger.Debug("Starting filter")
	cfg, err := drs.LoadConfig()
	if err != nil {
		logger.Debug(fmt.Sprintf("We should probably fix this: %v", err))
		return fmt.Errorf("filter: load config: %w", err)
	}

	var drsCtx *drs.Connection
	var options download.Options
	var terraResolver terra.Resolver

	remote, err := cfg.GetDefaultRemote()
	if err != nil {
		logger.Info("filter: no default remote", "err", err)
	} else {
		drsCtx, err = drs.New(cfg, remote, logger)
		if err != nil {
			logger.Info("DRS server not configured or unreachable", "err", err)
		} else if drsCtx.RemoteType == drs.TerraServerType && !filter.ShouldSkipSmudge() {
			terraResolver, err = terra.New(ctx, drsCtx.Endpoint, drsCtx.HubEndpoint)
			if err != nil {
				return fmt.Errorf("filter: create Terra resolver: %w", err)
			}
		}
	}

	gitCommonDir, lfsRoot, err := cache.GetGitRootDirectories(ctx)
	if err != nil {
		return fmt.Errorf("filter: resolve LFS root: %w", err)
	}
	logger.Debug("Resolved LFS root directory", "lfsRoot", lfsRoot)
	objectsRoot := filepath.Join(lfsRoot, "objects")
	drsObjectsRoot := filepath.Join(gitCommonDir, "drs", "lfs", "objects")
	if drsCtx != nil {
		worktreeRoot, err := git.WorktreeRoot(ctx)
		if err != nil {
			return fmt.Errorf("filter: resolve worktree root: %w", err)
		}
		options = download.NewOptions(cfg.Remotes[remote], objectsRoot, worktreeRoot)
	}
	clean, err := filter.NewCleanHandler(ctx, lfsRoot, drsObjectsRoot, logger)
	if err != nil {
		return err
	}
	f := filter.NewGitFilter(os.Stdin, os.Stdout, logger).
		OnSmudge(makeSmudgeHandlerWithRoot(drsCtx, terraResolver, objectsRoot, logger, options)).
		OnClean(clean)

	return f.Run(ctx)
}

// --------------------------------------------------------------------------
// Smudge handler — checkout: LFS pointer → real file content
// --------------------------------------------------------------------------

func makeSmudgeHandlerWithRoot(drsCtx *drs.Connection, terraResolver terra.Resolver, objectsRoot string, logger *slog.Logger, options download.Options) filter.SmudgeFunc {
	return func(ctx context.Context, req filter.FilterRequest, ptr io.Reader, dst io.Writer) error {
		logger.Debug("smudge handler invoked", "pathname", req.Pathname)
		var downloadFn filter.SmudgeDownloadFunc
		if drsCtx != nil && !filter.ShouldSkipSmudge() {
			downloadFn = func(callCtx context.Context, oid, cachePath string) error {
				if terraResolver != nil {
					return download.TerraToCache(callCtx, terraResolver, pointer.NormalizeDRSURI(oid), cachePath)
				}
				return download.ToCache(download.WithResumableDownload(callCtx), drsCtx, options, oid, cachePath)
			}
		}
		return filter.SmudgeContentWithObjectsRoot(ctx, objectsRoot, req.Pathname, ptr, dst, logger, downloadFn)
	}
}
