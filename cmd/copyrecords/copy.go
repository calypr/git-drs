package copyrecords

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/calypr/git-drs/pkg/drs/config"
	"github.com/calypr/git-drs/pkg/drs/connection"
	"github.com/calypr/git-drs/pkg/drs/reconcile"
	gitpaths "github.com/calypr/git-drs/pkg/gitrepo/paths"
)

type options struct {
	reconcile.Options
	IncludePaths []string
}

var (
	loadCopyConfig  = config.LoadConfig
	newCopyRuntime  = connection.New
	copyFromObjects = reconcile.CopyFromObjects
	copyFromRemote  = reconcile.CopyFromRemote
)

func copyRecords(ctx context.Context, logger *slog.Logger, sourceRemote, targetRemote, scopeArg string, options options) error {
	cfg, err := loadCopyConfig()
	if err != nil {
		return fmt.Errorf("error loading config: %w", err)
	}
	if strings.TrimSpace(targetRemote) == "" {
		return fmt.Errorf("target remote is required")
	}
	org, project, err := config.ParseScope(scopeArg)
	if err != nil {
		return err
	}
	sourceLocal := isLocalSentinel(cfg, sourceRemote)
	targetLocal := isLocalSentinel(cfg, targetRemote)
	if sourceLocal && targetLocal {
		return fmt.Errorf("source and target cannot both be local")
	}
	targetName := config.Remote(strings.TrimSpace(targetRemote))
	var target reconcile.Target
	if targetLocal {
		root, err := gitpaths.ResolveDRSObjectsDir(ctx)
		if err != nil {
			return fmt.Errorf("resolve local DRS objects: %w", err)
		}
		target = reconcile.LocalTarget(root)
	} else {
		remote, err := newCopyRuntime(cfg, targetName, logger)
		if err != nil {
			return fmt.Errorf("error creating target client: %w", err)
		}
		if remote.Client == nil {
			return fmt.Errorf("target remote %q has no Syfon client", targetName)
		}
		target = reconcile.RemoteTarget(remote.Client.InternalAPI())
	}

	var sourceLabel string
	var stats reconcile.Stats
	if sourceLocal {
		objects, loadErr := loadLocalSource(ctx, options.IncludePaths)
		if loadErr != nil {
			return loadErr
		}
		sourceLabel = "local"
		stats, err = copyFromObjects(ctx, logger, objects, target, org, project, options.Options)
	} else {
		var includedSHA256 map[string]struct{}
		if len(options.IncludePaths) > 0 {
			var err error
			includedSHA256, err = includedLocalSHA256(options.IncludePaths)
			if err != nil {
				return err
			}
		}
		sourceName, resolveErr := cfg.GetRemoteOrDefault(sourceRemote)
		if resolveErr != nil {
			return fmt.Errorf("error resolving source remote: %w", resolveErr)
		}
		if !targetLocal && sourceName == targetName {
			return fmt.Errorf("source and target remotes must be different")
		}
		if cfg.GetRemote(sourceName) == nil {
			return fmt.Errorf("source remote %q not found. Available remotes: %s. Run `git drs remote list` in this repository to inspect configured git-drs remotes", sourceName, configuredRemoteList(cfg))
		}
		source, openErr := newCopyRuntime(cfg, sourceName, logger)
		if openErr != nil {
			return fmt.Errorf("error creating source client: %w", openErr)
		}
		if source.Client == nil {
			return fmt.Errorf("source remote %q has no Syfon client", sourceName)
		}
		stats, err = copyFromRemote(ctx, logger, source.Client.InternalAPI(), target, org, project, options.Options, includedSHA256)
		sourceLabel = string(sourceName)
	}
	if err != nil {
		return err
	}
	logger.Info("copy-records complete",
		"source_remote", sourceLabel, "target_remote", targetName,
		"organization", org, "project", project,
		"source_seen", stats.SourceSeen, "created", stats.Created,
		"updated", stats.Updated, "unchanged", stats.Unchanged, "written", stats.Written,
	)
	return nil
}

func isLocalSentinel(cfg *config.Config, remote string) bool {
	remote = strings.TrimSpace(remote)
	if strings.EqualFold(remote, "@local") {
		return true
	}
	if !strings.EqualFold(remote, "local") {
		return false
	}
	if cfg == nil {
		return true
	}
	_, configured := cfg.Remotes[config.Remote(remote)]
	return !configured
}

func configuredRemoteList(cfg *config.Config) string {
	if cfg == nil || len(cfg.Remotes) == 0 {
		return "<none>"
	}
	names := make([]string, 0, len(cfg.Remotes))
	for name := range cfg.Remotes {
		names = append(names, string(name))
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}
