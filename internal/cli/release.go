package cli

import "github.com/spf13/cobra"

// newReleaseCmd returns the command group release.
func newReleaseCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "release",
		Short: "Define the immutable releases a device type may run",
	}
	cmd.AddCommand(
		newCatalogCreateCmd("/releases", "Create a release from a JSON file, or stdin for -"),
		newCatalogListCmd("/releases", "List releases in the order of their names",
			catalogFilter{name: "type", usage: "Only releases of this device type"}),
		newCatalogShowCmd("/releases", "Show a release"),
		newCatalogDeleteCmd("/releases", "release", "Delete a release nothing refers to"),
	)
	return cmd
}
