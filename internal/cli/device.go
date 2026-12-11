package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// newDeviceCmd returns the command group device.
func newDeviceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "device",
		Short: "List and show devices, label them and override their release or update mode",
	}
	show := newCatalogShowCmd("/devices", "Show a device with its desired state")
	show.Use = "show <did>"
	show.Annotations["path"] = "/devices/:did"
	del := newCatalogDeleteCmd("/devices", "device", "Delete a device")
	del.Use = "delete <did>"
	del.Annotations["path"] = "/devices/:did"
	cmd.AddCommand(
		newDeviceListCmd(),
		show,
		newDeviceLabelCmd(),
		newDeviceOverrideCmd(),
		del,
	)
	return cmd
}

// newDeviceListCmd returns `device list`: GET /devices with the filters
// --fleet, --type, --label (repeatable) and --state, and --limit and
// --cursor, each sent only when given.
func newDeviceListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List devices in the order of their DIDs; the filters given must all match",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodGet,
			"path":   "/devices",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			q := url.Values{}
			for _, name := range []string{"fleet", "type", "state", "cursor"} {
				if flags.Changed(name) {
					v, _ := flags.GetString(name)
					q.Set(name, v)
				}
			}
			if flags.Changed("label") {
				labels, _ := flags.GetStringArray("label")
				q["label"] = labels
			}
			if flags.Changed("limit") {
				limit, _ := flags.GetInt("limit")
				q.Set("limit", strconv.Itoa(limit))
			}
			return runRequest(cmd, http.MethodGet, "/devices", q, nil)
		},
	}
	cmd.Flags().String("fleet", "", "Only the members of this fleet")
	cmd.Flags().String("type", "", "Only devices of this device type")
	cmd.Flags().StringArray("label", nil, "Only devices with this label k=v (repeatable)")
	cmd.Flags().String("state", "", "Only devices in this state")
	cmd.Flags().Int("limit", 0, "Most items to return (1-1000; the fleet service's default when left out)")
	cmd.Flags().String("cursor", "", "Continue after the page that returned this next_cursor")
	return cmd
}

// newDeviceLabelCmd returns `device label <did> k=v|k- ...`: PATCH
// /devices/:did/labels with each k=v as the label's new value and each k- as
// null, which removes the label. Any other argument is a usage error.
func newDeviceLabelCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "label <did> k=v|k- ...",
		Short: "Set (k=v) or remove (k-) labels of a device; the others stay",
		Args:  cobra.MinimumNArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPatch,
			"path":   "/devices/:did/labels",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := labelChanges(args[1:])
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			return runRequest(cmd, http.MethodPatch, "/devices/"+url.PathEscape(args[0])+"/labels", nil, body)
		},
	}
}

// labelChanges returns the body of `device label` for its label arguments:
// k=v sets k to v, k- removes k (null). No argument, or one of another form,
// is a usage error naming it.
func labelChanges(changes []string) (map[string]any, error) {
	if len(changes) == 0 {
		return nil, newClientError(ErrorTypeUsage, "device label needs at least one label change, k=v or k-", nil)
	}
	body := make(map[string]any, len(changes))
	for _, change := range changes {
		if k, v, ok := strings.Cut(change, "="); ok && k != "" {
			body[k] = v
			continue
		}
		if k, ok := strings.CutSuffix(change, "-"); ok && k != "" && !strings.Contains(k, "=") {
			body[k] = nil
			continue
		}
		return nil, newClientError(ErrorTypeUsage,
			fmt.Sprintf("invalid label change %q: want k=v to set a label or k- to remove it", change), nil)
	}
	return body, nil
}

// newDeviceOverrideCmd returns the command group `device override`.
func newDeviceOverrideCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "override",
		Short: "Set or clear the release and update mode of one device, which win over its fleet's",
	}
	cmd.AddCommand(newDeviceOverrideSetCmd(), newDeviceOverrideClearCmd())
	return cmd
}

// newDeviceOverrideSetCmd returns `device override set <did> [--release r]
// [--update-mode m]`: PUT /devices/:did/override with the parts given, which
// replace the device's override as a whole. Neither flag is a usage error.
func newDeviceOverrideSetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set <did>",
		Short: "Replace the override of a device with the release and update mode given",
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPut,
			"path":   "/devices/:did/override",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{}
			if cmd.Flags().Changed("release") {
				body["release"], _ = cmd.Flags().GetString("release")
			}
			if cmd.Flags().Changed("update-mode") {
				body["update_mode"], _ = cmd.Flags().GetString("update-mode")
			}
			if len(body) == 0 {
				return apikit.CLIHandleError(cmd, newClientError(ErrorTypeUsage,
					"device override set needs --release, --update-mode or both", nil))
			}
			return runRequest(cmd, http.MethodPut, "/devices/"+url.PathEscape(args[0])+"/override", nil, body)
		},
	}
	cmd.Flags().String("release", "", "The release the device runs whatever its fleet says")
	cmd.Flags().String("update-mode", "", "How the device takes an update whatever its fleet says: automatic or safe")
	return cmd
}

// newDeviceOverrideClearCmd returns `device override clear <did>`: DELETE
// /devices/:did/override.
func newDeviceOverrideClearCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "clear <did>",
		Short: "Clear the override of a device, so that its fleet's settings apply again",
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodDelete,
			"path":   "/devices/:did/override",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRequest(cmd, http.MethodDelete, "/devices/"+url.PathEscape(args[0])+"/override", nil, nil)
		},
	}
}
