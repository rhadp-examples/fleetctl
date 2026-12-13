package device_test

// The metrics setting of a fleet and of a device as an operator switches it
// with fleetctl: it reaches the QM agent with the desired state, the agent
// takes it in, switches the collection in QM and reports where it stands,
// a wait of fleetctl returns on that, and switching it starts, stops or
// restarts no app.

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/testutil"
)

// keptUnitStates is what the stand-in for QM's systemctl runs before it
// answers from its table: it keeps the state of each unit of Performance
// Co-Pilot in a file beside it, active after a start or a restart and
// inactive after a stop, and answers is-active from it, as QM's systemd
// does for a unit that starts at once. Each start of a unit that is not
// active, and each restart, gives the unit's run a new id, which it answers
// the question for the unit's InvocationID with. Every call is recorded as
// any other.
const keptUnitStates = `dir=$(dirname "$0")
case "$1" in
start | restart | stop | is-active | show)
    for unit; do :; done
    case "$unit" in
    pmcd.service | pmlogger.service)
        case "$1" in
        start | restart)
            if [ "$1" = restart ] || [ "$(cat "$dir/.state-$unit" 2>/dev/null)" != active ]; then
                echo $(($(cat "$dir/.invocation-$unit" 2>/dev/null || echo 0) + 1)) >"$dir/.invocation-$unit"
            fi
            echo active >"$dir/.state-$unit"
            ;;
        stop) echo inactive >"$dir/.state-$unit" ;;
        show)
            if [ "$2" = --property=InvocationID ]; then
                printf '%s\n' "systemctl $*" >>"$dir/.calls"
                cat "$dir/.invocation-$unit" 2>/dev/null
                exit 0
            fi
            ;;
        is-active)
            printf '%s\n' "systemctl $*" >>"$dir/.calls"
            state=$(cat "$dir/.state-$unit" 2>/dev/null || echo inactive)
            echo "$state"
            [ "$state" = active ]
            exit
            ;;
        esac
        ;;
    esac
    ;;
esac
`

// KeepPCPUnitStates makes the device's stand-in for QM's systemctl keep the
// states of Performance Co-Pilot's units across the starts and stops it is
// called for (keptUnitStates). Both units are inactive until the first
// start.
func (d *device) KeepPCPUnitStates(t *testing.T) {
	t.Helper()
	shebang, rest, _ := strings.Cut(standIn(t), "\n")
	d.script(t, filepath.Join(d.StandIns, "systemctl"), shebang+"\n"+keptUnitStates+rest)
}

// metricsWaitLimit bounds one run of fleetctl that waits up to 60 s.
const metricsWaitLimit = 75 * time.Second

// FleetctlWaiting is Fleetctl for a command that waits: it runs the built
// fleetctl for at most metricsWaitLimit and returns its stdout, its exit
// code and how long it ran, without failing the test on the code.
func (c *cloud) FleetctlWaiting(t *testing.T, args ...string) (string, int, time.Duration) {
	t.Helper()
	args = append(args, "--endpoint-url", c.Endpoint, "--ca-file", c.CAFile, "--api-key", c.Service.AdminToken)
	began := time.Now()
	stdout, stderr, exit := testutil.Run(t, built.fleetctl, testutil.FleetctlEnv(t.TempDir()), nil, metricsWaitLimit, args...)
	took := time.Since(began)
	if exit != 0 {
		t.Logf("fleetctl %s: exit %d: %s", strings.Join(args[:len(args)-6], " "), exit, stderr)
	}
	return stdout, exit, took
}

// metricsSetting is a metrics setting as the fleet service shows it.
type metricsSetting struct {
	Enabled         bool  `json:"enabled"`
	IntervalSeconds int64 `json:"interval_seconds"`
}

// shownMetrics is a device as `fleetctl device show` prints it, as far as
// its metrics go: its own setting, null for none, its desired state with
// the setting it is given, and its last inventory.
type shownMetrics struct {
	MetricsOverride *metricsSetting `json:"metrics_override"`
	Desired         struct {
		Change  int64           `json:"change"`
		Metrics *metricsSetting `json:"metrics"`
	} `json:"desired"`
	Actual map[string]any `json:"actual"`
}

// showMetrics returns the device as `fleetctl device show` prints it.
func showMetrics(t *testing.T, c *cloud, did string) shownMetrics {
	t.Helper()
	var shown shownMetrics
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "device", "show", did), &shown)
	return shown
}

// reportsAtLeast waits until the fleet service holds an inventory of the
// device that names its desired state's change or a later one, for at most
// limit.
func reportsAtLeast(t *testing.T, c *cloud, did string, limit time.Duration) {
	t.Helper()
	eventually(t, limit, func() string {
		stored := c.Stored(t, did)
		reported, _ := stored.Actual["desired_change"].(float64)
		if stored.Desired.Change == 0 || int64(reported) < stored.Desired.Change {
			return fmt.Sprintf("the device reports the desired change %v, want %d or later", stored.Actual["desired_change"], stored.Desired.Change)
		}
		return ""
	})
}

