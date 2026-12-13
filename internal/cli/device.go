package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// newDeviceCmd returns the command group device.
func newDeviceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "device",
		Short: "List and show devices, label them, override their release, update mode or metrics setting, and update them now",
	}
	show := newCatalogShowCmd("/devices", "Show a device with its desired state and, as actual, its last report")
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
		newDeviceMetricsCmd(),
		newUpdateNowCmd("device", "did", "/devices",
			"Nudge a device to reconcile now, and print what became of the nudge"),
		del,
	)
	return cmd
}

// newDeviceListCmd returns `device list`: GET /devices with the filters
// --fleet, --type, --label (repeatable) and --state, and --limit and
// --cursor, each sent only when given.
func newDeviceListCmd() *cobra.Command {
	return newCatalogListCmd("/devices", "List devices in the order of their DIDs; the filters given must all match",
		catalogFilter{name: "fleet", usage: "Only the members of this fleet"},
		catalogFilter{name: "type", usage: "Only devices of this device type"},
		catalogFilter{name: "label", usage: "Only devices with this label k=v (repeatable)", repeatable: true},
		catalogFilter{name: "state", usage: "Only devices in this state: Enrolled, Online or Offline"},
	)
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

// The bounds of --ttl and --wait of an update on demand, in seconds, which
// are the fleet service's, and the wait of an update that names none.
const (
	minUpdateTTLSeconds      = 1
	maxUpdateTTLSeconds      = 86400
	minUpdateWaitSeconds     = 1
	maxUpdateWaitSeconds     = 300
	defaultUpdateWaitSeconds = 10
)

// newUpdateNowCmd returns `<noun> update <arg> --now [--force] [--ttl n]
// [--wait n]`: POST <collection>/:<arg>/update with the time-to-live of the
// nudges and the longest wait for their responses, each sent only when
// given, and with force true only with --force. It is the update on demand
// of a device and of a fleet, which differ in what they name. Without --now,
// and with a --ttl or a --wait outside its bounds, it is a usage error, and
// nothing is sent.
func newUpdateNowCmd(noun, arg, collection, short string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "update <" + arg + "> --now",
		Short: short,
		Long: short + ".\n\n" +
			"The fleet service sends each device a nudge that lives --ttl seconds, and answers once every\n" +
			"device has acknowledged its nudge or the nudge has expired, after --wait seconds at the\n" +
			"latest. Each device is printed as Acknowledged, as Expired, or as Sent when it had not\n" +
			"answered a nudge that still lives when the wait ended.\n\n" +
			"With --force every device nudged activates the changes of its desired state that it holds\n" +
			"back in safe mode, or would hold back, without the operator's and without its own approval;\n" +
			"a change an operator denied stays denied. --force needs the permission approvals:force, and\n" +
			"every forced change is recorded in the audit log.",
		Args: cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPost,
			"path":   collection + "/:" + arg + "/update",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()
			if now, _ := flags.GetBool("now"); !now {
				return apikit.CLIHandleError(cmd, newClientError(ErrorTypeUsage,
					noun+" update needs --now: an update is sent at once or not at all", nil))
			}
			body := map[string]any{}
			if force, _ := flags.GetBool("force"); force {
				body["force"] = true
			}
			wait := defaultUpdateWaitSeconds
			for _, f := range []struct {
				flag, field string
				least, most int
			}{
				{"ttl", "ttl_seconds", minUpdateTTLSeconds, maxUpdateTTLSeconds},
				{"wait", "wait_seconds", minUpdateWaitSeconds, maxUpdateWaitSeconds},
			} {
				if !flags.Changed(f.flag) {
					continue
				}
				seconds, _ := flags.GetInt(f.flag)
				if seconds < f.least || seconds > f.most {
					return apikit.CLIHandleError(cmd, newClientError(ErrorTypeUsage,
						fmt.Sprintf("invalid --%s %d: want whole seconds from %d to %d", f.flag, seconds, f.least, f.most), nil))
				}
				body[f.field] = seconds
				if f.flag == "wait" {
					wait = seconds
				}
			}

			client, err := ClientFromCmd(cmd)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			// The fleet service answers when the wait is over, which may be
			// later than a request gets otherwise.
			limit := time.Duration(wait)*time.Second + requestTimeout
			result, err := client.DoWithin(cmd.Context(), limit, http.MethodPost,
				collection+"/"+url.PathEscape(args[0])+"/update", nil, body)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			return apikit.CLIPrintResult(cmd, result)
		},
	}
	cmd.Flags().Bool("now", false, "Send the nudges now; the command does nothing without it")
	cmd.Flags().Bool("force", false, "Activate the changes held back in safe mode without either approval; needs approvals:force")
	cmd.Flags().Int("ttl", 0, "How many seconds each nudge lives (1-86400; 300 when left out)")
	cmd.Flags().Int("wait", 0, "Wait up to this many seconds (1-300; 10 when left out) for the devices to acknowledge")
	return cmd
}
