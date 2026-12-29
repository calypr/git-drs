package push

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/calypr/git-drs/pkg/drs/config"
	"github.com/calypr/git-drs/pkg/drs/connection"
	gitcache "github.com/calypr/git-drs/pkg/gitrepo/cache"
	gitconfig "github.com/calypr/git-drs/pkg/gitrepo/config"
	gitinventory "github.com/calypr/git-drs/pkg/gitrepo/inventory"
	gitpaths "github.com/calypr/git-drs/pkg/gitrepo/paths"

	"github.com/calypr/git-drs/pkg/logger"
	transferprogress "github.com/calypr/git-drs/pkg/transfer/progress"
	"github.com/calypr/git-drs/pkg/transfer/upload"
	"github.com/calypr/syfon/client/signedurl"
	"github.com/spf13/cobra"
)

var pushWithHooks bool
var pushForceUpload bool

var runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

var gitPushURLPattern = regexp.MustCompile(`(?i)(?:https?|ssh|git)://[^\s'"<>]+`)
var gitPushAuthHeaderPattern = regexp.MustCompile(`(?i)((?:proxy-)?authorization\s*:\s*(?:basic|bearer)\s+)[^\s,;]+`)

var Cmd = &cobra.Command{
	Use:   "push [remote-name]",
	Short: "Upload/register DRS objects and push Git refs",
	Long:  "Performs git-drs managed upload/register flow (multipart for large files) and then runs git push.",
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) > 1 {
			cmd.SilenceUsage = false
			if log := logger.RepositoryLogger(logger.GetLogger()); log != nil {
				log.Error("invalid push arguments", "stage", "validate arguments", "received", len(args), "maximum", 1)
			}
			return fmt.Errorf("error: accepts at most 1 argument (remote name), received %d\n\nUsage: %s\n\nSee 'git drs push --help' for more details", len(args), cmd.UseLine())
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) (retErr error) {
		myLogger := logger.GetLogger()
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		log := logger.RepositoryLogger(myLogger)
		start := time.Now()
		stage := "load configuration"
		log.InfoContext(ctx, "DRS push started", "force_upload", pushForceUpload)
		defer func() {
			if retErr != nil {
				log.ErrorContext(ctx, "DRS push failed", "stage", stage, "elapsed", time.Since(start), "error", redactGitPushOutput(retErr.Error()))
			}
		}()
		cfg, err := config.LoadConfig()
		if err != nil {
			return err
		}

		stage = "resolve remote"
		var remote config.Remote
		if len(args) > 0 {
			remote = config.Remote(args[0])
		} else {
			remote, err = cfg.GetDefaultRemote()
			if err != nil {
				myLogger.Debug(fmt.Sprintf("Error getting default remote: %v", err))
				return err
			}
		}
		log = log.With("remote", remote)
		stage = "initialize remote client"
		drsClient, err := connection.New(cfg, remote, myLogger)
		if err != nil {
			return err
		}
		if drsClient.IsReadOnly() || !drsClient.CanUpload() || !drsClient.CanRegister() {
			return fmt.Errorf(
				"remote %q is read-only: git drs push cannot upload files to Terra or register DRS objects\n"+
					"no files were uploaded, and you do not need to back out a commit that references existing Terra data\n"+
					"to publish the commit and its DRS references, use ordinary git push to a Git remote; this pushes only Git metadata and does not upload files to Terra",
				remote,
			)
		}

		log = log.With("organization", drsClient.Organization, "project", drsClient.ProjectId, "bucket", drsClient.BucketName)
		stage = "resolve Git refs"
		state, err := resolveSyncRefState(ctx, string(remote), drsClient)
		if err != nil {
			return fmt.Errorf("failed to resolve pushed refs: %w", err)
		}
		exclusions := []string{}
		if state.AckOID != "" && !pushForceUpload {
			exclusions = append(exclusions, state.AckOID)
		}
		log = log.With("ref", state.RemoteRef, "commit", state.TargetOID)
		stage = "scan Git pointers"
		log.InfoContext(ctx, "scanning Git pointers", "previous_sync_commit", state.AckOID)
		lfsFiles, err := gitinventory.PointerInventoryForObjects(ctx, []string{state.TargetOID}, exclusions)
		if err != nil {
			return fmt.Errorf("failed to discover LFS files to push: %w", err)
		}
		if state.AckOID != "" && !pushForceUpload {
			if err := gitinventory.AddReachablePlaceholders(ctx, state.TargetOID, lfsFiles); err != nil {
				return fmt.Errorf("failed to discover placeholder files to push: %w", err)
			}
		}
		uniqueOIDs := countUniqueOIDs(lfsFiles)
		if state.AckOID == "" {
			fmt.Fprintf(os.Stdout, "DRS: no synchronization baseline for %s; bootstrapping full Git history and checking %d unique object(s)\n", state.RemoteRef, uniqueOIDs)
			fmt.Fprintln(os.Stdout, "DRS: this full Git history scan and bulk existence check is normally needed once per branch; it repeats only when the remote synchronization ref is missing or behind")
		} else {
			fmt.Fprintf(os.Stdout, "DRS: checking %d new reachable pointer(s) (%d unique object(s)) since synchronization %s\n", len(lfsFiles), uniqueOIDs, state.AckOID[:12])
		}
		progress := transferprogress.NewUpload(os.Stderr)
		stage = "synchronize DRS objects"
		log.InfoContext(ctx, "synchronizing DRS objects", "pointers", len(lfsFiles), "objects", uniqueOIDs)
		ctx = logger.WithHTTPLogger(ctx, log)
		var options upload.Options
		if len(lfsFiles) > 0 {
			options, err = pushUploadOptions(ctx, drsClient.RemoteType, pushForceUpload)
			if err != nil {
				return err
			}
		}
		if err := upload.Sync(ctx, drsClient, lfsFiles, options, pushReporter{progress}); err != nil {
			if finishErr := progress.Finish(); finishErr != nil {
				return fmt.Errorf("failed batch register/upload workflow: %w (progress finalize error: %v)", err, finishErr)
			}
			return fmt.Errorf("failed batch register/upload workflow: %w", err)
		}
		stage = "finalize upload progress"
		if err := progress.Finish(); err != nil {
			return fmt.Errorf("finalize upload progress: %w", err)
		}
		switch {
		case len(lfsFiles) == 0:
			fmt.Fprintln(os.Stdout, "DRS: no reachable LFS objects require synchronization")
		case !progress.HadUploads():
			fmt.Fprintln(os.Stdout, "DRS: no payload uploads required")
		}

		stage = "publish Git refs"
		log.InfoContext(ctx, "publishing Git refs", "had_uploads", progress.HadUploads())
		if err := publishSyncRefs(ctx, string(remote), state, pushWithHooks); err != nil {
			return err
		}
		fmt.Fprintf(os.Stdout, "DRS: synchronized %s at %s\n", state.RemoteRef, state.TargetOID)
		log.InfoContext(ctx, "DRS push completed", "elapsed", time.Since(start))
		return nil
	},
}

