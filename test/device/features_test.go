package device_test

// The features of a device as the fleet service shows them: the QM agent
// installs a feature when something calls for it, starts and stops it by the
// signal its release names for it, and asks the fleet service for one it
// does not have when that signal turns on.

import (
	"encoding/json"
	"fmt"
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
	shown := featureShown(t, c, d, qm, feature, "Active", 30*time.Second)
	if listed, _ := shown.Feature(t, feature); listed.State != "Active" || text(listed.Signal) != signal {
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
