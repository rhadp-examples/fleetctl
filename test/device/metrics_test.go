package device_test

// The metrics setting of a fleet and of a device as an operator switches it
// with fleetctl: it reaches the QM agent with the desired state, the agent
// takes it in, and switching it starts, stops or restarts no app.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/testutil"
)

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
