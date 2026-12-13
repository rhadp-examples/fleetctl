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
//
// The root's checks before a command's run are apikit's (the credential and
// the endpoint) followed by cobra's required-flag checks; a command that passes
// them is marked as having reached its run, which UsageError reads.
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
		newStatusCmd(),
		newAuditCmd(),
		newDeviceTypeCmd(),
		newReleaseCmd(),
		newFleetCmd(),
		newDeviceCmd(),
		newEnrollmentCmd(),
		newApprovalCmd(),
		newFeatureCmd(),
		newEntitlementCmd(),
	)

	resolve := root.PersistentPreRunE
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if resolve != nil {
			if err := resolve(cmd, args); err != nil {
				return err
			}
		}
		if err := cmd.ValidateRequiredFlags(); err != nil {
			return err
		}
		if err := cmd.ValidateFlagGroups(); err != nil {
			return err
		}
		cmd.SetContext(markRunReached(cmd.Context()))
		return nil
	}
	return root
}
