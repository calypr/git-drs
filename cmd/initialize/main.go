package initialize

import (
	"fmt"

	"github.com/calypr/git-drs/pkg/drslog"
	"github.com/calypr/git-drs/pkg/gitrepo/setup"
	"github.com/spf13/cobra"
)

var options = setup.DefaultOptions()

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
		if err := setup.Initialize(logg, options); err != nil {
			return err
		}
		logg.Debug(fmt.Sprintf("Using %d concurrent transfers", options.Transfers))
		return nil
	},
}

func init() {
	Cmd.Flags().IntVarP(&options.Transfers, "transfers", "t", options.Transfers, "Number of concurrent transfers")
	Cmd.Flags().BoolVarP(&options.Upsert, "upsert", "u", false, "Enable upsert for DRS objects")
	Cmd.Flags().IntVarP(&options.MultipartThresholdMiB, "multipart-threshold", "m", options.MultipartThresholdMiB, "Multipart threshold in MiB")
	Cmd.Flags().BoolVar(&options.EnableDataClientLogs, "enable-data-client-logs", false, "Enable data-client internal logs")
	Cmd.Flags().BoolVar(&options.NoSkipSmudge, "no-skip-smudge", false, "Disable skipping smudge filter (force downloading file contents during checkout)")
}
