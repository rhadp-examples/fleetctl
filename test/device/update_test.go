package device_test

// An update on demand: the operator has the fleet service nudge a device, or
// a fleet's members, with the built fleetctl, and the device acknowledges
// the nudge and reconciles at once.

import (
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/testutil"
)

// nudgeOutcome is one device of what `fleetctl device update --now` and `fleetctl
// fleet update --now` print: what became of its nudge.
type nudgeOutcome struct {
	DID   string `json:"did"`
	State string `json:"state"`
}

// UpdateNow has the operator update the device or the fleet name on demand,
// with `fleetctl <kind> update <name> --now` and more after it, and returns
// the nudges it prints, which must be all it prints, and how long it took.
func (c *cloud) UpdateNow(t *testing.T, kind, name string, more ...string) ([]nudgeOutcome, time.Duration) {
	t.Helper()
	began := time.Now()
	stdout := c.Fleetctl(t, append([]string{kind, "update", name, "--now"}, more...)...)
	took := time.Since(began)
	var printed map[string][]nudgeOutcome
	testutil.DecodeOneJSON(t, stdout, &printed)
	if len(printed) != 1 || printed["nudges"] == nil {
		t.Fatalf("fleetctl %s update %s --now printed %s, want an object of nudges alone, an array", kind, name, stdout)
	}
	return printed["nudges"], took
}

// serviceStatus is what `fleetctl status` prints.
type serviceStatus struct {
	Broker  string `json:"broker"`
	Devices struct {
		Online   int `json:"online"`
		Offline  int `json:"offline"`
		Enrolled int `json:"enrolled"`
	} `json:"devices"`
}

// Status returns what `fleetctl status` prints.
func (c *cloud) Status(t *testing.T) serviceStatus {
	t.Helper()
	var status serviceStatus
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "status"), &status)
	return status
}

// audited returns the resources of the entries of action that `fleetctl
// audit list` prints, newest first.
func (c *cloud) audited(t *testing.T, action string) []string {
	t.Helper()
	var listed struct {
		Items []struct {
			Action   string `json:"action"`
			Resource string `json:"resource"`
		} `json:"items"`
	}
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "audit", "list", "--limit", "1000"), &listed)
	var resources []string
	for _, e := range listed.Items {
		if e.Action == action {
			resources = append(resources, e.Resource)
		}
	}
	return resources
}

func TestAnUpdateOnDemandIsAcknowledgedByAConnectedDeviceWhichReconcilesAtOnce(t *testing.T) {
	// The fleet service sends no nudge of its own, so that what the device
	// learns it learns from the operator's.
	c := startCloudWith(t, fleetdtest.Config{NoNudges: true})
	c.CreateRelease(t, "r1", "a")
	c.CreateRelease(t, "r2", "b")
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c)
	first := takenIn(t, c, d.DID, reconcileLimit)
	if status := c.Status(t); status.Broker != "connected" || status.Devices.Online != 1 {
		t.Errorf("fleetctl status prints %+v, want the broker connected and one device online", status)
	}

	// The device is not told of the change, and its own interval is 15 min.
	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r2")
	want := c.Stored(t, d.DID).Desired.Change
	if want <= first.Desired.Change {
		t.Fatalf("the change of the fleet's release left the desired change at %d", want)
	}

	began := time.Now()
	nudges, took := c.UpdateNow(t, "device", d.DID)
	if len(nudges) != 1 || nudges[0] != (nudgeOutcome{d.DID, "Acknowledged"}) {
		t.Errorf("fleetctl device update --now printed the nudges %v, want %s Acknowledged alone", nudges, d.DID)
	}
	if took > 10*time.Second {
		t.Errorf("fleetctl device update --now took %s, want the acknowledgement within 10 s", took)
	}
	second := takenIn(t, c, d.DID, reconcileLimit)
	if second.Desired.Change != want || second.LastSeen == nil || second.LastSeen.Before(began) {
		t.Errorf("the device reports the change %d in an inventory of %v, want %d in one younger than the update's start, %s",
			second.Desired.Change, second.LastSeen, want, began)
	}
	if got := qm.Events("nudged", nil); len(got) != 1 {
		t.Errorf("the device was nudged %d times, want once, by the update; its log:\n%s", len(got), qm.Log())
	}
	if got := c.audited(t, "device.update"); len(got) != 1 || got[0] != "devices/"+d.DID {
		t.Errorf("the audit log holds device.update for %v, want for devices/%s alone", got, d.DID)
	}

	// The fleet's update reaches the same device, as its one member, with
	// the times the operator gives.
	nudges, took = c.UpdateNow(t, "fleet", fleetName, "--ttl", "30", "--wait", "5")
	if len(nudges) != 1 || nudges[0] != (nudgeOutcome{d.DID, "Acknowledged"}) || took > 5*time.Second {
		t.Errorf("fleetctl fleet update --now printed the nudges %v after %s, want %s Acknowledged alone within 5 s", nudges, took, d.DID)
	}
	qm.WaitCount(t, 5*time.Second, 2, "nudged", nil)
	if got := c.audited(t, "fleet.update"); len(got) != 1 || got[0] != "fleets/"+fleetName {
		t.Errorf("the audit log holds fleet.update for %v, want for fleets/%s alone", got, fleetName)
	}
	noneDropped(t, c, qm)
}
