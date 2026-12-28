package push

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/calypr/git-drs/internal/config"
	"github.com/calypr/git-drs/internal/drslog"
	"github.com/calypr/git-drs/internal/lfs"
	"github.com/calypr/git-drs/internal/remoteruntime"
	internaltransfer "github.com/calypr/git-drs/internal/transfer"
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

var gitOutputFn = gitOutput
var getReachablePointerFilesForRefFn = lfs.GetReachablePointerFilesForRef

var Cmd = &cobra.Command{
	Use:   "push [remote-name]",
	Short: "Upload/register DRS objects and push Git refs",
	Long:  "Performs git-drs managed upload/register flow (multipart for large files) and then runs git push.",
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) > 1 {
			cmd.SilenceUsage = false
			if log := drslog.RepositoryLogger(drslog.GetLogger()); log != nil {
				log.Error("invalid push arguments", "stage", "validate arguments", "received", len(args), "maximum", 1)
			}
			return fmt.Errorf("error: accepts at most 1 argument (remote name), received %d\n\nUsage: %s\n\nSee 'git drs push --help' for more details", len(args), cmd.UseLine())
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) (retErr error) {
		myLogger := drslog.GetLogger()
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		log := drslog.RepositoryLogger(myLogger)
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
		drsClient, err := remoteruntime.New(cfg, remote, myLogger)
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
		drsClient.ForceUpload = pushForceUpload
		stage = "resolve Git refs"
		state, err := resolveSyncRefState(ctx, string(remote))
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
		lfsFiles, err := lfs.PointerInventoryForObjects(ctx, []string{state.TargetOID}, exclusions)
		if err != nil {
			return fmt.Errorf("failed to discover LFS files to push: %w", err)
		}
		if state.AckOID != "" && !pushForceUpload {
			currentFiles, err := getReachablePointerFilesForRefFn(state.TargetOID, myLogger)
			if err != nil {
				return fmt.Errorf("failed to discover placeholder files to push: %w", err)
			}
			includeReachablePlaceholders(lfsFiles, currentFiles)
		}
		uniqueOIDs := countUniqueOIDs(lfsFiles)
		if state.AckOID == "" {
			fmt.Fprintf(os.Stdout, "DRS: no synchronization baseline for %s; bootstrapping full Git history and checking %d unique object(s)\n", state.RemoteRef, uniqueOIDs)
			fmt.Fprintln(os.Stdout, "DRS: this full Git history scan and bulk existence check is normally needed once per branch; it repeats only when the remote synchronization ref is missing or behind")
		} else {
			fmt.Fprintf(os.Stdout, "DRS: checking %d new reachable pointer(s) (%d unique object(s)) since synchronization %s\n", len(lfsFiles), uniqueOIDs, state.AckOID[:12])
		}
		progress := internaltransfer.NewUploadProgressRenderer(os.Stderr)
		stage = "synchronize DRS objects"
		log.InfoContext(ctx, "synchronizing DRS objects", "pointers", len(lfsFiles), "objects", uniqueOIDs)
		ctx = drslog.WithHTTPLogger(ctx, log)
		syncSummary, err := internaltransfer.BatchSyncForPushWithSummary(drsClient, ctx, lfsFiles, progress)
		if err != nil {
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

		pushArgs := []string{"push"}
		if !pushWithHooks {
			pushArgs = append(pushArgs, "--no-verify")
		}
		pushArgs = append(pushArgs, string(remote), pushRefspec(state))
		stage = "push Git ref"
		log.InfoContext(ctx, "pushing Git ref", "had_uploads", progress.HadUploads(), "skipped_unavailable", syncSummary.SkippedUnavailable)
		out, err := runCommand(ctx, "git", pushArgs...)
		if err != nil {
			msg := strings.TrimSpace(redactGitPushOutput(string(out)))
			if msg == "" {
				msg = err.Error()
			}
			return fmt.Errorf("git push failed at stage %q for remote %q: %s: %w", stage, remote, msg, err)
		}
		if syncSummary.SkippedUnavailable > 0 {
			fmt.Fprintf(os.Stdout, "DRS: %d object(s) had no local payload and were skipped\n", syncSummary.SkippedUnavailable)
			fmt.Fprintln(os.Stdout, "DRS: synchronization acknowledgement was not advanced; skipped objects will be retried on the next push")
		}
		stage = "push synchronization acknowledgment"
		if err := pushSyncAcknowledgment(ctx, string(remote), state, syncSummary.SkippedUnavailable); err != nil {
			return err
		}
		if syncSummary.SkippedUnavailable == 0 {
			fmt.Fprintf(os.Stdout, "DRS: synchronized %s at %s\n", state.RemoteRef, state.TargetOID)
			log.InfoContext(ctx, "DRS push completed", "elapsed", time.Since(start))
		} else {
			log.WarnContext(ctx, "Git push completed with DRS payloads missing", "skipped_unavailable", syncSummary.SkippedUnavailable, "elapsed", time.Since(start))
		}
		return nil
	},
}

func pushRefspec(state syncRefState) string {
	return strings.TrimSpace(state.TargetOID) + ":" + state.RemoteRef
}

func init() {
	Cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if log := drslog.RepositoryLogger(drslog.GetLogger()); log != nil {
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

func countUniqueOIDs(files map[string]lfs.LfsFileInfo) int {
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

func includeReachablePlaceholders(files, current map[string]lfs.LfsFileInfo) {
	for path, info := range current {
		if info.Placeholder {
			files[path] = info
		}
	}
}

func gitOutput(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}
