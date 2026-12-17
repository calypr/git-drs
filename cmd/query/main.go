package query

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/bytedance/sonic"
	"github.com/calypr/git-drs/internal/config"
	"github.com/calypr/git-drs/internal/drslog"
	"github.com/calypr/git-drs/internal/drsobject"
	"github.com/calypr/git-drs/internal/lookup"
	"github.com/calypr/git-drs/internal/remoteruntime"
	"github.com/calypr/git-drs/internal/resolver"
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
			if _, err := drsobject.NormalizeSHA256(args[0]); err != nil {
				return err
			}
		}
		logger := drslog.GetLogger()

		cfg, err := config.LoadConfig()
		if err != nil {
			return err
		}

		remoteName, err := cfg.GetRemoteOrDefault(remote)
		if err != nil {
			logger.Error(fmt.Sprintf("Error getting remote: %v", err))
			return err
		}

		gc, err := remoteruntime.New(cfg, remoteName, logger)
		if err != nil {
			return err
		}

		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		var terra resolver.Resolver
		if checksum && gc.IsReadOnly() {
			if gc.HubEndpoint != "" {
				terra, err = resolver.NewTerraHub(ctx, gc.HubEndpoint, gc.Endpoint)
			} else {
				terra, err = resolver.NewAnVIL(ctx, gc.Endpoint)
			}
			if err != nil {
				return err
			}
		}
		if checksum {
			records, err := lookup.ResolveContent(ctx, gc, terra, args)
			if err != nil {
				if errors.Is(err, drsobject.ErrNoSHA256) {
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
