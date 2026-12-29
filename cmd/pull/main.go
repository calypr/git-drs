package pull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/calypr/git-drs/internal/config"
	"github.com/calypr/git-drs/internal/drslog"
	localdrsobject "github.com/calypr/git-drs/internal/drsobject"
	internalfilter "github.com/calypr/git-drs/internal/filter"
	"github.com/calypr/git-drs/internal/gitrepo"
	"github.com/calypr/git-drs/internal/lfs"
	"github.com/calypr/git-drs/internal/lookup"
	"github.com/calypr/git-drs/internal/pathspec"
	"github.com/calypr/git-drs/internal/remoteruntime"
	"github.com/calypr/git-drs/internal/resolver"
	"github.com/calypr/git-drs/internal/transfer/download"
	transferprogress "github.com/calypr/git-drs/internal/transfer/progress"
	drsapi "github.com/calypr/syfon/apigen/drs"
	sycommon "github.com/calypr/syfon/client/common"
	"github.com/calypr/syfon/client/hash"
	"github.com/spf13/cobra"
)

var includePatterns []string
var dryRun bool
var recursive bool
var accessMethod string

const (
	pullDownloadBatchSize     = 16
	pullIndexRefreshFileLimit = 512
)

var (
	loadCfg         = config.LoadConfig
	resolveRemote   = func(cfg *config.Config, name string) (config.Remote, error) { return cfg.GetRemoteOrDefault(name) }
	newRemoteClient = func(cfg *config.Config, remote config.Remote, logger *slog.Logger) (*remoteruntime.GitContext, error) {
		return remoteruntime.New(cfg, remote, logger)
	}
	newAnVILResolver = func(ctx context.Context, endpoint string) (resolver.Resolver, error) {
		return resolver.NewAnVIL(ctx, endpoint)
	}
	newHubResolver = func(ctx context.Context, endpoint, drsEndpoint string) (resolver.Resolver, error) {
		return resolver.NewTerraHub(ctx, endpoint, drsEndpoint)
	}
	runPullDownloadBatch = func(ctx context.Context, session *pullDownloadSession, batch []pendingPullDownload, single bool) error {
		return session.downloadBatch(ctx, batch, single)
	}
	loadWorktreeInventory = lfs.GetTrackedLfsFilesAt
	loadWorktreeFile      = lfs.GetTrackedLfsFileAt
)