func pushRefspec(state syncRefState) string {
	return strings.TrimSpace(state.TargetOID) + ":" + state.RemoteRef
}

type pushReporter struct {
	*transferprogress.UploadProgressRenderer
}

func (pushReporter) OnStatus(message string) {
	fmt.Fprintln(os.Stdout, message)
}

func pushUploadOptions(ctx context.Context, kind config.RemoteType, forceUpload bool) (upload.Options, error) {
	gitCommonDir, lfsRoot, err := gitcache.GetGitRootDirectories(ctx)
	if err != nil {
		return upload.Options{}, fmt.Errorf("resolve Git object roots: %w", err)
	}
	worktreeRoot, err := gitpaths.WorktreeRoot(ctx)
	if err != nil {
		return upload.Options{}, fmt.Errorf("resolve upload worktree root: %w", err)
	}
	concurrency := 1
	if kind == config.Gen3ServerType {
		concurrency = max(1, int(gitconfig.Int("lfs.concurrenttransfers", 4)))
	}
	return upload.Options{
		ObjectsRoot:    filepath.Join(lfsRoot, "objects"),
		DRSObjectsRoot: (gitpaths.RepositoryPaths{CommonDir: gitCommonDir}).DRSObjectsDir(),
		WorktreeRoot:   worktreeRoot,
		Tuning: upload.Tuning{
			ForceUpload:        forceUpload,
			MultiPartThreshold: gitconfig.Int("drs.multipart-threshold", config.DefaultMultipartThresholdMiB) * 1024 * 1024,
			UploadConcurrency:  concurrency,
		},
	}, nil
}

func init() {
	Cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if log := logger.RepositoryLogger(logger.GetLogger()); log != nil {
			log.Error("invalid push flag", "stage", "parse flags", "cause", redactGitPushOutput(err.Error()))
		}
		return err
	})
	Cmd.Flags().BoolVar(&pushWithHooks, "with-hooks", false, "Run git push with local hooks enabled")
	Cmd.Flags().BoolVar(&pushForceUpload, "force-upload", false, "Upload payload bytes even when a matching downloadable object already exists remotely")
}

func redactGitPushOutput(output string) string {
	output = gitPushAuthHeaderPattern.ReplaceAllString(output, "${1}[REDACTED]")
	return gitPushURLPattern.ReplaceAllStringFunc(output, signedurl.Redact)
}

func countUniqueOIDs(files map[string]gitinventory.LfsFileInfo) int {
	seen := make(map[string]struct{}, len(files))
	for _, info := range files {
		oid := strings.ToLower(strings.TrimSpace(info.Oid))
		if oid == "" {
			continue
		}
		seen[oid] = struct{}{}
	}
	return len(seen)
}

func gitOutput(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}
