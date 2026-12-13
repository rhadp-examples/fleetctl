package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/apierr"
)

// noRelease is the value of --release that clears a fleet's release.
const noRelease = "none"

// The bounds of --wait, in seconds.
const (
	minWaitSeconds = 1
	maxWaitSeconds = 3600
)

// newFleetCmd returns the command group fleet.
func newFleetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fleet",
		Short: "Group devices of one type and give them a release, an update mode, config values and a metrics setting",
	}
	cmd.AddCommand(
		newCatalogCreateCmd("/fleets", "Create a fleet from a JSON file, or stdin for -"),
		newCatalogListCmd("/fleets", "List fleets in the order of their names"),
		newCatalogShowCmd("/fleets", "Show a fleet"),
		newFleetSetCmd(),
		newFleetMetricsCmd(),
		newUpdateNowCmd("fleet", "name", "/fleets",
			"Nudge every member of a fleet to reconcile now, and print what became of each nudge"),
		newCatalogDeleteCmd("/fleets", "fleet", "Delete a fleet; its members are left in no fleet"),
	)
	return cmd
}

// newFleetSetCmd returns `fleet set <name>`: PATCH /fleets/:name with the
// parts of the fleet its flags name, and nothing else. With --wait and a
// changed release it then waits until every member of the fleet shows a
// desired state worked out under the change's number and rests there
// (listedDevice.waited).
func newFleetSetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set <name>",
		Short: "Change the release, update mode, selector or config values of a fleet",
		Long: "Change the parts of a fleet the flags name; each replaces that part alone.\n\n" +
			"--selector and --value are repeatable, and the pairs given are the whole new selector or\n" +
			"the whole new config values. With --wait <seconds> and --release, wait at most that long\n" +
			"until every member of the fleet has taken the change in and rests: it never reported, or\n" +
			"is Offline and was not Activating an OS image when it last reported (such a member is away\n" +
			"for the reboot), or its report names the change of its desired state, every app's update in it\n" +
			"is Updated, RolledBack, Failed, Blocked, AwaitingApproval or Denied, and its OS update is one of\n" +
			"these but Blocked. Each member is printed with did, state, desired_release, done and\n" +
			"updates: the updates of its OS image, as the target os, and of its apps, each as\n" +
			"{target, state, reason}.",
		Args: cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPatch,
			"path":   "/fleets/:name",
		},
		RunE: runFleetSet,
	}
	cmd.Flags().String("release", "", "The release of the fleet's members, or none to clear it")
	cmd.Flags().String("update-mode", "", "How the fleet's members take an update: automatic or safe")
	cmd.Flags().StringArray("selector", nil, "A label k=v a member must have (repeatable; the pairs given are the whole selector)")
	cmd.Flags().Bool("no-selector", false, "Clear the selector, so that every device of the fleet's type is a member")
	cmd.Flags().StringArray("value", nil, "A config value k=v (repeatable; the pairs given are all the config values)")
	cmd.Flags().Bool("no-values", false, "Clear the config values")
	cmd.Flags().Int("wait", 0, "With --release, wait up to this many seconds (1-3600) until every member has taken the change in and rests")
	return cmd
}

// runFleetSet is the run of `fleet set`: it checks --wait and builds the body
// before any request, sends the change, and waits when --wait asks for it and
// the release changed.
func runFleetSet(cmd *cobra.Command, args []string) error {
	name := args[0]
	flags := cmd.Flags()
	waitSeconds := 0
	if flags.Changed("wait") {
		waitSeconds, _ = flags.GetInt("wait")
		if waitSeconds < minWaitSeconds || waitSeconds > maxWaitSeconds {
			return apikit.CLIHandleError(cmd, newClientError(ErrorTypeUsage,
				fmt.Sprintf("invalid --wait %d: want whole seconds from %d to %d", waitSeconds, minWaitSeconds, maxWaitSeconds), nil))
		}
	}
	body, err := fleetSetBody(cmd)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}

	client, err := ClientFromCmd(cmd)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	path := "/fleets/" + url.PathEscape(name)
	answer, err := client.Do(cmd.Context(), http.MethodPatch, path, nil, body)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	if waitSeconds == 0 || !flags.Changed("release") {
		return apikit.CLIPrintResult(cmd, answer)
	}

	change, err := answerChange(answer, path)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	deadline := time.Now().Add(time.Duration(waitSeconds) * time.Second)
	devices, done, err := waitForDevices(cmd.Context(), client, url.Values{"fleet": {name}}, change, deadline)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	if !done {
		return printWaitTimeout(cmd, fmt.Sprintf(
			"%d of %d members of fleet %q, as last listed, had taken change %d in and come to rest when %d s ran out; the change stays accepted",
			countDone(devices), len(devices), name, change, waitSeconds), devices)
	}
	return apikit.CLIPrintResult(cmd, map[string]any{"fleet": answer, "devices": devices})
}

// fleetSetBody returns the body of `fleet set`: one member for each part of
// the fleet a flag names. No flag that changes a part, a flag together with
// the one that clears the same part, or a pair that is not k=v is a usage
// error.
func fleetSetBody(cmd *cobra.Command) (map[string]any, error) {
	flags := cmd.Flags()
	body := map[string]any{}
	if flags.Changed("release") {
		release, _ := flags.GetString("release")
		if release == noRelease {
			body["release"] = nil
		} else {
			body["release"] = release
		}
	}
	if flags.Changed("update-mode") {
		mode, _ := flags.GetString("update-mode")
		body["update_mode"] = mode
	}
	for _, part := range []struct{ field, pairs, clear string }{
		{"selector", "selector", "no-selector"},
		{"config_values", "value", "no-values"},
	} {
		pairs, _ := flags.GetStringArray(part.pairs)
		clear, _ := flags.GetBool(part.clear)
		switch {
		case len(pairs) > 0 && clear:
			return nil, newClientError(ErrorTypeUsage,
				fmt.Sprintf("--%s and --%s contradict each other; give one of them", part.pairs, part.clear), nil)
		case clear:
			body[part.field] = map[string]string{}
		case len(pairs) > 0:
			m := make(map[string]string, len(pairs))
			for _, pair := range pairs {
				k, v, ok := strings.Cut(pair, "=")
				if !ok || k == "" {
					return nil, newClientError(ErrorTypeUsage,
						fmt.Sprintf("invalid --%s %q: want k=v", part.pairs, pair), nil)
				}
				m[k] = v
			}
			body[part.field] = m
		}
	}
	if len(body) == 0 {
		return nil, newClientError(ErrorTypeUsage,
			"fleet set needs at least one of --release, --update-mode, --selector, --no-selector, --value or --no-values", nil)
	}
	return body, nil
}

// answerChange returns the change number of the answer to the change of path.
// An answer without one is the fleet service's fault.
func answerChange(answer any, path string) (int64, error) {
	object, _ := answer.(map[string]any)
	change, ok := object["change"].(float64)
	if !ok {
		return 0, &APIError{Code: http.StatusInternalServerError, ErrorType: apierr.TypeFor(http.StatusInternalServerError),
			Message: fmt.Sprintf("the answer to PATCH %s carries no change number", path)}
	}
	return int64(change), nil
}
