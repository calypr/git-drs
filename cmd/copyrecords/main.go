package copyrecords

import (
	"github.com/calypr/git-drs/pkg/drs/reconcile"
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/spf13/cobra"
)

var copyOptions options

var Cmd = &cobra.Command{
	Use:   "copy-records [source-remote] <target-remote> <organization/project>",
	Short: "Copy Syfon records between remotes for one organization/project scope",
	Long:  "Read source records from either a source remote or the current repo's local DRS metadata and bulk load them into a target Syfon instance or the current repo's local DRS metadata. Existing records merge controlled_access and access_methods by default; --overwrite-existing replaces target metadata with source metadata. Use `git drs copy-records local <target-remote> <organization/project>` to copy local repo records, or `git drs copy-records <source-remote> local <organization/project>` to copy remote records into local repo metadata.",
	Args:  cobra.RangeArgs(2, 3),
	RunE: func(cmd *cobra.Command, args []string) error {
		source := ""
		if len(args) == 3 {
			source = args[0]
			args = args[1:]
		}
		return copyRecords(cmd.Context(), logger.GetLogger(), source, args[0], args[1], copyOptions)
	},
}

func init() {
	Cmd.Flags().IntVar(&copyOptions.BatchSize, "batch-size", reconcile.DefaultBatchSize, "records per source page and target bulk write")
	Cmd.Flags().BoolVar(&copyOptions.OverwriteName, "overwrite-name", false, "for existing target records, replace target name with the source value")
	Cmd.Flags().BoolVar(&copyOptions.OverwriteExisting, "overwrite-existing", false, "replace existing target records with source metadata (requires a Syfon target supporting bulk overwrite)")
	Cmd.Flags().StringSliceVar(&copyOptions.IncludePaths, "include-path", nil, "copy only records matching this file or directory path (repeatable)")
}