// tookTheDesiredStateIn fails the test when actual, the device's inventory
// after what, lists a change of the kind desired-state: one the agent did not
// take in.
func tookTheDesiredStateIn(t *testing.T, after string, actual map[string]any) {
	t.Helper()
	changes, _ := actual["changes"].([]any)
	for _, change := range changes {
		if fields, _ := change.(map[string]any); fields["kind"] == "desired-state" {
			t.Errorf("%s the inventory lists the change %v: the agent did not take the desired state in", after, fields)
		}
	}
}

// appSwitches returns the calls of calls that stop, start or restart an app:
// those of Performance Co-Pilot's units, which the agent switches for the
// metrics, are no app's.
func appSwitches(calls []string) []string {
	var switched []string
	for _, call := range calls {
		if strings.HasSuffix(call, " pmcd.service") || strings.HasSuffix(call, " pmlogger.service") {
			continue
		}
		for _, verb := range []string{"systemctl start ", "systemctl stop ", "systemctl restart ", "podman start ", "podman stop ", "podman restart "} {
			if strings.HasPrefix(call, verb) {
				switched = append(switched, call)
			}
		}
	}
	return switched
}

func TestAnOperatorSwitchesMetricsOnForAFleetOffForOneDeviceAndBackWithoutAnAppRestarting(t *testing.T) {
	c := startCloud(t)
	c.CreateRelease(t, "r1", "a")
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c, "--health-timeout-seconds", "3")
	d.KeepPCPUnitStates(t)
	takenIn(t, c, d.DID, reconcileLimit)
	// The app's first activation has settled before the record is read, so
	// that a restart after it can only come of switching metrics.
	qm.Wait(t, 20*time.Second, "app-update", map[string]any{"app": "gateway", "state": "Updated"})
	before := len(d.StandInCalls(t))

	// The operator switches collection on for the fleet at 5 s: the device
	// takes the desired state with the setting in and reports it.
	c.Fleetctl(t, "fleet", "metrics", "enable", fleetName, "--interval", "5")
	reportsAtLeast(t, c, d.DID, 30*time.Second)
	enabled := showMetrics(t, c, d.DID)
	if enabled.Desired.Metrics == nil || *enabled.Desired.Metrics != (metricsSetting{true, 5}) {
		t.Errorf("after the enable fleetctl device show prints desired.metrics %+v, want on at 5 s", enabled.Desired.Metrics)
	}
	if reported, _ := enabled.Actual["desired_change"].(float64); int64(reported) < enabled.Desired.Change {
		t.Errorf("after the enable the inventory names the change %v, want %d or later", enabled.Actual["desired_change"], enabled.Desired.Change)
	}
	tookTheDesiredStateIn(t, "after the enable", enabled.Actual)

	// The operator switches it off for the one device.
	c.Fleetctl(t, "device", "metrics", "disable", d.DID)
	disabled := showMetrics(t, c, d.DID)
	if disabled.MetricsOverride == nil || *disabled.MetricsOverride != (metricsSetting{false, 10}) {
		t.Errorf("after the disable fleetctl device show prints metrics_override %+v, want off at 10 s", disabled.MetricsOverride)
	}
	if disabled.Desired.Metrics == nil || disabled.Desired.Metrics.Enabled {
		t.Errorf("after the disable fleetctl device show prints desired.metrics %+v, want off", disabled.Desired.Metrics)
	}
	if disabled.Desired.Change <= enabled.Desired.Change {
		t.Errorf("after the disable the desired change is %d, want one after %d", disabled.Desired.Change, enabled.Desired.Change)
	}
	reportsAtLeast(t, c, d.DID, 30*time.Second)
	tookTheDesiredStateIn(t, "after the disable", showMetrics(t, c, d.DID).Actual)

	// The operator clears the override: the device follows its fleet again.
	c.Fleetctl(t, "device", "metrics", "clear", d.DID)
	cleared := showMetrics(t, c, d.DID)
	if cleared.MetricsOverride != nil {
		t.Errorf("after the clear fleetctl device show prints metrics_override %+v, want null", *cleared.MetricsOverride)
	}
	if cleared.Desired.Metrics == nil || *cleared.Desired.Metrics != (metricsSetting{true, 5}) {
		t.Errorf("after the clear fleetctl device show prints desired.metrics %+v, want on at 5 s, the fleet's", cleared.Desired.Metrics)
	}
	reportsAtLeast(t, c, d.DID, 30*time.Second)

	if switched := appSwitches(d.StandInCalls(t)[before:]); len(switched) != 0 {
		t.Errorf("switching metrics stopped, started or restarted an app: %v", switched)
	}
	noneDropped(t, c, qm)
}

