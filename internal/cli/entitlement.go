package cli

import (
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

// entitlementPath is the path of the entitlement of a device for a feature,
// as the annotations of the commands on one name it.
const entitlementPath = "/devices/:did/entitlements/:feature"

// newEntitlementCmd returns the command group entitlement: the devices'
// rights to features on demand.
func newEntitlementCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "entitlement",
		Short: "Grant devices the right to a feature on demand, revoke it, and list the rights in force",
	}
	cmd.AddCommand(
		newEntitlementGrantCmd(),
		newEntitlementRevokeCmd(),
		newCatalogListCmd("/entitlements", "List the entitlements in force, in the order of their DIDs and then their features",
			catalogFilter{name: "did", usage: "Only the entitlements of this device"},
		),
	)
	return cmd
}

// newEntitlementGrantCmd returns `entitlement grant <did> <feature> [--until
// <date>]`: PUT /devices/:did/entitlements/:feature with until, the value of
// --until as it was given, or null without the flag. The fleet service
// checks it.
func newEntitlementGrantCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "grant <did> <feature>",
		Short: "Entitle a device to a feature, for good or until a date; replaces the entitlement it holds for it",
		Args:  cobra.ExactArgs(2),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPut,
			"path":   entitlementPath,
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{"until": nil}
			if f := cmd.Flags().Lookup("until"); f.Changed {
				body["until"] = f.Value.String()
			}
			return runRequest(cmd, http.MethodPut, entitlementOf(args[0], args[1]), nil, body)
		},
	}
	cmd.Flags().String("until", "", "When the entitlement ends: an RFC 3339 time, or a date such as 2030-01-31 for the end of that day in UTC")
	return cmd
}

// newEntitlementRevokeCmd returns `entitlement revoke <did> <feature>`:
// DELETE /devices/:did/entitlements/:feature. It takes back a grant, so it
// asks for no confirmation.
func newEntitlementRevokeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <did> <feature>",
		Short: "Take a device's entitlement to a feature back",
		Args:  cobra.ExactArgs(2),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodDelete,
			"path":   entitlementPath,
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRequest(cmd, http.MethodDelete, entitlementOf(args[0], args[1]), nil, nil)
		},
	}
}

// entitlementOf is the path of the entitlement of the device did for
// feature.
func entitlementOf(did, feature string) string {
	return "/devices/" + url.PathEscape(did) + "/entitlements/" + url.PathEscape(feature)
}
