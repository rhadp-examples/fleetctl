package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rhadp/fleetctl/internal/devicestate"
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
			return runMetricsChange(cmd, "device", args[0], http.MethodDelete, "/devices/"+url.PathEscape(args[0])+"/metrics", nil)
		},
	}
	addWaitFlag(clear)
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
	interval := new(decimalInt)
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
				seconds := int(*interval)
				if seconds < minMetricsInterval || seconds > maxMetricsInterval {
					return apikit.CLIHandleError(cmd, newClientError(ErrorTypeUsage,
						fmt.Sprintf("invalid --interval %d: want whole seconds from %d to %d", seconds, minMetricsInterval, maxMetricsInterval), nil))
				}
				body["interval_seconds"] = seconds
			}
			return runMetricsChange(cmd, noun, args[0], http.MethodPut, collection+"/"+url.PathEscape(args[0])+"/metrics", body)
		},
	}
	if enable {
		cmd.Flags().Var(interval, "interval", "Sample every this many seconds (1-10; 10 when left out)")
	}
	addWaitFlag(cmd)
	return cmd
}

// decimalInt is the value of a flag that takes a whole number written in
// decimal only: pflag's own int reads "010" as 8 and "0x5" as 5, which a
// number of seconds is not.
type decimalInt int64

func (n *decimalInt) String() string { return strconv.FormatInt(int64(*n), 10) }

func (n *decimalInt) Type() string { return "int" }

func (n *decimalInt) Set(s string) error {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return errors.New("not a whole number in decimal")
	}
	*n = decimalInt(v)
	return nil
}

// addWaitFlag gives the metrics command cmd its flag --wait.
func addWaitFlag(cmd *cobra.Command) {
	cmd.Flags().Int("wait", 0, "Wait up to this many seconds (1-3600) until every device concerned is done: it never "+
		"reported or is offline, or its report names the change of its desired state and its metrics collection in QM "+
		"as active, inactive or failed")
}

// runMetricsChange sends the change method of path with body, nil for none,
// for the fleet or the device (noun) name, and prints the answer. With
// --wait, checked before the request, it then reads the devices the change
// concerns, the fleet's members or the one device, once a second until each
// is done (devicestate.Listed.MetricsWaited) and prints {noun: answer, "devices":
// [...]}, or, when the seconds run out first, the timeout envelope with the
// devices of the last whole pass and exit code 1; the change stays accepted.
func runMetricsChange(cmd *cobra.Command, noun, name, method, path string, body any) error {
	waitSeconds, err := waitFlag(cmd)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	client, err := ClientFromCmd(cmd)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	answer, err := client.Do(cmd.Context(), method, path, nil, body)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	if waitSeconds == 0 {
		if answer == nil {
			answer = map[string]any{}
		}
		return apikit.CLIPrintResult(cmd, answer)
	}

	change, err := answerChange(answer, method, path)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	read := func(ctx context.Context) ([]devicestate.Listed, error) { return readDevice(ctx, client, name) }
	if noun == "fleet" {
		read = func(ctx context.Context) ([]devicestate.Listed, error) {
			return listDevices(ctx, client, url.Values{"fleet": {name}})
		}
	}
	deadline := time.Now().Add(time.Duration(waitSeconds) * time.Second)
	devices, done, unreachable, err := waitForMetrics(cmd.Context(), read, change, deadline)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	if !done {
		message := fmt.Sprintf("device %q, as last read, had not reported where its metrics collection stands under change %d when %d s ran out%s; the change stays accepted",
			name, change, waitSeconds, ranOutWhile(unreachable))
		if noun == "fleet" {
			n := 0
			for _, d := range devices {
				if d.Done {
					n++
				}
			}
			message = fmt.Sprintf("%d of %d members of fleet %q, as last listed, had reported where their metrics collection stands under change %d when %d s ran out%s; the change stays accepted",
				n, len(devices), name, change, waitSeconds, ranOutWhile(unreachable))
		}
		return printWaitTimeout(cmd, message, devices)
	}
	return apikit.CLIPrintResult(cmd, map[string]any{noun: answer, "devices": devices})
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