// metricsWaited is what a metrics command with --wait prints of a device:
// whether the wait is done with it, and its entry metrics.qm.
type metricsWaited struct {
	DID     string         `json:"did"`
	Done    bool           `json:"done"`
	Metrics map[string]any `json:"metrics"`
}

// collectionEntry is the entry metrics.qm of a collection in state, with
// its interval and its reason, nil for null.
func collectionEntry(state string, interval any, reason any) map[string]any {
	return map[string]any{"state": state, "interval_seconds": interval, "reason": reason}
}

// pcpSwitches returns the calls of calls that start, restart or stop a unit
// of Performance Co-Pilot, leaving out the looks at one: whether it is
// active, and whether QM's systemd has loaded it.
func pcpSwitches(calls []string) []string {
	var switched []string
	for _, call := range calls {
		if strings.HasPrefix(call, "systemctl is-active ") || strings.HasPrefix(call, "systemctl show ") {
			continue
		}
		if strings.HasSuffix(call, " pmcd.service") || strings.HasSuffix(call, " pmlogger.service") {
			switched = append(switched, call)
		}
	}
	return switched
}

func TestAnOperatorSwitchesCollectionOnToAnotherIntervalAndOffAndWaitsForEach(t *testing.T) {
	const app = "ticker-extra"
	c := startCloud(t)
	c.CreateReleaseOf(t, "r1", independentApp(app, appImage(app, "a"), "message = \"one\"\n"))
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c, "--health-timeout-seconds", "3")
	d.KeepPCPUnitStates(t)
	takenIn(t, c, d.DID, reconcileLimit)
	// The app runs before the operator switches anything.
	qm.Wait(t, 20*time.Second, "app-update", map[string]any{"app": app, "state": "Updated"})
	before := len(d.StandInCalls(t))

	for _, step := range []struct {
		args []string
		want map[string]any
	}{
		{[]string{"enable", d.DID, "--interval", "5"}, collectionEntry("Active", float64(5), nil)},
		{[]string{"enable", d.DID, "--interval", "2"}, collectionEntry("Active", float64(2), nil)},
		{[]string{"disable", d.DID}, collectionEntry("Inactive", nil, nil)},
	} {
		command := "fleetctl device metrics " + strings.Join(step.args, " ") + " --wait 60"
		stdout, exit, took := c.FleetctlWaiting(t, append(append([]string{"device", "metrics"}, step.args...), "--wait", "60")...)
		if exit != 0 || took > 60*time.Second {
			t.Fatalf("%s exited %d after %s, want 0 within 60 s; it printed %s", command, exit, took.Round(time.Millisecond), stdout)
		}
		var printed struct {
			Devices []metricsWaited `json:"devices"`
		}
		testutil.DecodeOneJSON(t, stdout, &printed)
		if len(printed.Devices) != 1 || printed.Devices[0].DID != d.DID || !printed.Devices[0].Done ||
			!reflect.DeepEqual(printed.Devices[0].Metrics, step.want) {
			t.Errorf("%s printed the devices %+v, want %s done with the metrics %v", command, printed.Devices, d.DID, step.want)
		}
	}

	calls := d.StandInCalls(t)[before:]
	want := []string{
		"systemctl start --no-block pmcd.service", "systemctl start --no-block pmlogger.service",
		"systemctl restart --no-block pmlogger.service",
		"systemctl stop pmlogger.service", "systemctl stop pmcd.service",
	}
	if switched := pcpSwitches(calls); !reflect.DeepEqual(switched, want) {
		t.Errorf("the stand-ins were told %v of Performance Co-Pilot's units, want %v", switched, want)
	}
	// Every inventory lists the app with what it reads of QM: its image, its
	// unit and its health. Nothing else is asked of it, and nothing changes
	// it.
	looks := []string{
		inspectCall(appImage(app, "a")),
		"systemctl is-active " + app + ".service",
		"podman healthcheck run " + app,
	}
	for _, call := range calls {
		if strings.Contains(call, app) && !slices.Contains(looks, call) {
			t.Errorf("the stand-ins were called for %s after the first command began with %q, which is no look at it", app, call)
		}
	}
	if switched := appSwitches(calls); len(switched) != 0 {
		t.Errorf("switching metrics stopped, started or restarted an app: %v", switched)
	}

	shown := showMetrics(t, c, d.DID)
	entry, _ := json.Marshal(shown.Actual["metrics"])
	if want, _ := json.Marshal(map[string]any{"qm": collectionEntry("Inactive", nil, nil)}); string(entry) != string(want) {
		t.Errorf("fleetctl device show prints actual.metrics %s, want %s", entry, want)
	}
	noneDropped(t, c, qm)
}
