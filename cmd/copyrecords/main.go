package copyrecords

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/calypr/git-drs/pkg/drslog"
	"github.com/calypr/git-drs/pkg/gitrepo/lfs"
	remoteruntime "github.com/calypr/git-drs/pkg/remote"
	"github.com/calypr/git-drs/pkg/remote/config"
	internalapi "github.com/calypr/syfon/apigen/internalapi"
	"github.com/spf13/cobra"
)

var (
	batchSize         int
	overwriteName     bool
	overwriteExisting bool
	includePaths      []string
)

var (
	loadCopyConfig = config.LoadConfig
	newCopyRuntime = func(cfg *config.Config, remote config.Remote, logger *slog.Logger) (*remoteruntime.GitContext, error) {
		return remoteruntime.New(cfg, remote, logger)
	}
	newCopyIndexAPI = func(client *internalapi.ClientWithResponses) indexAPI {
		return newRawIndexAPI(client)
	}
	loadLocalSource = func(ctx context.Context, org, project string) ([]copyRecord, error) {
		objectsRoot, err := lfs.ResolveObjectsRoot(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolve LFS objects root: %w", err)
		}
		return loadLocalSourceRecordsIncludingWithObjectsRoot(org, project, nil, objectsRoot)
	}
	loadFilteredLocalSource = func(ctx context.Context, org, project string, paths []string) ([]copyRecord, error) {
		objectsRoot, err := lfs.ResolveObjectsRoot(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolve LFS objects root: %w", err)
		}
		return loadLocalSourceRecordsIncludingWithObjectsRoot(org, project, paths, objectsRoot)
	}
	loadIncludedLocalSHA256 = func(paths []string) (map[string]struct{}, error) {
		return includedLocalSHA256(paths)
	}
	newLocalTargetAPI = func() indexAPI {
		return localIndexAPI{}
	}
)

var Cmd = &cobra.Command{
	Use:   "copy-records [source-remote] <target-remote> <organization/project>",
	Short: "Copy Syfon records between remotes for one organization/project scope",
	Long:  "Read source records from either a source remote or the current repo's local DRS metadata and bulk load them into a target Syfon instance or the current repo's local DRS metadata. Existing records merge controlled_access and access_methods by default; --overwrite-existing replaces target metadata with source metadata. Use `git drs copy-records local <target-remote> <organization/project>` to copy local repo records, or `git drs copy-records <source-remote> local <organization/project>` to copy remote records into local repo metadata.",
	Args:  cobra.RangeArgs(2, 3),
	RunE: func(cmd *cobra.Command, args []string) error {
		logger := drslog.GetLogger()
		cfg, err := loadCopyConfig()
		if err != nil {
			return fmt.Errorf("error loading config: %w", err)
		}

		sourceRemote := ""
		targetRemote := ""
		scopeArg := ""
		if len(args) == 2 {
			targetRemote = args[0]
			scopeArg = args[1]
		} else {
			sourceRemote = args[0]
			targetRemote = args[1]
			scopeArg = args[2]
		}

		if strings.TrimSpace(targetRemote) == "" {
			return fmt.Errorf("target remote is required")
		}
		targetIsLocal := isLocalSentinel(cfg, targetRemote)
		dstRemoteName := config.Remote(strings.TrimSpace(targetRemote))

		org, proj, err := parseScopeArg(scopeArg)
		if err != nil {
			return err
		}

		var dstAPI indexAPI
		if targetIsLocal {
			dstAPI = newLocalTargetAPI()
		} else {
			dstCtx, err := newCopyRuntime(cfg, dstRemoteName, logger)
			if err != nil {
				return fmt.Errorf("error creating target client: %w", err)
			}
			dstAPI = newCopyIndexAPI(dstCtx.Client.InternalAPI())
		}

		var (
			sourceRecords []copyRecord
			sourceLabel   string
		)
		if isLocalSentinel(cfg, sourceRemote) {
			if targetIsLocal {
				return fmt.Errorf("source and target cannot both be local")
			}
			if len(includePaths) == 0 {
				sourceRecords, err = loadLocalSource(cmd.Context(), org, proj)
			} else {
				sourceRecords, err = loadFilteredLocalSource(cmd.Context(), org, proj, includePaths)
			}
			if err != nil {
				return err
			}
			sourceLabel = "local"
		} else {
			var includedSHA256 map[string]struct{}
			if len(includePaths) > 0 {
				includedSHA256, err = loadIncludedLocalSHA256(includePaths)
				if err != nil {
					return err
				}
			}
			srcRemoteName, err := cfg.GetRemoteOrDefault(sourceRemote)
			if err != nil {
				return fmt.Errorf("error resolving source remote: %w", err)
			}
			if !targetIsLocal && srcRemoteName == dstRemoteName {
				return fmt.Errorf("source and target remotes must be different")
			}
			srcCfg := cfg.GetRemote(srcRemoteName)
			if srcCfg == nil {
				return fmt.Errorf("source remote %q not found. Available remotes: %s. Run `git drs remote list` in this repository to inspect configured git-drs remotes", srcRemoteName, configuredRemoteList(cfg))
			}
			srcCtx, err := newCopyRuntime(cfg, srcRemoteName, logger)
			if err != nil {
				return fmt.Errorf("error creating source client: %w", err)
			}
			stats, err := copyProjectRecordsFromSourceIndexWithFilter(
				cmd.Context(),
				logger,
				newCopyIndexAPI(srcCtx.Client.InternalAPI()),
				dstAPI,
				org,
				proj,
				batchSize,
				overwriteName,
				overwriteExisting,
				includedSHA256,
			)
			if err != nil {
				return err
			}
			sourceLabel = string(srcRemoteName)
			logger.Info("copy-records complete",
				"source_remote", sourceLabel,
				"target_remote", dstRemoteName,
				"organization", org,
				"project", proj,
				"source_seen", stats.SourceSeen,
				"created", stats.Created,
				"updated", stats.Updated,
				"unchanged", stats.Unchanged,
				"written", stats.Written,
			)
			return nil
		}

		stats, err := copyProjectRecordsWithOptions(
			cmd.Context(),
			logger,
			sourceRecords,
			dstAPI,
			org,
			proj,
			batchSize,
			overwriteName,
			overwriteExisting,
		)
		if err != nil {
			return err
		}
		logger.Info("copy-records complete",
			"source_remote", sourceLabel,
			"target_remote", dstRemoteName,
			"organization", org,
			"project", proj,
			"source_seen", stats.SourceSeen,
			"created", stats.Created,
			"updated", stats.Updated,
			"unchanged", stats.Unchanged,
			"written", stats.Written,
		)
		return nil
	},
}

func init() {
	Cmd.Flags().IntVar(&batchSize, "batch-size", defaultCopyBatchSize, "records per source page and target bulk write")
	Cmd.Flags().BoolVar(&overwriteName, "overwrite-name", false, "for existing target records, replace target name with the source value")
	Cmd.Flags().BoolVar(&overwriteExisting, "overwrite-existing", false, "replace existing target records with source metadata (requires a Syfon target supporting bulk overwrite)")
	Cmd.Flags().StringSliceVar(&includePaths, "include-path", nil, "copy only records matching this file or directory path (repeatable)")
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