var Cmd = &cobra.Command{
	Use:   "pull [remote-name]",
	Short: "Download DRS pointer file content into the current checkout",
	Long:  "Hydrate DRS/Git-LFS pointer files in the current checkout. By default this mirrors git lfs pull semantics for the worktree rather than running git pull.",
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) > 1 {
			cmd.SilenceUsage = false
			return fmt.Errorf("error: accepts at most 1 argument (remote name), received %d\n\nUsage: %s\n\nSee 'git drs pull --help' for more details", len(args), cmd.UseLine())
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) (retErr error) {
		logg := drslog.GetLogger()
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()

		inventoryRoot, err := gitrepo.GitTopLevel()
		if err != nil {
			return fmt.Errorf("failed to resolve checkout worktree root: %w", err)
		}
		includes, currentDirectory, err := currentPullIncludes(ctx, inventoryRoot, includePatterns)
		if err != nil {
			return err
		}
		patterns, directory, err := expandPullIncludes(inventoryRoot, includes, recursive)
		if err != nil {
			return err
		}
		selectionRecursive := recursive
		if len(includePatterns) == 0 {
			directory = currentDirectory
			selectionRecursive = true
		}
		var inventory map[string]lfs.LfsFileInfo
		if directory != "" {
			inventory, err = lfs.GetTrackedLfsFilesInDirectory(ctx, inventoryRoot, directory, selectionRecursive)
			if err != nil {
				return fmt.Errorf("failed to discover pointer files in directory %q: %w", directory, err)
			}
		} else if path, ok := exactIncludePath(patterns); ok {
			info, found, err := loadWorktreeFile(ctx, inventoryRoot, path)
			if err != nil {
				return fmt.Errorf("failed to discover pointer file %q in worktree: %w", path, err)
			}
			inventory = make(map[string]lfs.LfsFileInfo, 1)
			if found {
				inventory[info.Name] = info
			}
		} else {
			var err error
			inventory, err = loadWorktreeInventory(logg, inventoryRoot)
			if err != nil {
				return fmt.Errorf("failed to discover pointer files in worktree: %w", err)
			}
		}
		gitPaths, err := gitrepo.ResolveRepositoryPaths(ctx)
		if err != nil {
			return fmt.Errorf("failed to resolve Git repository paths: %w", err)
		}
		pointers := collectPointerFiles(inventory, patterns, gitPaths.DRSObjectsDir())
		if len(pointers) == 0 {
			if path, exact := exactIncludePath(patterns); exact {
				if _, statErr := os.Stat(filepath.Join(inventoryRoot, filepath.FromSlash(path))); os.IsNotExist(statErr) {
					return fmt.Errorf("include path %q does not exist in this repository", path)
				}
			}
			logg.Debug("no matching pointer files to hydrate")
			return nil
		}

		if dryRun {
			for _, f := range pointers {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), f.Name); err != nil {
					return err
				}
			}
			return nil
		}

		objectsRoot, err := lfs.ResolveObjectsRoot(ctx)
		if err != nil {
			return fmt.Errorf("failed to resolve LFS objects root: %w", err)
		}
		worktreeRoot := inventoryRoot
		progress := transferprogress.NewPull(os.Stderr)
		progress.OnPlan(toPullFiles(pointers))
		progress.StartHeartbeat()
		progress.OnStage("Checking local object cache")
		defer func() {
			if finishErr := progress.Finish(); retErr == nil && finishErr != nil {
				retErr = fmt.Errorf("finalize pull progress: %w", finishErr)
			}
		}()
		plan, err := planPullSources(ctx, worktreeRoot, objectsRoot, pointers)
		if err != nil {
			return err
		}
		if len(plan.pendingDownloads) == 0 && !hasPlaceholderPointer(plan.cachedFiles) && alreadyHydratedInGit(ctx, pointers, worktreeRoot) {
			for _, file := range pointers {
				progress.OnCompleted(toPullFile(file))
			}
			return nil
		}
		var pendingIndexFiles []pointerFile
		var pendingIndexReceipts []internalfilter.IndexRefreshReceipt
		flushPendingIndex := func(flushCtx context.Context) error {
			if len(pendingIndexFiles) == 0 {
				return nil
			}
			progress.OnIndexRefreshStart()
			if err := refreshPullFiles(flushCtx, worktreeRoot, pendingIndexFiles, pendingIndexReceipts); err != nil {
				return err
			}
			pendingIndexFiles = nil
			pendingIndexReceipts = nil
			return nil
		}
		defer func() {
			if len(pendingIndexFiles) == 0 {
				return
			}
			flushCtx := ctx
			var cancel context.CancelFunc
			if ctx.Err() != nil {
				flushCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
			}
			if err := flushPendingIndex(flushCtx); err != nil {
				refreshErr := fmt.Errorf("refresh Git index for completed pull batches: %w", err)
				if retErr == nil {
					retErr = refreshErr
				} else {
					retErr = errors.Join(retErr, refreshErr)
				}
			}
		}()

		var drsCtx *remoteruntime.GitContext
		var anvil resolver.Resolver
		// Cached payloads still need the remote's checkout mode (for example,
		// AnVIL files must remain read-only). Only an all-worktree reuse can
		// safely finish without constructing the configured remote.
		needsRemote := len(plan.pendingDownloads) > 0 || len(plan.cachedFiles) > 0
		if needsRemote {
			cfg, err := loadCfg()
			if err != nil {
				return fmt.Errorf("error loading config: %v", err)
			}
			var remote config.Remote
			if len(args) > 0 {
				remote = config.Remote(args[0])
			} else {
				remote, err = resolveRemote(cfg, "")
				if err != nil {
					logg.Error(fmt.Sprintf("Error getting remote: %v", err))
					return err
				}
			}
			drsCtx, err = newRemoteClient(cfg, remote, logg)
			if err != nil {
				logg.Error(fmt.Sprintf("error creating DRS client: %s", err))
				return err
			}
			drsCtx.CommandAccessMethod = accessMethod
			if !drsCtx.CanDownload() || !drsCtx.CanResolve() {
				return fmt.Errorf("remote %q does not support resolving and downloading DRS objects", remote)
			}
			if drsCtx.IsReadOnly() {
				if drsCtx.HubEndpoint != "" {
					anvil, err = newHubResolver(ctx, drsCtx.HubEndpoint, drsCtx.Endpoint)
				} else {
					anvil, err = newAnVILResolver(ctx, drsCtx.Endpoint)
				}
				if err != nil {
					return err
				}
				if method, ok := strictAccessMethod(accessMethod, drsCtx.AccessMethodPolicy); ok {
					return fmt.Errorf("access-method requirement %q cannot be enforced for read-only AnVIL remotes", method)
				}
			}
			drsCtx.LFSObjectsRoot = objectsRoot
			drsCtx.RepositoryRoot = worktreeRoot
		}

		session := pullDownloadSession{
			drs: drsCtx, anvil: anvil, progress: progress,
			results: make(map[string]pullDownloadResult),
		}
		readOnly := drsCtx != nil && drsCtx.IsReadOnly()
		if len(plan.pendingDownloads) == 0 && alreadyHydratedInGit(ctx, pointers, worktreeRoot) {
			if hasPlaceholderPointer(plan.cachedFiles) {
				if err := savePlaceholderChecksums(ctx, drsCtx, plan.cachedFiles, session.results, objectsRoot, gitPaths.DRSObjectsDir()); err != nil {
					return err
				}
			}
			for _, file := range pointers {
				progress.OnCompleted(toPullFile(file))
			}
			return nil
		}
		if len(plan.cachedFiles) > 0 {
			if err := finishCachedPullFiles(ctx, drsCtx, plan.cachedFiles, &session, objectsRoot, gitPaths.DRSObjectsDir(), worktreeRoot, readOnly); err != nil {
				return err
			}
		}
		if len(plan.worktreeFiles) > 0 {
			progress.OnIndexRefreshStart()
			if err := refreshPullFiles(ctx, worktreeRoot, plan.worktreeFiles, plan.worktreeReceipts); err != nil {
				return err
			}
			for _, file := range plan.worktreeFiles {
				progress.OnCompleted(toPullFile(file))
			}
		}
		single := len(plan.pendingDownloads) == 1
		pointersByOID := groupPullPointersByOID(pointers)
		verifiedWorktreePaths := make(map[string]struct{}, len(plan.worktreeFiles))
		for _, file := range plan.worktreeFiles {
			verifiedWorktreePaths[file.Name] = struct{}{}
		}
		for batch := range slices.Chunk(plan.pendingDownloads, pullDownloadBatchSize) {
			if err := runPullDownloadBatch(ctx, &session, batch, single); err != nil {
				return err
			}
			batchFiles := filesForPendingPulls(pointersByOID, batch, verifiedWorktreePaths)
			receipts, err := hydrateCachedPullFiles(ctx, drsCtx, batchFiles, &session, objectsRoot, gitPaths.DRSObjectsDir(), readOnly)
			if err != nil {
				return err
			}
			pendingIndexFiles = append(pendingIndexFiles, batchFiles...)
			pendingIndexReceipts = append(pendingIndexReceipts, receipts...)
			for _, file := range batchFiles {
				progress.OnCompleted(toPullFile(file))
			}
			if len(pendingIndexFiles) >= pullIndexRefreshFileLimit {
				if err := flushPendingIndex(ctx); err != nil {
					return err
				}
			}
		}
		if err := flushPendingIndex(ctx); err != nil {
			return err
		}

		return nil
	},
}

