package cli

import (
	"fmt"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// The two endpoints of a feature command, as its annotations name them: the
// feature of a fleet, and the feature of a device.
const (
	fleetFeaturePath  = "/fleets/:fleet/features/:feature"
	deviceFeaturePath = "/devices/:device/features/:feature"
)

// newFeatureCmd returns the command group feature: the features on demand
// an operator adds to a fleet or to a device, and removes again.
func newFeatureCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "feature",
		Short: "Add features on demand to a fleet or a device, and remove them",
	}
	cmd.AddCommand(newFeatureAddCmd(), newFeatureRemoveCmd())
	return cmd
}

// newFeatureAddCmd returns `feature add <feature> --fleet <fleet> | --device
// <did> [--prestage]`: PUT /fleets/:fleet/features/:feature or PUT
// /devices/:device/features/:feature with whether the feature is to be
// pre-staged. Neither or both of --fleet and --device is a usage error.
func newFeatureAddCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "add <feature>",
		Short: "Add a feature of the release in force to a fleet's members or to one device",
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":    "api_key",
			"method":  http.MethodPut,
			"path":    fleetFeaturePath,
			"or_path": deviceFeaturePath,
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := featurePath(cmd, args[0])
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			prestage, _ := cmd.Flags().GetBool("prestage")
			return runRequest(cmd, http.MethodPut, path, nil, map[string]any{"prestage": prestage})
		},
	}
	addFeatureTargetFlags(cmd, "add the feature to")
	cmd.Flags().Bool("prestage", false, "Install a feature with a signal before its signal turns on")
	return cmd
}

// newFeatureRemoveCmd returns `feature remove <feature> --fleet <fleet> |
// --device <did>`: DELETE /fleets/:fleet/features/:feature or DELETE
// /devices/:device/features/:feature. Neither or both of --fleet and
// --device is a usage error. It takes back an add, so it asks for no
// confirmation.
func newFeatureRemoveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remove <feature>",
		Short: "Take back the add of a feature to a fleet or to a device",
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":    "api_key",
			"method":  http.MethodDelete,
			"path":    fleetFeaturePath,
			"or_path": deviceFeaturePath,
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := featurePath(cmd, args[0])
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			return runRequest(cmd, http.MethodDelete, path, nil, nil)
		},
	}
	addFeatureTargetFlags(cmd, "remove the feature from")
	return cmd
}

// addFeatureTargetFlags gives cmd the flags --fleet and --device, of which a
// run takes exactly one; doing says what the command does to whom they name.
func addFeatureTargetFlags(cmd *cobra.Command, doing string) {
	cmd.Flags().String("fleet", "", "The fleet to "+doing+"; this or --device")
	cmd.Flags().String("device", "", "The DID of the device to "+doing+"; this or --fleet")
}

// featurePath returns the path of feature for the fleet --fleet names or
// the device --device names. Neither flag, or both, is a usage error naming
// them.
func featurePath(cmd *cobra.Command, feature string) (string, error) {
	fleet, _ := cmd.Flags().GetString("fleet")
	device, _ := cmd.Flags().GetString("device")
	switch {
	case fleet != "" && device == "":
		return "/fleets/" + url.PathEscape(fleet) + "/features/" + url.PathEscape(feature), nil
	case device != "" && fleet == "":
		return "/devices/" + url.PathEscape(device) + "/features/" + url.PathEscape(feature), nil
	}
	return "", newClientError(ErrorTypeUsage,
		fmt.Sprintf("%s needs exactly one of --fleet and --device", cmd.CommandPath()), nil)
}
