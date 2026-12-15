package device_test

// What a connected device tells the fleet service of itself: the app agent's
// inventory, with what the host agent answered it, as the operator reads it
// with the built fleetctl.

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/uplink"
)

// inventoryLimit is how long a device has, from its connection or from a
// change on it, until the fleet service holds an inventory that says so.
const inventoryLimit = 5 * time.Second

// unknownLimit is how long a device has, from the moment something stops
// answering on it, until the fleet service holds an inventory that says so.
const unknownLimit = 10 * time.Second

// standInOS is the OS part of the inventory of a device with the stand-in
// for bootc of newDevice.
func standInOS() map[string]any {
	return map[string]any{
		"booted":   map[string]any{"image": bootedImage, "digest": bootedDigest, "version": bootedVersion},
		"staged":   nil,
		"rollback": map[string]any{"image": rollbackImage, "digest": rollbackDigest, "version": rollbackVersion},
	}
}

// unknownPart is a part of the inventory that the device could not read.
func unknownPart(reason string) map[string]any {
	return map[string]any{"state": "unknown", "reason": reason}
}

// knownSignals is the signals part of an inventory that holds values.
func knownSignals(values map[string]any) map[string]any {
	return map[string]any{"state": "known", "values": values}
}

// sentAt reads the time an inventory names as the one it was sent at, and
// fails the test when it is no RFC 3339 time in UTC.
func sentAt(t *testing.T, inventory map[string]any) time.Time {
	t.Helper()
	text, _ := inventory["sent_at"].(string)
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || !strings.HasSuffix(text, "Z") {
		t.Fatalf("the inventory's sent_at is %v, want an RFC 3339 time in UTC", inventory["sent_at"])
	}
	return at
}

// differs says how the parts of an inventory that the host agent told differ
// from what is wanted, or "" when they do not.
func differs(inventory map[string]any, os map[string]any, qm string, signals map[string]any) string {
	if inventory == nil {
		return "the fleet service holds no inventory of the device"
	}
	var wrong []string
	if !reflect.DeepEqual(inventory["os"], any(os)) {
		wrong = append(wrong, fmt.Sprintf("os is %v, want %v", inventory["os"], os))
	}
	if inventory["qm"] != qm {
		wrong = append(wrong, fmt.Sprintf("qm is %v, want %s", inventory["qm"], qm))
	}
	if !reflect.DeepEqual(inventory["signals"], any(signals)) {
		wrong = append(wrong, fmt.Sprintf("signals is %v, want %v", inventory["signals"], signals))
	}
	return strings.Join(wrong, "; ")
}

// withoutSentAt is an inventory's content: everything but the time it was
// sent at.
func withoutSentAt(inventory map[string]any) map[string]any {
	content := map[string]any{}
	for key, value := range inventory {
		if key != "sent_at" {
			content[key] = value
		}
	}
	return content
}

