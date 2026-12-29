package initialize

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/calypr/git-drs/internal/config"
	"github.com/calypr/git-drs/internal/drslog"
	"github.com/calypr/git-drs/internal/gitrepo"
	"github.com/spf13/cobra"
)

var (
	transfers            = 1
	upsert               bool
	multiPartThreshold   = config.DefaultMultipartThresholdMiB
	enableDataClientLogs bool
)

// Cmd line declaration
var Cmd = &cobra.Command{
	Use:   "init",
	Short: "Initialize repo for git-drs",
	Long: "Description:" +
		"\n  Initialize repo for git-drs",
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 0 {
			cmd.SilenceUsage = false
			return fmt.Errorf("error: accepts no arguments, received %d\n\nUsage: %s\n\nSee 'git drs init --help' for more details", len(args), cmd.UseLine())
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		logg := drslog.GetLogger()
		if err := InitializeRepo(logg); err != nil {
			return err
		}
		logg.Debug(fmt.Sprintf("Using %d concurrent transfers", transfers))
		return nil
	},
}

// InitializeRepo applies git-drs repository-local setup to the current git repository.
// It is safe to call repeatedly.
func InitializeRepo(logg *slog.Logger) error {
	paths, err := gitrepo.ResolveRepositoryPaths(context.Background())
	if err != nil {
		return fmt.Errorf("error: not in a git repository. Please run this command in the root of your git repository")
	}

	// create config file if it doesn't exist
	err = config.CreateEmptyConfig()
	if err != nil {
		return fmt.Errorf("error: unable to create config file: %v", err)
	}

	// load the config
	_, err = config.LoadConfig()
	if err != nil {
		logg.Debug(fmt.Sprintf("We should probably fix this: %v", err))
		return fmt.Errorf("error: unable to load config file: %v", err)
	}

	// create drs directories
	drsDir := paths.DRSDir()
	drsLfsObjsDir := paths.DRSObjectsDir()
	if err := os.MkdirAll(drsDir, 0755); err != nil {
		return fmt.Errorf("error: unable to create drs directory: %v", err)
	}
	if err := os.MkdirAll(drsLfsObjsDir, 0755); err != nil {
		return fmt.Errorf("error: unable to create drs lfs objects directory: %v", err)
	}

	err = initGitConfig()
	if err != nil {
		return fmt.Errorf("error initializing git-drs repository config: %v", err)
	}

	// install pre-commit hook
	err = installPreCommitHook(logg)
	if err != nil {
		return fmt.Errorf("error installing pre-commit hook: %v", err)
	}
	if err := removeLegacyPrePushHook(logg); err != nil {
		return fmt.Errorf("error repairing legacy pre-push hook: %v", err)
	}

	logg.Debug("Git DRS initialized")
	return nil
}

// EnsureInitialized applies initialization only when the repository does not
// already appear to have git-drs local setup installed.
func EnsureInitialized(logg *slog.Logger) error {
	initialized, err := isInitialized()
	if err != nil {
		return err
	}
	if initialized {
		return removeLegacyPrePushHook(logg)
	}
	return InitializeRepo(logg)
}

func isInitialized() (bool, error) {
	paths, err := gitrepo.ResolveRepositoryPaths(context.Background())
	if err != nil {
		return false, fmt.Errorf("error: not in a git repository. Please run this command in the root of your git repository")
	}

	if _, err := os.Stat(paths.DRSDir()); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("error checking git-drs directory: %v", err)
	}

	if val, err := gitrepo.GetGitConfigString("filter.drs.process"); err != nil || strings.TrimSpace(val) != "git-drs filter" {
		return false, err
	}
	if val, err := gitrepo.GetGitConfigString("filter.drs.clean"); err != nil || strings.TrimSpace(val) != "git-drs clean -- %f" {
		return false, err
	}
	if val, err := gitrepo.GetGitConfigString("filter.drs.smudge"); err != nil || strings.TrimSpace(val) != "git-drs smudge -- %f" {
		return false, err
	}
	if val, err := gitrepo.GetGitConfigString("filter.drs.required"); err != nil || strings.TrimSpace(val) != "true" {
		return false, err
	}

	preCommitInstalled, err := hookContains("pre-commit", "git drs precommit")
	if err != nil {
		return false, err
	}
	if !preCommitInstalled {
		return false, nil
	}

	return true, nil
}

func hookContains(name, marker string) (bool, error) {
	hooksDir, err := gitrepo.GetGitHooksDir()
	if err != nil {
		return false, fmt.Errorf("unable to get hooks directory: %w", err)
	}
	content, err := os.ReadFile(filepath.Join(hooksDir, name))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return strings.Contains(string(content), marker), nil
}

var noSkipSmudge bool

