package main

import (
	"fmt"
	"net/http"
	"os"

	"github.com/calypr/git-drs/cmd"
	"github.com/calypr/git-drs/cmd/credentialhelper"
	"github.com/calypr/git-drs/pkg/logger"
	"github.com/spf13/cobra"
)

func main() {
	os.Exit(run())
}

func run() int {
	http.DefaultTransport = logger.DebugHTTPTransport(http.DefaultTransport)

	root := cmd.RootCmd
	// Git invokes this hidden path via credential.helper.
	if len(os.Args) > 1 && os.Args[1] == "credential-helper" {
		root = credentialhelper.Cmd
		root.SetArgs(os.Args[2:])
	}
	return executeCommand(root)
}

func executeCommand(root *cobra.Command) int {
	defer logger.Close()
	logStarted := false
	startLog := func(command *cobra.Command) {
		// add-url can target a different repository than the current directory.
		repository, flagErr := command.Flags().GetString("repo")
		if flagErr != nil {
			repository = ""
		}
		if err := logger.StartCommandLog(repository); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not open git-drs log: %s\n", logger.RedactText(err.Error()))
		}
		logStarted = true
	}
	root.PersistentPreRun = func(command *cobra.Command, _ []string) {
		if command.Name() != "version" {
			startLog(command)
		}
	}

	command, err := root.ExecuteC()
	if err == nil {
		return 0
	}
	if !logStarted {
		startLog(command)
	}
	if log := logger.RepositoryLogger(nil); log != nil {
		log.Error("command failed", "command", command.CommandPath(), "error", err)
	}
	return 1
}
