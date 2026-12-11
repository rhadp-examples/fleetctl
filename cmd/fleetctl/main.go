// Command fleetctl is the fleet service's command-line client, built on
// apikit's command tree.
package main

import (
	"os"

	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/cli"
)

func main() {
	cmd, err := cli.NewRoot().ExecuteC()
	err = cli.UsageError(cmd, err)
	// apikit's printer skips an error a command printed already.
	apikit.CLIPrintError(err)
	os.Exit(exitCode(err))
}

// exitCode is 2 for a failure fleetctl found on its own side, and apikit's exit
// code for every other error: apikit would answer 1 for a client error, since
// it carries a code and a message as a server's error does.
func exitCode(err error) int {
	if cli.IsClientError(err) {
		return 2
	}
	return apikit.CLIExitCode(err)
}