func strictAccessMethod(command, remotePolicy string) (string, bool) {
	if command = strings.TrimSpace(command); command != "" {
		return strings.ToLower(command), true
	}
	raw := strings.TrimSpace(os.Getenv("GIT_DRS_ACCESS_METHOD"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("GIT_DRS_TRANSFER_PROVIDER"))
	}
	if raw == "" {
		raw = remotePolicy
	}
	mode, method, found := strings.Cut(strings.ToLower(strings.TrimSpace(raw)), ":")
	if found && mode == "require" && method != "" {
		return method, true
	}
	return "", false
}

type pointerFile struct {
	Name        string
	Oid         string
	Size        int64
	SHA256      string
	Placeholder bool
}

type pullSourcePlan struct {
	cachedFiles      []pointerFile
	worktreeFiles    []pointerFile
	worktreeReceipts []internalfilter.IndexRefreshReceipt
	pendingDownloads []pendingPullDownload
}

func planPullSources(ctx context.Context, worktreeRoot, objectsRoot string, pointers []pointerFile) (pullSourcePlan, error) {
	plan := pullSourcePlan{}
	uncached := make([]pendingPullDownload, 0, len(pointers))
	for _, file := range pointers {
		cachePath, err := lfs.ObjectPath(objectsRoot, file.Oid)
		if err != nil {
			return plan, fmt.Errorf("failed to resolve LFS object path for %s: %w", file.Oid, err)
		}
		state, err := inspectCachedPointer(cachePath, file)
		if err != nil {
			return plan, fmt.Errorf("failed to inspect cached object for %s: %w", file.Oid, err)
		}
		if state.complete {
			plan.cachedFiles = append(plan.cachedFiles, file)
			continue
		}
		uncached = append(uncached, pendingPullDownload{file: file, cachePath: cachePath, initial: state})
	}

	uncachedFiles := make([]pointerFile, 0, len(uncached))
	for _, pending := range uncached {
		uncachedFiles = append(uncachedFiles, pending.file)
	}
	worktreeReceipts, err := verifiedHydratedWorktreeReceipts(ctx, worktreeRoot, uncachedFiles)
	if err != nil {
		return plan, err
	}
	seenPending := make(map[string]struct{}, len(uncached))
	for _, pending := range uncached {
		if receipt, ok := worktreeReceipts[pending.file.Name]; ok {
			plan.worktreeFiles = append(plan.worktreeFiles, pending.file)
			plan.worktreeReceipts = append(plan.worktreeReceipts, receipt)
			continue
		}
		if _, seen := seenPending[pending.file.Oid]; seen {
			continue
		}
		seenPending[pending.file.Oid] = struct{}{}
		plan.pendingDownloads = append(plan.pendingDownloads, pending)
	}
	return plan, nil
}