func TestAConnectedDeviceSendsItsInventoryOnConnectingAndWithin5sOfAChangedSignal(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c)
	connected := qm.Events("connected", nil)[0].At

	var first shownDevice
	eventually(t, inventoryLimit, func() string {
		first = c.Show(t, d.DID)
		return differs(first.Actual, standInOS(), "running", knownSignals(map[string]any{}))
	})
	if first.LastSeen == nil || first.LastSeen.Sub(connected) > inventoryLimit {
		t.Errorf("the first inventory arrived at %v, want within %s of the connection at %s", first.LastSeen, inventoryLimit, connected)
	}
	var keys []string
	for key := range first.Actual {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	want := []string{"apps", "changes", "desired_change", "did", "features", "metrics", "os", "os_update", "qm", "sent_at", "signals", "update_mode"}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("the inventory has the keys %v, want %v", keys, want)
	}
	if first.Actual["did"] != d.DID {
		t.Errorf("the inventory's did is %v, want %s", first.Actual["did"], d.DID)
	}
	if sent := sentAt(t, first.Actual); sent.Before(qm.Started) || sent.After(time.Now()) {
		t.Errorf("the inventory was sent at %s, want a time since the app agent started at %s", sent, qm.Started)
	}
	// A device that took no desired state in yet names none, and one that
	// has, which it does on connecting, names that one.
	if change := first.Actual["desired_change"]; (change != float64(0) && change != float64(first.Desired.Change)) || first.Actual["update_mode"] != "automatic" {
		t.Errorf("the inventory names the desired change %v and the update mode %v, want 0 or the device's, %d, and automatic",
			change, first.Actual["update_mode"], first.Desired.Change)
	}
	for _, list := range []string{"apps", "changes", "features"} {
		if got, _ := json.Marshal(first.Actual[list]); string(got) != "[]" {
			t.Errorf("the inventory's %s is %s, want an empty list", list, got)
		}
	}
	if first.State != "online" {
		t.Errorf("the device that reported is %s, want Online", first.State)
	}

	d.Set(t, "accessory=connected")
	set := time.Now()
	var changed shownDevice
	eventually(t, inventoryLimit, func() string {
		changed = c.Show(t, d.DID)
		return differs(changed.Actual, standInOS(), "running", knownSignals(map[string]any{"accessory": "connected"}))
	})
	if sent := sentAt(t, changed.Actual); !sent.After(sentAt(t, first.Actual)) || sent.Sub(set) > inventoryLimit {
		t.Errorf("the inventory with the changed signal was sent at %s, want after the first and within %s of the change at %s", sent, inventoryLimit, set)
	}
	if changed.Actual["did"] != d.DID {
		t.Errorf("the inventory's did is %v, want %s", changed.Actual["did"], d.DID)
	}

	// What bootc and systemctl say next is in an inventory as soon.
	d.SetBootc(t, printing(bootcStatus(bootcSlot(bootedImage, bootedDigest, bootedVersion), nil, nil)))
	d.SetSystemctl(t, "#!/bin/sh\necho inactive\nexit 3\n")
	os := standInOS()
	os["rollback"] = nil
	eventually(t, inventoryLimit, func() string {
		return differs(c.Show(t, d.DID).Actual, os, "stopped", knownSignals(map[string]any{"accessory": "connected"}))
	})
}

func TestAConnectedDeviceSendsItsInventoryAgainAtItsIntervalWhileNothingChanges(t *testing.T) {
	const interval = 2 * time.Second
	c := startCloud(t)
	d, _, _ := connectedDevice(t, c, "--inventory-interval-seconds", "2")
	var last map[string]any
	eventually(t, inventoryLimit, func() string {
		last = c.Stored(t, d.DID).Actual
		return differs(last, standInOS(), "running", knownSignals(map[string]any{}))
	})
	// The desired state the device takes in on connecting changes its
	// inventory once; from then on nothing does.
	last = takenIn(t, c, d.DID, inventoryLimit).Actual

	// Every report that arrives within 7 s, read often enough to miss none.
	var reports []map[string]any
	for end := time.Now().Add(7 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		now := c.Stored(t, d.DID).Actual
		if now["sent_at"] != last["sent_at"] {
			reports = append(reports, now)
			last = now
		}
	}
	if len(reports) != 3 && len(reports) != 4 {
		t.Fatalf("%d reports arrived within 7 s, want 3 or 4 with one every %s", len(reports), interval)
	}
	for i, report := range reports {
		if !reflect.DeepEqual(withoutSentAt(report), withoutSentAt(reports[0])) {
			t.Errorf("report %d is %v, want the content of the first, %v", i+1, report, reports[0])
		}
		if i == 0 {
			continue
		}
		gap := sentAt(t, report).Sub(sentAt(t, reports[i-1]))
		if off := gap - interval; off < -500*time.Millisecond || off > 500*time.Millisecond {
			t.Errorf("report %d was sent %s after the one before it, want %s", i+1, gap, interval)
		}
	}
}

