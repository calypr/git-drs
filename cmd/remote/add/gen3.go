package add

import (
	"fmt"

	"github.com/calypr/git-drs/pkg/drslog"
	"github.com/calypr/git-drs/pkg/gitrepo"
	"github.com/calypr/git-drs/pkg/remote"
	"github.com/calypr/git-drs/pkg/remote/config"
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
		logg := drslog.GetLogger()

		remoteName := config.ORIGIN
		scopeArg := ""
		if len(args) == 1 {
			scopeArg = args[0]
		} else {
			remoteName = args[0]
			scopeArg = args[1]
		}

		err := remote.ConfigureGen3(remote.Gen3Options{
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
			if err := gitrepo.SetGitConfigOptions(map[string]string{"drs.skipsmudge": "false"}); err != nil {
				return fmt.Errorf("failed to configure skipsmudge: %w", err)
			}
		}
		return nil
	},
}
