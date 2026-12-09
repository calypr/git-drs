package main

import (
	"fmt"
	"net/http"
	"os"

	"github.com/calypr/git-drs/cmd"
	"github.com/calypr/git-drs/cmd/credentialhelper"
	"github.com/calypr/git-drs/internal/drslog"
)

func main() {

	// Version only reads build metadata and needs no repository log.
	if len(os.Args) < 2 || os.Args[1] != "version" {
		if _, err := drslog.NewLogger("", true); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to open log file: %v", err)
			os.Exit(1)
		}
	}
	http.DefaultTransport = drslog.DebugHTTPTransport(http.DefaultTransport)

	// Keep credential helper out of the user-facing command tree/help output.
	// Git invokes this path via `credential.helper=!git drs credential-helper`.
	if len(os.Args) > 1 && os.Args[1] == "credential-helper" {
		credentialhelper.Cmd.SetArgs(os.Args[2:])
		if err := credentialhelper.Cmd.Execute(); err != nil {
			drslog.Close()
			os.Exit(1)
		}
		return
	}

	if err := cmd.RootCmd.Execute(); err != nil {
		drslog.Close() // closes log file if there was one
		os.Exit(1)
	}
}