func hasPlaceholderPointer(files []pointerFile) bool {
	for _, file := range files {
		if file.Placeholder {
			return true
		}
	}
	return false
}

func groupPullPointersByOID(files []pointerFile) map[string][]pointerFile {
	byOID := make(map[string][]pointerFile, len(files))
	for _, file := range files {
		byOID[file.Oid] = append(byOID[file.Oid], file)
	}
	return byOID
}

func filesForPendingPulls(byOID map[string][]pointerFile, pending []pendingPullDownload, verifiedWorktreePaths map[string]struct{}) []pointerFile {
	selected := make([]pointerFile, 0, len(pending))
	seen := make(map[string]struct{}, len(pending))
	for _, item := range pending {
		if _, ok := seen[item.file.Oid]; ok {
			continue
		}
		seen[item.file.Oid] = struct{}{}
		for _, file := range byOID[item.file.Oid] {
			if _, alreadyHydrated := verifiedWorktreePaths[file.Name]; !alreadyHydrated {
				selected = append(selected, file)
			}
		}
	}
	return selected
}

func hydrateCachedPullFiles(ctx context.Context, drsCtx *remoteruntime.GitContext, files []pointerFile, session *pullDownloadSession, objectsRoot, drsObjectsRoot string, readOnly bool) ([]internalfilter.IndexRefreshReceipt, error) {
	if err := savePlaceholderChecksums(ctx, drsCtx, files, session.results, objectsRoot, drsObjectsRoot); err != nil {
		return nil, err
	}
	receipts, err := checkoutDownloadedFiles(ctx, files, session.progress, readOnly, objectsRoot, session.results)
	if err != nil {
		return nil, err
	}
	return receipts, nil
}