func TestADeviceReportsAsUnknownWhatItsHostAgentOrItsDeviceStateServiceDoesNotAnswer(t *testing.T) {
	c := startCloud(t)
	// A host agent that was silent is asked again after a second, so that
	// the test does not wait ten for the device to be whole again.
	d, _, _ := connectedDevice(t, c, "--ask-again-seconds", "1")
	d.Set(t, "accessory=connected")
	signals := knownSignals(map[string]any{"accessory": "connected"})
	eventually(t, inventoryLimit, func() string {
		return differs(c.Show(t, d.DID).Actual, standInOS(), "running", signals)
	})

	if code := d.HostAgent.Stop(t); code != 0 {
		t.Fatalf("the host agent ended on SIGTERM with the exit code %d, want 0", code)
	}
	silent := unknownPart("host-agent-unreachable")
	var shown shownDevice
	eventually(t, unknownLimit, func() string {
		shown = c.Show(t, d.DID)
		return differs(shown.Actual, silent, "unknown", silent)
	})
	if shown.State != "online" {
		t.Errorf("the device whose host agent is silent is %s, want Online", shown.State)
	}
	if shown.Actual["did"] != d.DID {
		t.Errorf("the inventory's did is %v, want %s", shown.Actual["did"], d.DID)
	}

	// With its host agent back the device is whole again, and without the
	// device-state service only the signals are missing.
	d.StartHostAgent(t)
	eventually(t, unknownLimit, func() string {
		return differs(c.Show(t, d.DID).Actual, standInOS(), "running", signals)
	})
	if code := d.DeviceState.Stop(t); code != 0 {
		t.Fatalf("the device-state service ended on SIGTERM with the exit code %d, want 0", code)
	}
	eventually(t, unknownLimit, func() string {
		shown = c.Show(t, d.DID)
		return differs(shown.Actual, standInOS(), "running", unknownPart("device-state-unavailable"))
	})
	if shown.State != "online" {
		t.Errorf("the device whose device-state service is away is %s, want Online", shown.State)
	}
}

// An inventory the broker did not take is owed: the device must not wait for
// its next interval to send it.
func TestADeviceSendsAnInventoryTheBrokerDidNotTakeAgainAfter5s(t *testing.T) {
	c := startCloud(t)
	c.CreateRelease(t, "r1", "a")
	c.CreateFleet(t, "r1")
	withTheSignal := func(p devicePacket) bool {
		var inventory struct {
			Signals struct {
				Values map[string]string `json:"values"`
			} `json:"signals"`
		}
		return !p.Subscribe && p.Message.Type == uplink.Notification &&
			json.Unmarshal(p.Message.Payload, &inventory) == nil && inventory.Signals.Values["accessory"] == "connected"
	}
	// The inventory interval is its default, 60 s.
	d, qm, between := deviceBehind(t, c, func(b *brokerBetween) { b.Refuse(withTheSignal) })

	d.Set(t, "accessory=connected")
	notSent := qm.Wait(t, inventoryLimit, "inventory-not-sent", map[string]any{"did": d.DID})
	if notSent.Fields["level"] != "warn" || notSent.Fields["reason"] == nil {
		t.Errorf("the line %s, want the level warn and a reason", notSent.Text)
	}
	if stored := c.Stored(t, d.DID); differs(stored.Actual, standInOS(), "running", knownSignals(map[string]any{"accessory": "connected"})) == "" {
		t.Fatalf("the fleet service holds the inventory the broker in between refused")
	}

	eventually(t, 10*time.Second, func() string {
		return differs(c.Stored(t, d.DID).Actual, standInOS(), "running", knownSignals(map[string]any{"accessory": "connected"}))
	})
	sent := between.Sent(withTheSignal)
	if len(sent) != 2 {
		t.Fatalf("the device sent the inventory with the changed signal %d times, want twice: the one that was refused and the one after it; its log:\n%s", len(sent), qm.Log())
	}
	if waited := sent[1].At.Sub(notSent.At); waited < 4*time.Second || waited > 8*time.Second {
		t.Errorf("the device sent the inventory again %s after the broker did not take it, want after 5 s", waited)
	}
	if n := len(qm.Events("connected", nil)); n != 1 {
		t.Errorf("the device logged connected %d times, want once: an inventory that was not taken does not end the connection", n)
	}
}
