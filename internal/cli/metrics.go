package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// The bounds of --interval, the sampling interval of a metrics setting, in
// seconds, which are the fleet service's.
const (
	minMetricsInterval = 1
	maxMetricsInterval = 10
)

// The tools the metrics commands are offered as, through the MCP server:
// one that sets the metrics of a fleet or of a device, enabled or not, and
// one that clears a device's own setting.
const (
	metricsSetTool   = "metrics_set"
	metricsClearTool = "metrics_clear"
)

// newFleetMetricsCmd returns the command group `fleet metrics`.
func newFleetMetricsCmd() *cobra.Command {
	cmd := newMetricsGroup("Switch the recording of resource metrics in QM on or off for every member of a fleet")
	cmd.AddCommand(
		newMetricsSetCmd("fleet", "/fleets", "/fleets/:fleet/metrics", true,
			"Record resource metrics in QM on every member of a fleet, sampled every --interval seconds"),
		newMetricsSetCmd("fleet", "/fleets", "/fleets/:fleet/metrics", false,
			"Record no resource metrics on the members of a fleet"),
	)
	return cmd
}

// newDeviceMetricsCmd returns the command group `device metrics`.
func newDeviceMetricsCmd() *cobra.Command {
	cmd := newMetricsGroup("Switch the recording of resource metrics in QM on or off for one device, whatever its fleet says")
	clear := &cobra.Command{
		Use:   "clear <did>",
		Short: "Clear the metrics setting of a device, so that its fleet's applies again",
		Args:  exactlyOne("did"),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodDelete,
			"path":   "/devices/:did/metrics",
			"tool":   metricsClearTool,
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRequest(cmd, http.MethodDelete, "/devices/"+url.PathEscape(args[0])+"/metrics", nil, nil)
		},
	}
	cmd.AddCommand(
		newMetricsSetCmd("device", "/devices", "/devices/:device/metrics", true,
			"Record resource metrics in QM on one device, sampled every --interval seconds, whatever its fleet says"),
		newMetricsSetCmd("device", "/devices", "/devices/:device/metrics", false,
			"Record no resource metrics on one device, whatever its fleet says"),
		clear,
	)
	return cmd
}

// newMetricsGroup returns a command group metrics with the description
// short. A flag one of its commands does not take, such as --interval given
// to disable, is a usage error that names the command and the flag.
func newMetricsGroup(short string) *cobra.Command {
	cmd := &cobra.Command{Use: "metrics", Short: short}
	cmd.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		if flag, ok := strings.CutPrefix(err.Error(), "unknown flag: "); ok {
			return fmt.Errorf("%s takes no %s", commandWords(c), flag)
		}
		return err
	})
	return cmd
}

// commandWords returns the words of c below fleetctl's root, such as
// "fleet metrics disable".
func commandWords(c *cobra.Command) string {
	return strings.TrimPrefix(c.CommandPath(), c.Root().Name()+" ")
}

// newMetricsSetCmd returns `<noun> metrics enable <arg> [--interval n]`, or
// `<noun> metrics disable <arg>` when enable is false: PUT
// <collection>/<arg>/metrics with enabled, and with interval_seconds when
// --interval is given. path is the endpoint as the command's annotations name
// it, which is the one of the tool metrics_set it shares. An --interval that
// is not from 1 to 10 is a usage error, and disable takes none.
func newMetricsSetCmd(noun, collection, path string, enable bool, short string) *cobra.Command {
	verb, arg := "disable", "fleet"
	if enable {
		verb = "enable"
	}
	if noun == "device" {
		arg = "did"
	}
	cmd := &cobra.Command{
		Use:   verb + " <" + arg + ">",
		Short: short,
		Args:  exactlyOne(arg),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPut,
			"path":   path,
			"tool":   metricsSetTool,
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{"enabled": enable}
			if enable && cmd.Flags().Changed("interval") {
				seconds, _ := cmd.Flags().GetInt("interval")
				if seconds < minMetricsInterval || seconds > maxMetricsInterval {
					return apikit.CLIHandleError(cmd, newClientError(ErrorTypeUsage,
						fmt.Sprintf("invalid --interval %d: want whole seconds from %d to %d", seconds, minMetricsInterval, maxMetricsInterval), nil))
				}
				body["interval_seconds"] = seconds
			}
			return runRequest(cmd, http.MethodPut, collection+"/"+url.PathEscape(args[0])+"/metrics", nil, body)
		},
	}
	if enable {
		cmd.Flags().Int("interval", 0, "Sample every this many seconds (1-10; 10 when left out)")
	}
	return cmd
}

// exactlyOne returns the check of a command's arguments that takes exactly
// one, the <arg>, and names it in its error.
func exactlyOne(arg string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return fmt.Errorf("%s takes exactly one <%s>, got %d arguments", commandWords(cmd), arg, len(args))
		}
		return nil
	}
}