func finishCachedPullFiles(ctx context.Context, drsCtx *remoteruntime.GitContext, files []pointerFile, session *pullDownloadSession, objectsRoot, drsObjectsRoot, worktreeRoot string, readOnly bool) error {
	receipts, err := hydrateCachedPullFiles(ctx, drsCtx, files, session, objectsRoot, drsObjectsRoot, readOnly)
	if err != nil {
		return err
	}
	session.progress.OnIndexRefreshStart()
	if err := refreshPullFiles(ctx, worktreeRoot, files, receipts); err != nil {
		return err
	}
	for _, file := range files {
		session.progress.OnCompleted(toPullFile(file))
	}
	return nil
}

func refreshPullFiles(ctx context.Context, worktreeRoot string, files []pointerFile, receipts []internalfilter.IndexRefreshReceipt) error {
	if len(files) == 0 {
		return nil
	}
	return refreshGitIndexForHydratedFiles(ctx, worktreeRoot, files, receipts)
}

func collectPointerFiles(inventory map[string]lfs.LfsFileInfo, patterns []string, drsObjectsRoot string) []pointerFile {
	keys := make([]string, 0, len(inventory))
	for path := range inventory {
		if !pathspec.MatchesAnyPattern(path, patterns) {
			continue
		}
		keys = append(keys, path)
	}
	sort.Strings(keys)

	files := make([]pointerFile, 0, len(keys))
	for _, path := range keys {
		info := inventory[path]
		sha256 := info.SHA256
		if info.Placeholder && sha256 == "" {
			if obj, err := localdrsobject.ReadObject(drsObjectsRoot, info.Oid); err == nil {
				sha256 = objectSHA256(obj)
			}
		}
		files = append(files, pointerFile{Name: path, Oid: info.Oid, Size: info.Size, SHA256: sha256, Placeholder: info.Placeholder})
	}
	return files
}

func currentPullIncludes(ctx context.Context, repoDir string, patterns []string) ([]string, string, error) {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-prefix").Output()
	if err != nil {
		return nil, "", fmt.Errorf("resolve current directory within worktree: %w", err)
	}
	directory := filepath.ToSlash(filepath.Clean(strings.TrimSuffix(string(out), "\n")))
	if len(patterns) == 0 {
		return nil, directory, nil
	}
	includes := make([]string, len(patterns))
	for i, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		path := filepath.ToSlash(filepath.Join(directory, pattern))
		rootPath := filepath.ToSlash(filepath.Clean(pattern))
		if directory != "." && (rootPath == directory || strings.HasPrefix(rootPath, directory+"/")) {
			path = rootPath
		} else if !strings.ContainsAny(pattern, "*?[") {
			if _, localErr := os.Stat(filepath.Join(repoDir, filepath.FromSlash(path))); os.IsNotExist(localErr) {
				if _, rootErr := os.Stat(filepath.Join(repoDir, filepath.FromSlash(rootPath))); rootErr == nil {
					path = rootPath
				}
			}
		}
		if filepath.IsAbs(pattern) || path == ".." || strings.HasPrefix(path, "../") {
			return nil, "", fmt.Errorf("include path %q is outside the worktree", pattern)
		}
		includes[i] = path
	}
	return includes, directory, nil
}

