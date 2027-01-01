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
	"sync"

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
	gitCommonDir, lfsRoot, err := cache.GetGitRootDirectories(ctx)
	if err != nil {
		return fmt.Errorf("filter: resolve LFS root: %w", err)
	}
	logger.Debug("Resolved LFS root directory", "lfsRoot", lfsRoot)
	objectsRoot := filepath.Join(lfsRoot, "objects")
	drsObjectsRoot := filepath.Join(gitCommonDir, "drs", "lfs", "objects")
	clean, err := filter.NewCleanHandler(ctx, lfsRoot, drsObjectsRoot, logger)
	if err != nil {
		return err
	}
	f := filter.NewGitFilter(os.Stdin, os.Stdout, logger).
		OnSmudge(makeSmudgeHandlerWithRoot(objectsRoot, logger, func(ctx context.Context) (filter.SmudgeDownloadFunc, error) {
			return loadSmudgeDownload(ctx, objectsRoot, logger)
		})).
		OnClean(clean)

	return f.Run(ctx)
}

func loadSmudgeDownload(ctx context.Context, objectsRoot string, log *slog.Logger) (filter.SmudgeDownloadFunc, error) {
	cfg, err := drs.LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("filter: load config: %w", err)
	}

	remote, err := cfg.GetDefaultRemote()
	if err != nil {
		log.Info("filter: no default remote", "error", err)
		return nil, nil
	}
	connect := sync.OnceValues(func() (filter.SmudgeDownloadFunc, error) {
		return connectSmudgeDownload(ctx, cfg, remote, objectsRoot, log)
	})
	return func(ctx context.Context, oid, cachePath string) error {
		download, err := connect()
		if err != nil {
			return err
		}
		return download(ctx, oid, cachePath)
	}, nil
}

func connectSmudgeDownload(ctx context.Context, cfg *drs.Config, remote drs.Remote, objectsRoot string, log *slog.Logger) (filter.SmudgeDownloadFunc, error) {
	connection, err := drs.New(cfg, remote, log)
	if err != nil {
		log.Info("filter: DRS remote unavailable", "error", err)
		return nil, filter.ErrSmudgeDownloadUnavailable
	}
	var resolver terra.Resolver
	if connection.RemoteType == drs.TerraServerType {
		resolver, err = terra.New(ctx, connection.Endpoint, connection.HubEndpoint)
		if err != nil {
			return nil, fmt.Errorf("filter: create Terra resolver: %w", err)
		}
	}
	root, err := git.WorktreeRoot(ctx)
	if err != nil {
		return nil, fmt.Errorf("filter: resolve worktree root: %w", err)
	}
	return smudgeDownload(connection, resolver, download.NewOptions(cfg.Remotes[remote], objectsRoot, root)), nil
}

func smudgeDownload(connection *drs.Connection, resolver terra.Resolver, options download.Options) filter.SmudgeDownloadFunc {
	return func(ctx context.Context, oid, cachePath string) error {
		if resolver != nil {
			return download.TerraToCache(ctx, resolver, pointer.NormalizeDRSURI(oid), cachePath)
		}
		return download.ToCache(download.WithResumableDownload(ctx), connection, options, oid, cachePath)
	}
}

func makeSmudgeHandlerWithRoot(objectsRoot string, log *slog.Logger, load filter.SmudgeDownloadLoader) filter.SmudgeFunc {
	var once sync.Once
	var remoteDownload filter.SmudgeDownloadFunc
	var remoteErr error
	downloadOnMiss := func(ctx context.Context) (filter.SmudgeDownloadFunc, error) {
		once.Do(func() {
			remoteDownload, remoteErr = load(ctx)
		})
		return remoteDownload, remoteErr
	}
	return func(ctx context.Context, req filter.FilterRequest, ptr io.Reader, dst io.Writer) error {
		log.Debug("smudge handler invoked", "pathname", req.Pathname)
		return filter.SmudgeCheckout(ctx, objectsRoot, req.Pathname, ptr, dst, log, downloadOnMiss)
	}
}
