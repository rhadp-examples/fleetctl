// Command fleetctl is the fleet service's command-line client, built on
// apikit's command tree.
package main

import (
	"os"

	"github.com/txsvc/apikit"
)

func main() {
	root := apikit.RootCommand()
	root.Use = "fleetctl"
	err := root.Execute()
	apikit.CLIPrintError(err)
	os.Exit(apikit.CLIExitCode(err))
}