func expandPullIncludes(repoDir string, patterns []string, recursive bool) ([]string, string, error) {
	expanded := append([]string(nil), patterns...)
	var directory string
	for i, pattern := range patterns {
		if strings.ContainsAny(pattern, "*?[") {
			continue
		}
		path := filepath.ToSlash(filepath.Clean(strings.TrimSpace(pattern)))
		if strings.TrimSpace(pattern) == "" || filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, "../") {
			continue
		}
		info, err := os.Stat(filepath.Join(repoDir, filepath.FromSlash(path)))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, "", fmt.Errorf("inspect include path %q: %w", pattern, err)
		}
		if !info.IsDir() {
			continue
		}
		wildcard := "*"
		if recursive {
			wildcard = "**"
		}
		expanded[i] = path + "/" + wildcard
		if len(patterns) == 1 {
			directory = path
		}
	}
	return expanded, directory, nil
}

func exactIncludePath(patterns []string) (string, bool) {
	if len(patterns) != 1 {
		return "", false
	}
	pattern := strings.TrimSpace(patterns[0])
	if pattern == "" || strings.ContainsAny(pattern, "*?[") {
		return "", false
	}
	path := filepath.ToSlash(filepath.Clean(pattern))
	if path == "." || filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, "../") {
		return "", false
	}
	return path, true
}

func inspectCachedPointer(path string, file pointerFile) (cachedObjectState, error) {
	if download.IncompleteDownloadCheckpoint(path, file.Size) {
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			return cachedObjectState{}, nil
		}
		if err != nil {
			return cachedObjectState{}, err
		}
		return cachedObjectState{exists: true, info: info}, nil
	}
	if info, ok := verifiedCacheInfo(path, file); ok {
		return cachedObjectState{exists: true, complete: true, info: info}, nil
	}
	expectedOID := file.Oid
	if file.Placeholder {
		expectedOID = ""
	}
	state, err := inspectCachedObject(path, expectedOID, file.Size)
	if err != nil || !state.complete {
		return state, err
	}
	if file.SHA256 != "" && (file.Placeholder || !strings.EqualFold(hash.NormalizeChecksum(expectedOID), file.SHA256)) {
		actual, err := calculateFileSHA256(path)
		if err != nil {
			return state, err
		}
		state.complete = strings.EqualFold(actual, file.SHA256)
	}
	rememberVerifiedCache(path, file, state)
	return state, nil
}

func verifyPointerAtPath(path string, file pointerFile) error {
	return verifyPointerAtPathWithProgress(path, file, nil)
}

