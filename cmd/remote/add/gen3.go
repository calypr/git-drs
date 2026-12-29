package add

import (
	"fmt"

	"github.com/calypr/git-drs/pkg/drs/config"
	gitconfig "github.com/calypr/git-drs/pkg/gitrepo/config"

	"github.com/calypr/git-drs/pkg/logger"
	"github.com/spf13/cobra"
)

var Gen3Cmd = &cobra.Command{
	Use:   "gen3 [remote-name] <organization/project>",
	Short: "Configure a Gen3 remote and credential profile",
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) < 1 || len(args) > 2 {
			cmd.SilenceUsage = false
			return fmt.Errorf("error: expected [remote-name] <organization/project>, received %d arguments\n\nUsage: %s\n\nSee 'git drs remote add gen3 --help' for more details", len(args), cmd.UseLine())
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		logg := logger.GetLogger()

		remoteName := config.ORIGIN
		scopeArg := ""
		if len(args) == 1 {
			scopeArg = args[0]
		} else {
			remoteName = args[0]
			scopeArg = args[1]
		}

		err := configureGen3(gen3Options{
			RemoteName: remoteName,
			CredFile:   credFile,
			Token:      fenceToken,
			Bucket:     selectedBucket,
			Scope:      scopeArg,
			Logger:     logg,
		})
		if err != nil {
			return fmt.Errorf("error configuring gen3 server: %v", err)
		}
		if noSkipSmudge {
			if err := gitconfig.Set(map[string]string{"drs.skipsmudge": "false"}); err != nil {
				return fmt.Errorf("failed to configure skipsmudge: %w", err)
			}
		}
		return nil
	},
}
