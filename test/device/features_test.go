package device_test

// The features of a device as the fleet service shows them: the app agent
// installs a feature when something calls for it, starts and stops it by the
// signal its release names for it, and asks the fleet service for one it
// does not have when that signal turns on.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// featureApp is a feature of a release: an app the agent pulls as image and
// writes a unit for when the feature is called for, which runs while the
// device holds signal, a name=value. With "" for the signal it is a feature
// that runs whenever it is installed.
func featureApp(name, image, signal string) map[string]any {
	feature := map[string]any{"name": name, "class": "feature-on-demand", "activation": "restart", "image": image}
	if signal != "" {
		feature["signal"] = signal
	}
	return feature
}

// shownFeature is a feature of a device's inventory as the fleet service
// holds it.
type shownFeature struct {
	Name      string  `json:"name"`
	State     string  `json:"state"`
	Reason    *string `json:"reason"`
	Signal    *string `json:"signal"`
	Revision  *string `json:"revision"`
	UnitState string  `json:"unit_state"`
}

// Feature returns the feature name of the device's last inventory, and
// whether the inventory lists it.
func (s shownDevice) Feature(t *testing.T, name string) (shownFeature, bool) {
	t.Helper()
	entries, _ := s.Actual["features"].([]any)
	for _, entry := range entries {
		fields, _ := entry.(map[string]any)
		if fields["name"] != name {
			continue
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatalf("encode the entry of %s: %v", name, err)
		}
		var feature shownFeature
		if err := json.Unmarshal(raw, &feature); err != nil {
			t.Fatalf("the entry of %s, %s, is not a feature's: %v", name, raw, err)
		}
		return feature, true
	}
	return shownFeature{}, false
}

// featureShown waits until the fleet service holds an inventory of the
// device that lists the feature name in the state want, for at most limit,
// and returns the device as `fleetctl device show` prints it then.
func featureShown(t *testing.T, c *cloud, d *device, qm *process, name, want string, limit time.Duration) shownDevice {
	t.Helper()
	eventually(t, limit, func() string {
		if feature, listed := c.Stored(t, d.DID).Feature(t, name); !listed || feature.State != want {
			return fmt.Sprintf("the fleet service shows %s as %+v (listed: %v), want %s; the stand-ins were called %v, and the agent's log is:\n%s",
				name, feature, listed, want, d.StandInCalls(t), qm.Log())
		}
		return ""
	})
	return c.Show(t, d.DID)
}

func TestADeviceAsksForAFeatureAnOperatorAddedWhenItsSignalTurnsOnAndInstallsAndStartsIt(t *testing.T) {
	const feature, signal = "trailer-view", "hitch=coupled"
	image := appImage(feature, "f")
	c := startCloud(t)
	c.CreateReleaseOf(t, "r0", featureApp(feature, image, signal))
	c.CreateFleet(t, "r0")
	d, qm, _ := connectedDevice(t, c, "--poll-interval-seconds", "1", "--health-timeout-seconds", "3")
	takenIn(t, c, d.DID, reconcileLimit)

	// The operator adds the feature without pre-staging it: the device
	// takes the desired state in, and nothing of the feature is brought to
	// it while its signal is off.
	c.Fleetctl(t, "feature", "add", feature, "--device", d.DID)
	added := takenIn(t, c, d.DID, reconcileLimit)
	if listed, ok := added.Feature(t, feature); ok {
		t.Errorf("before its signal turned on the device lists the feature as %+v, want no entry", listed)
	}
	if calls := d.StandInCalls(t); count(calls, "podman pull "+image) != 0 {
		t.Fatalf("before its signal turned on the stand-ins' record holds a pull of the feature: %v", calls)
	}

	// The signal turns on: the device asks, is granted the feature, pulls
	// and starts it, and says so.
	d.Set(t, signal)
	shown := featureShown(t, c, d, qm, feature, "active", 30*time.Second)
	if listed, _ := shown.Feature(t, feature); listed.State != "active" || text(listed.Signal) != signal {
		t.Errorf("fleetctl device show prints the feature as %+v, want Active with the signal %s", listed, signal)
	}
	calls := d.StandInCalls(t)
	for call, want := range map[string]int{
		"podman pull " + image:                    1,
		"systemctl start " + feature + ".service": 1,
	} {
		if got := count(calls, call); got != want {
			t.Errorf("the stand-ins' record holds %q %d times, want %d: %v", call, got, want, calls)
		}
	}
	noneDropped(t, c, qm)
}