func verifyPointerAtPathWithProgress(path string, file pointerFile, onProgress func(int64)) error {
	expectedOID := file.Oid
	if file.Placeholder {
		expectedOID = ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() || (file.Size >= 0 && info.Size() != file.Size) {
		return fmt.Errorf("object at %s does not match expected oid/size", path)
	}
	checkOID := strings.TrimSpace(expectedOID) != "" && !lfs.IsDRSURI(expectedOID)
	if !checkOID && file.SHA256 == "" {
		return nil
	}
	if onProgress != nil {
		onProgress(0)
	}
	actual, err := calculateFileSHA256WithProgress(path, onProgress)
	if err != nil {
		return err
	}
	if checkOID && !strings.EqualFold(actual, strings.TrimPrefix(expectedOID, "sha256:")) {
		return fmt.Errorf("object at %s does not match expected oid/size", path)
	}
	if file.SHA256 != "" && !strings.EqualFold(actual, file.SHA256) {
		return fmt.Errorf("sha256 mismatch: expected %s, got %s", file.SHA256, actual)
	}
	return nil
}

func progressContextForPointer(ctx context.Context, progress *transferprogress.PullProgressRenderer, file pointerFile) context.Context {
	ctx = download.WithResumableDownload(ctx)
	ctx = sycommon.WithOid(ctx, file.Name)
	return sycommon.WithProgress(ctx, func(ev sycommon.ProgressEvent) error {
		if ev.Event != "progress" {
			switch ev.Event {
			case "access-resolved":
				progress.OnConnectionStart(file.Name)
			case "transfer-start":
				progress.OnTransferStart(file.Name)
			case "transfer-restart":
				progress.OnDownloadRestart(file.Name)
			}
			return nil
		}
		progress.OnDownloadProgress(file.Name, ev.BytesSoFar, file.Size)
		return nil
	})
}

func toPullFiles(files []pointerFile) []transferprogress.PullFile {
	out := make([]transferprogress.PullFile, 0, len(files))
	for _, file := range files {
		out = append(out, toPullFile(file))
	}
	return out
}

func toPullFile(file pointerFile) transferprogress.PullFile {
	return transferprogress.PullFile{Name: file.Name, Oid: file.Oid, Size: file.Size}
}

type cachedObjectState struct {
	exists   bool
	complete bool
	info     os.FileInfo
}

func cachedObjectChanged(path string, state cachedObjectState) (bool, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return state.exists, nil
	}
	if err != nil {
		return false, err
	}
	if state.info == nil {
		return true, nil
	}
	return !os.SameFile(info, state.info) || info.Size() != state.info.Size() || !info.ModTime().Equal(state.info.ModTime()), nil
}

func inspectCachedObject(path, expectedOID string, expectedSize int64) (cachedObjectState, error) {
	var state cachedObjectState
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return state, nil
		}
		return state, err
	}
	state.exists = true
	state.info = info
	if info.IsDir() {
		return state, fmt.Errorf("cached object path is a directory: %s", path)
	}
	if expectedSize >= 0 && info.Size() != expectedSize {
		return state, nil
	}
	if strings.TrimSpace(expectedOID) == "" || strings.HasPrefix(strings.TrimSpace(expectedOID), "//") || strings.HasPrefix(strings.ToLower(strings.TrimSpace(expectedOID)), "drs://") {
		state.complete = true
		return state, nil
	}

	actualOID, err := calculateFileSHA256(path)
	if err != nil {
		return state, err
	}
	state.complete = strings.EqualFold(strings.TrimPrefix(expectedOID, "sha256:"), actualOID)
	return state, nil
}

func verifyObjectAtPath(path, expectedOID string, expectedSize int64) error {
	state, err := inspectCachedObject(path, expectedOID, expectedSize)
	if err != nil {
		return err
	}
	if !state.exists {
		return fmt.Errorf("object missing at %s", path)
	}
	if !state.complete {
		return fmt.Errorf("object at %s does not match expected oid/size", path)
	}
	return nil
}

func calculateFileSHA256(path string) (string, error) {
	return calculateFileSHA256WithProgress(path, nil)
}

