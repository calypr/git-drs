package precommit

import "github.com/spf13/cobra"

const defaultDirectCommitWarningThreshold = int64(10 * 1024 * 1024)

var (
	directCommitWarningThresholdBytes = defaultDirectCommitWarningThreshold
	confirmOversizedDirectGitCommit   = promptOversizedDirectGitCommit
)

// Cmd line declaration
var Cmd = &cobra.Command{
	Use:   "precommit",
	Short: "Warn before committing oversized staged files to Git",
	Long:  "Warn before committing oversized staged files directly to Git.",
	Args:  cobra.ExactArgs(0),
	RunE: func(cmd *cobra.Command, args []string) error {
		return run(cmd.Context())
	},
}