func TestAnEntitledFeatureIsStagedStartsOnItsSignalWithoutTheBrokerAndIsDeletedOnceTheEntitlementIsRevoked(t *testing.T) {
	const feature, signal = "ticker-ondemand", "accessory=connected"
	image := appImage(feature, "d")
	start, stop := "systemctl start "+feature+".service", "systemctl stop "+feature+".service"
	c := startCloud(t)
	c.CreateReleaseOf(t, "r0", featureApp(feature, image, signal))
	c.CreateFleet(t, "r0")
	d, qm, _ := connectedDevice(t, c, "--poll-interval-seconds", "1", "--health-timeout-seconds", "3", "--retry-cap-seconds", "2")
	if first := takenIn(t, c, d.DID, reconcileLimit); first.Desired.UpdateMode != "automatic" {
		t.Fatalf("the device's update mode is %s, want automatic", first.Desired.UpdateMode)
	}
	unit := filepath.Join(d.UnitsDir, feature+".container")

	// The operator grants the feature: the device pulls it, writes its unit
	// and does not start it.
	c.Fleetctl(t, "entitlement", "grant", d.DID, feature)
	shown := featureShown(t, c, d, qm, feature, "staged", 30*time.Second)
	if listed, _ := shown.Feature(t, feature); listed.State != "staged" || text(listed.Signal) != signal {
		t.Errorf("fleetctl device show prints the feature as %+v, want Staged with the signal %s", listed, signal)
	}
	calls := d.StandInCalls(t)
	if pulls, starts := count(calls, "podman pull "+image), count(calls, start); pulls != 1 || starts != 0 {
		t.Fatalf("the stand-ins' record of the staged feature holds %d pulls and %d starts, want 1 and 0: %v", pulls, starts, calls)
	}
	if _, err := os.Stat(unit); err != nil {
		t.Fatalf("the unit of the staged feature: %v", err)
	}

	// Without a connection to the fleet service the signal starts it.
	c.Broker.Stop(t)
	qm.Wait(t, 10*time.Second, "broker-unreachable", nil)
	d.Set(t, signal)
	eventually(t, 10*time.Second, func() string {
		if calls := d.StandInCalls(t); count(calls, start) == 0 {
			return fmt.Sprintf("with the broker stopped the stand-ins' record holds no %q: %v; the agent's log is:\n%s", start, calls, qm.Log())
		}
		return ""
	})

	// The device says so once it is connected again.
	c.Broker.Start(t)
	shown = featureShown(t, c, d, qm, feature, "active", 30*time.Second)
	if listed, _ := shown.Feature(t, feature); listed.State != "active" {
		t.Errorf("fleetctl device show prints the feature as %+v, want Active", listed)
	}
	if calls := d.StandInCalls(t); count(calls, start) != 1 || count(calls, stop) != 0 {
		t.Errorf("the stand-ins' record of the running feature holds %d starts and %d stops, want 1 and 0: %v", count(calls, start), count(calls, stop), calls)
	}

	// The operator revokes the entitlement: nothing of the feature stays on
	// the device. Its signal is still on and its release still lists it, so
	// the device may list it as one it is not entitled to.
	c.Fleetctl(t, "entitlement", "revoke", d.DID, feature)
	gone := func(s shownDevice) string {
		if listed, ok := s.Feature(t, feature); ok && (listed.State != "not-entitled" || listed.Revision != nil || listed.UnitState != "") {
			return fmt.Sprintf("the device lists the feature as %+v, want no installed feature", listed)
		}
		return ""
	}
	eventually(t, 30*time.Second, func() string {
		if missing := gone(c.Stored(t, d.DID)); missing != "" {
			return fmt.Sprintf("%s; the stand-ins were called %v, and the agent's log is:\n%s", missing, d.StandInCalls(t), qm.Log())
		}
		return ""
	})
	if missing := gone(c.Show(t, d.DID)); missing != "" {
		t.Errorf("fleetctl device show: %s", missing)
	}
	calls = d.StandInCalls(t)
	for _, call := range []string{stop, "podman rmi " + image, "podman volume rm " + feature + "-data"} {
		if got := count(calls, call); got != 1 {
			t.Errorf("the stand-ins' record holds %q %d times after the revoke, want once: %v", call, got, calls)
		}
	}
	if _, err := os.Stat(unit); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the unit %s after the revoke: %v, want it gone", unit, err)
	}
	if dropped := c.Log.With(map[string]any{"event": "message-dropped"}); len(dropped) != 0 {
		t.Errorf("the fleet service dropped messages: %v", dropped)
	}
}
