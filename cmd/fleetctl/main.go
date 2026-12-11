// Command fleetctl is the fleet service's command-line client, built on
// apikit's command tree.
package main

import (
	"os"

	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/cli"
)

func main() {
	err := cli.NewRoot().Execute()
	apikit.CLIPrintError(err)
	os.Exit(apikit.CLIExitCode(err))
}
