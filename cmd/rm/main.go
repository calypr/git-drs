package rm

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	gitinventory "github.com/calypr/git-drs/pkg/gitrepo/inventory"
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/spf13/cobra"
)

var runCommand = func(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	return cmd.Run()
}

var Cmd = &cobra.Command{
	Use:   "rm <path>...",
	Short: "Remove tracked git-drs files",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return run(cmd.Context(), args)
	},
}

func run(ctx context.Context, args []string) error {
	tracked, err := gitinventory.GetTrackedLfsFiles(logger.GetLogger())
	if err != nil {
		return err
	}

	planned := make([]string, 0, len(args))
	for _, raw := range args {
		path := filepath.ToSlash(filepath.Clean(raw))
		info, ok := tracked[path]
		if !ok || strings.TrimSpace(info.Oid) == "" {
			return fmt.Errorf("%s is not a tracked git-drs/LFS file", raw)
		}
		planned = append(planned, path)
	}

	gitArgs := []string{"rm", "--"}
	for _, path := range planned {
		// The paths were matched against the LFS inventory literally. Preserve
		// that meaning when passing them back to Git, which otherwise treats
		// pathspec metacharacters such as [] and * as patterns.
		gitArgs = append(gitArgs, ":(literal)"+path)
	}
	if err := runCommand("git", gitArgs...); err != nil {
		return err
	}

	return nil
}
