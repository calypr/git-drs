package dedup

import (
	"errors"
	"fmt"
	"os/exec"

	"github.com/spf13/cobra"
)

var Cmd = &cobra.Command{
	Use:                "dedup",
	Short:              "Deduplicate Git LFS files",
	DisableFlagParsing: true,
	SilenceErrors:      true,
	SilenceUsage:       true,
	RunE: func(cmd *cobra.Command, args []string) error {
		child := exec.CommandContext(cmd.Context(), "git", append([]string{"lfs", "dedup"}, args...)...)
		child.Stdin = cmd.InOrStdin()
		child.Stdout = cmd.OutOrStdout()
		child.Stderr = cmd.ErrOrStderr()
		err := child.Run()
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			fmt.Fprintln(cmd.ErrOrStderr(), err)
		}
		return err
	},
}
