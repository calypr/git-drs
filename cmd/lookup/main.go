package lookup

import (
	"fmt"

	"github.com/calypr/git-drs/internal/config"
	"github.com/calypr/git-drs/internal/lookup"
	"github.com/spf13/cobra"
)

var Cmd = &cobra.Command{Use: "lookup", Short: "Manage clone-local SHA-256 lookup tables"}

func init() {
	var name string
	install := &cobra.Command{
		Use:   "install <mapping.tsv>",
		Short: "Replace a remote's SHA-256 table from a TSV with sha256 and drs_uri columns",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.LoadConfig()
			if err != nil {
				return err
			}
			remote, err := cfg.GetRemoteOrDefault(name)
			if err != nil {
				return err
			}
			r := cfg.GetRemote(remote)
			if r == nil {
				return fmt.Errorf("unknown remote %q", remote)
			}
			selected := cfg.Remotes[remote]
			scope := lookup.Scope{Remote: string(remote), Endpoint: r.GetEndpoint(), Organization: r.GetOrganization(), Project: r.GetProjectId(), Prefix: selected.DRSPrefix}
			if selected.Terra != nil {
				scope.Hub = selected.Terra.HubEndpoint
			}
			if selected.Generic != nil {
				scope.Hub = selected.Generic.HubEndpoint
			}
			return lookup.Install(cmd.Context(), scope, args[0])
		},
	}
	install.Flags().StringVarP(&name, "remote", "r", "", "target DRS remote (defaults to the configured remote)")
	Cmd.AddCommand(install)
}
