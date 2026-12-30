package query

import (
	"errors"
	"fmt"
	"os"

	"github.com/bytedance/sonic"
	"github.com/calypr/git-drs/pkg/drs"
	"github.com/calypr/git-drs/pkg/drs/lookup"
	"github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/drs/terra"
	"github.com/calypr/git-drs/pkg/logger"
	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/spf13/cobra"
)

var remote string
var checksum = false
var pretty = false

func printDRSObject(obj drsapi.DrsObject, pretty bool) error {
	var out []byte
	var err error

	if pretty {
		out, err = sonic.ConfigFastest.MarshalIndent(obj, "", "  ")
	} else {
		out, err = sonic.ConfigFastest.Marshal(obj)
	}
	if err != nil {
		return err
	}

	fmt.Printf("%s\n", string(out))
	return nil
}

// Cmd line declaration
var Cmd = &cobra.Command{
	Use:   "query <drs_id|sha256>",
	Short: "Query a DRS object by ID or content SHA-256",
	Long:  "Query a DRS object by ID or content SHA-256",
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			cmd.SilenceUsage = false
			return fmt.Errorf("error: requires exactly 1 argument (DRS ID or SHA-256), received %d\n\nUsage: %s\n\nSee 'git drs query --help' for more details", len(args), cmd.UseLine())
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if checksum {
			if _, err := record.NormalizeSHA256(args[0]); err != nil {
				return err
			}
		}
		log := logger.GetLogger()

		cfg, err := drs.LoadConfig()
		if err != nil {
			return err
		}

		remoteName, err := cfg.GetRemoteOrDefault(remote)
		if err != nil {
			log.Error(fmt.Sprintf("Error getting remote: %v", err))
			return err
		}

		gc, err := drs.New(cfg, remoteName, log)
		if err != nil {
			return err
		}

		ctx := cmd.Context()
		var resolver terra.Resolver
		if checksum && gc.IsReadOnly() {
			resolver, err = terra.New(ctx, gc.Endpoint, gc.HubEndpoint)
			if err != nil {
				return err
			}
		}
		if checksum {
			records, err := lookup.ResolveContent(ctx, gc, resolver, args)
			if err != nil {
				if errors.Is(err, record.ErrNoSHA256) {
					fmt.Fprintln(os.Stderr, "Warning:", err)
					return nil
				}
				return err
			}
			return printDRSObject(records[args[0]].Object, pretty)
		}
		if gc.Client == nil {
			return fmt.Errorf("query by ID requires a DRS client")
		}
		obj, err := lookup.GetObject(ctx, gc.Client, args[0])
		if err != nil {
			return err
		}
		return printDRSObject(obj, pretty)
	},
}

func init() {
	Cmd.Flags().StringVarP(&remote, "remote", "r", "", "target remote DRS server (default: default_remote)")
	Cmd.Flags().BoolVarP(&checksum, "checksum", "c", checksum, "Find by content SHA-256")
	Cmd.Flags().BoolVarP(&pretty, "pretty", "p", pretty, "Print indented JSON")
}
