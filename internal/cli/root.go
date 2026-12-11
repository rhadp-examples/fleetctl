// Package cli builds fleetctl's command tree: apikit's root command and
// commands, and the commands of the fleet service.
package cli

import (
	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// NewRoot returns fleetctl's root command: apikit's root command, named
// fleetctl, with apikit's login, user, keys, tokens, admin and version
// commands, without orgs, and with the fleet service's own command groups.
func NewRoot() *cobra.Command {
	root := apikit.RootCommand()
	root.Use = "fleetctl"
	root.Short = "fleetctl client CLI"
	root.Long = "fleetctl is the CLI client for the fleet service."
	root.AddCommand(
		apikit.LoginCmd(),
		apikit.UserCmd(),
		apikit.KeysCmd(),
		apikit.TokensCmd(),
		apikit.AdminCmd(),
		newCACmd(),
		newAuditCmd(),
	)
	return root
}