func calculateFileSHA256WithProgress(path string, onProgress func(int64)) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hasher := sha256.New()
	if onProgress == nil {
		if _, err := io.Copy(hasher, file); err != nil {
			return "", err
		}
	} else {
		buf := make([]byte, 4<<20)
		var read, reported int64
		for {
			n, readErr := file.Read(buf)
			if n > 0 {
				if _, err := hasher.Write(buf[:n]); err != nil {
					return "", err
				}
				read += int64(n)
				if read-reported >= 64<<20 {
					onProgress(read)
					reported = read
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				return "", readErr
			}
		}
		onProgress(read)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func objectSHA256(obj *drsapi.DrsObject) string {
	if obj == nil {
		return ""
	}
	for _, checksum := range obj.Checksums {
		checksumType := strings.ToLower(strings.TrimSpace(checksum.Type))
		if checksumType != "sha256" && checksumType != "sha-256" {
			continue
		}
		sha256 := strings.ToLower(hash.NormalizeChecksum(checksum.Checksum))
		if len(sha256) == 64 && strings.Trim(sha256, "0123456789abcdef") == "" {
			return sha256
		}
	}
	return ""
}

func savePlaceholderChecksums(ctx context.Context, drsCtx *remoteruntime.GitContext, files []pointerFile, downloads map[string]pullDownloadResult, objectsRoot, drsObjectsRoot string) error {
	saved := make(map[string]string)
	for i := range files {
		file := &files[i]
		if !file.Placeholder {
			continue
		}
		if actual, ok := saved[file.Oid]; ok {
			file.SHA256 = actual
			continue
		}
		cachePath, err := lfs.ObjectPath(objectsRoot, file.Oid)
		if err != nil {
			return err
		}
		actual := file.SHA256
		if actual == "" {
			actual, err = calculateFileSHA256(cachePath)
			if err != nil {
				return fmt.Errorf("calculate sha256 for placeholder oid %s: %w", file.Oid, err)
			}
		}
		file.SHA256 = actual
		saved[file.Oid] = actual

		var obj drsapi.DrsObject
		local, localErr := localdrsobject.ReadObject(drsObjectsRoot, file.Oid)
		if localErr == nil {
			obj = *local
		}
		var prefetched drsapi.DrsObject
		record := downloads[file.Oid].record
		remoteFound := record != nil
		if remoteFound {
			prefetched = *record
		}
		if !remoteFound && objectSHA256(&obj) == "" && drsCtx != nil && drsCtx.Client != nil {
			records, err := lookup.ObjectsByHashForScope(ctx, drsCtx, file.Oid)
			if err != nil {
				return fmt.Errorf("resolve placeholder oid %s before saving sha256: %w", file.Oid, err)
			}
			if len(records) == 0 {
				return fmt.Errorf("resolve placeholder oid %s before saving sha256: no matching Syfon record", file.Oid)
			}
			prefetched, remoteFound = records[0], true
		}
		if localErr != nil {
			if !remoteFound {
				return fmt.Errorf("resolve placeholder oid %s before saving sha256: metadata unavailable", file.Oid)
			}
			obj = prefetched
		}
		if expected := objectSHA256(&obj); expected != "" && !strings.EqualFold(expected, actual) {
			return fmt.Errorf("downloaded placeholder oid %s has sha256 %s, expected %s", file.Oid, actual, expected)
		}
		if remoteFound {
			if expected := objectSHA256(&prefetched); expected != "" && !strings.EqualFold(expected, actual) {
				return fmt.Errorf("downloaded placeholder oid %s has sha256 %s, expected %s", file.Oid, actual, expected)
			}
		}
		checksums := make([]drsapi.Checksum, 0, len(obj.Checksums)+1)
		for _, checksum := range obj.Checksums {
			checksumType := strings.ToLower(strings.TrimSpace(checksum.Type))
			if checksumType != "sha256" && checksumType != "sha-256" {
				checksums = append(checksums, checksum)
			}
		}
		obj.Checksums = append(checksums, drsapi.Checksum{Type: "sha256", Checksum: actual})
		if err := localdrsobject.WriteObject(drsObjectsRoot, &obj, file.Oid); err != nil {
			return fmt.Errorf("save sha256 for placeholder oid %s: %w", file.Oid, err)
		}
		rememberVerifiedPath(cachePath, *file)
	}
	return nil
}

func init() {
	Cmd.Flags().StringArrayVarP(&includePatterns, "include", "I", nil, "include file, directory, or glob pattern(s)")
	Cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "include subdirectories of selected directories")
	Cmd.Flags().BoolVar(&dryRun, "dry-run", false, "list matching pointer files without downloading them")
	Cmd.Flags().StringVar(&accessMethod, "access-method", "", "require one access method type (for example: globus or https)")
}