func initGitConfig() error {
	configs := map[string]string{
		"push.autoSetupRemote":    "true",
		"lfs.allowincompletepush": "false",
		"lfs.concurrenttransfers": strconv.Itoa(transfers),
		// Use git-drs as the long-running filter-process handler.
		// This replaces the default git-lfs smudge/clean per-invocation commands
		// with a single persistent process that calls the DRS transfer stack directly.
		"filter.drs.clean":    "git-drs clean -- %f",
		"filter.drs.smudge":   "git-drs smudge -- %f",
		"filter.drs.process":  "git-drs filter",
		"filter.drs.required": "true",
		// Canonical git-drs config keys consumed by clients.
		"drs.upsert":                  strconv.FormatBool(upsert),
		"drs.multipart-threshold":     strconv.Itoa(multiPartThreshold),
		"drs.enable-data-client-logs": strconv.FormatBool(enableDataClientLogs),
	}

	if noSkipSmudge {
		configs["drs.skipsmudge"] = "false"
	}

	if err := gitrepo.SetGitConfigOptions(configs); err != nil {
		return fmt.Errorf("unable to write git config: %w", err)
	}
	return nil
}

func init() {
	Cmd.Flags().IntVarP(&transfers, "transfers", "t", 1, "Number of concurrent transfers")
	Cmd.Flags().BoolVarP(&upsert, "upsert", "u", false, "Enable upsert for DRS objects")
	Cmd.Flags().IntVarP(&multiPartThreshold, "multipart-threshold", "m", config.DefaultMultipartThresholdMiB, "Multipart threshold in MiB")
	Cmd.Flags().BoolVar(&enableDataClientLogs, "enable-data-client-logs", false, "Enable data-client internal logs")
	Cmd.Flags().BoolVar(&noSkipSmudge, "no-skip-smudge", false, "Disable skipping smudge filter (force downloading file contents during checkout)")
}

func installPreCommitHook(logger *slog.Logger) error {
	hooksDir, err := gitrepo.GetGitHooksDir()
	if err != nil {
		return fmt.Errorf("unable to locate hooks directory: %w", err)
	}
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		return fmt.Errorf("unable to create hooks directory: %w", err)
	}
	return installPreCommitHookInDir(logger, hooksDir, runtime.GOOS == "windows")
}

func installPreCommitHookInDir(logger *slog.Logger, hooksDir string, windows bool) error {
	hookPath := filepath.Join(hooksDir, "pre-commit")
	hookBody := `
# .git/hooks/pre-commit
exec git drs precommit
`
	hookScript := "#!/bin/sh\n" + hookBody

	hookNames := []string{"pre-commit"}
	// Git for Windows can resolve hooks with executable extensions. Those names
	// are unrelated files on POSIX systems, so inspect them only on Windows.
	if windows {
		hookNames = append(hookNames, "pre-commit.exe", "pre-commit.bat", "pre-commit.cmd")
	}
	hasManagedHook := false
	for _, name := range hookNames {
		path := filepath.Join(hooksDir, name)
		content, readErr := os.ReadFile(path)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				continue
			}
			return fmt.Errorf("unable to read pre-commit hook %q: %w", path, readErr)
		}
		if strings.Contains(string(content), "git drs precommit") {
			hasManagedHook = true
			continue
		}
		backupPath, err := backupHook(path, content)
		if err != nil {
			return fmt.Errorf("unable to back up existing pre-commit hook: %w", err)
		}
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("unable to remove hook after backing up: %w", err)
		}
		logger.Debug(fmt.Sprintf("pre-commit hook updated; backup written to %s", backupPath))
	}
	if hasManagedHook {
		logger.Debug("pre-commit hook already installed")
		return nil
	}

	if err := os.WriteFile(hookPath, []byte(hookScript), 0755); err != nil {
		return fmt.Errorf("unable to write pre-commit hook: %w", err)
	}
	logger.Debug("pre-commit hook installed")
	return nil
}

func backupHook(hookPath string, content []byte) (string, error) {
	info, err := os.Stat(hookPath)
	if err != nil {
		return "", err
	}
	base := hookPath + ".backup." + time.Now().UTC().Format("20060102T150405.000000000Z")
	for suffix := 0; ; suffix++ {
		backupPath := base
		if suffix > 0 {
			backupPath += fmt.Sprintf(".%d", suffix)
		}
		file, err := os.OpenFile(backupPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", err
		}
		if _, err := file.Write(content); err != nil {
			_ = file.Close()
			_ = os.Remove(backupPath)
			return "", err
		}
		if err := file.Close(); err != nil {
			_ = os.Remove(backupPath)
			return "", err
		}
		return backupPath, nil
	}
}

func removeLegacyPrePushHook(logger *slog.Logger) error {
	hooksDir, err := gitrepo.GetGitHooksDir()
	if err != nil {
		return fmt.Errorf("unable to get hooks directory: %w", err)
	}
	hookPath := filepath.Join(hooksDir, "pre-push")
	content, err := os.ReadFile(hookPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("unable to read pre-push hook: %w", err)
	}
	if !strings.Contains(string(content), "git drs pre-push-prepare") {
		return nil
	}

	backupPath, err := backupHook(hookPath, content)
	if err != nil {
		return fmt.Errorf("unable to back up legacy pre-push hook: %w", err)
	}
	if err := os.Remove(hookPath); err != nil {
		return fmt.Errorf("unable to remove legacy pre-push hook: %w", err)
	}
	logger.Debug(fmt.Sprintf("legacy pre-push hook removed; backup written to %s", backupPath))
	return nil
}
