package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"syscall"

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

// exitStatus maps a command error onto a process exit status, translating the
// exit status of a failed child process. Cobra has already reported the error.
func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exitErr.ExitCode()
	}
	return 1
}

func executeCommand(root *cobra.Command) int {
	defer logger.Close()
	logStarted := false
	startLog := func(command *cobra.Command) {
		// add-url can target a different repository than the current directory.
		repository, _ := command.Flags().GetString("repo")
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
