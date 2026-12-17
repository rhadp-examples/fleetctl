package device_test

// The OS image of a device: the app agent asks the host agent for the image
// of its desired state, the host agent checks, stages and boots it with the
// device's stand-ins for bootc, skopeo and systemctl, and the operator sees
// where the update stands.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/testutil"
)

// osRepository is the repository of the OS image of deviceType, as the
// cloud's device type names it.
const osRepository = "ghcr.io/ns/os"

// bootcWithSlots is a stand-in for bootc that keeps the host's three slots
// in files beside it, each a slot of bootc's status or `null`: `status`
// prints them, and `switch` stages the image the file `incoming` holds, as a
// pull of the reference would. It records its calls as the other stand-ins
// do.
const bootcWithSlots = `#!/bin/sh
dir=$(dirname "$0")
printf 'bootc %s\n' "$*" >>"$dir/.calls"
case "$1" in
status)
    printf '{"apiVersion":"org.containers.bootc/v1","kind":"BootcHost","status":{"booted":%s,"staged":%s,"rollback":%s,"rollbackQueued":false}}\n' \
        "$(cat "$dir/booted")" "$(cat "$dir/staged")" "$(cat "$dir/rollback")"
    ;;
switch)
    cp "$dir/incoming" "$dir/staged.new" && mv "$dir/staged.new" "$dir/staged"
    ;;
esac
`

// slotFile writes a slot of the stand-in for bootc: an image, or `null`.
func (d *device) slotFile(t *testing.T, name string, slot map[string]any) {
	t.Helper()
	raw, err := json.Marshal(slot)
	if err != nil {
		t.Fatalf("encode the slot %s: %v", name, err)
	}
	d.write(t, filepath.Join(d.HostStandIns, name), string(raw), 0o644)
}

// Reboot is what a reboot does to the slots of bootcWithSlots, the staged
// image is the booted one and the one that was booted is the rollback, and
// to the host's boot id, which is another one.
func (d *device) Reboot(t *testing.T) {
	t.Helper()
	d.NewBootID(t)
	for _, move := range [][2]string{{"booted", "rollback"}, {"staged", "booted"}} {
		if err := os.Rename(filepath.Join(d.HostStandIns, move[0]), filepath.Join(d.HostStandIns, move[1])); err != nil {
			t.Fatalf("reboot the stand-in for bootc: %v", err)
		}
	}
	d.write(t, filepath.Join(d.HostStandIns, "staged"), "null", 0o644)
}

// hostChanges returns the calls of the host's stand-ins that change
// something or look at an image: every call but the two a status takes.
func (d *device) hostChanges(t *testing.T) []string {
	t.Helper()
	var changes []string
	for _, call := range d.HostStandInCalls(t) {
		if call != "bootc status --json" && call != "systemctl is-active qm.service" {
			changes = append(changes, call)
		}
	}
	return changes
}

// shownOS is the OS part of a device's last inventory as `fleetctl device
// show` prints it.
type shownOS struct {
	Actual struct {
		OS struct {
			Booted   *struct{ Digest string } `json:"booted"`
			Rollback *struct{ Digest string } `json:"rollback"`
		} `json:"os"`
		OSUpdate *struct {
			State  string  `json:"state"`
			Digest *string `json:"digest"`
			Reason *string `json:"reason"`
		} `json:"os_update"`
	} `json:"actual"`
}

// ShowOS returns the OS part of a device as `fleetctl device show` prints it.
func (c *cloud) ShowOS(t *testing.T, did string) shownOS {
	t.Helper()
	var shown shownOS
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "device", "show", did), &shown)
	return shown
}

func TestAnOperatorAssignsAReleaseWithANewOSImageAndTheDeviceRebootsIntoItAndRefusesOneOfAnotherDeviceType(t *testing.T) {
	newDigest := "sha256:" + strings.Repeat("3", 64)
	foreignDigest := "sha256:" + strings.Repeat("4", 64)
	newImage := osRepository + "@" + newDigest
	foreignImage := osRepository + "@" + foreignDigest

	c := startCloud(t)
	osRelease := func(name, digest string) {
		c.create(t, "release", map[string]any{"name": name, "device_type": deviceType, "os_image_digest": digest, "apps": []map[string]any{}})
	}
	osRelease("r1", bootedDigest)
	c.CreateFleet(t, "r1")
	qmArgs := []string{"--ask-again-seconds", "1"}
	d, qm, _ := connectedDevice(t, c, qmArgs...)
	// The host's bootc keeps its slots, so that a staged image is in its
	// status and a reboot moves it; its skopeo reads the label of the
	// device's own type from every image but the foreign one.
	d.slotFile(t, "booted", bootcSlot(bootedImage, bootedDigest, bootedVersion))
	d.slotFile(t, "rollback", bootcSlot(rollbackImage, rollbackDigest, rollbackVersion))
	d.slotFile(t, "staged", nil)
	d.slotFile(t, "incoming", bootcSlot(osRepository, newDigest, "3.0"))
	d.SetBootc(t, bootcWithSlots)
	d.AnswerHostStandIn(t, "skopeo inspect", 0, `{"Labels":{"device.type":"`+deviceType+`"}}`)
	d.AnswerHostStandIn(t, "skopeo inspect --no-tags docker://"+foreignImage, 0, `{"Labels":{"device.type":"demo-b"}}`)
	takenIn(t, c, d.DID, reconcileLimit)

	// The operator creates a release with a new OS image, sets it and waits.
	osRelease("r2", newDigest)
	type ended struct {
		stdout, stderr string
		err            error
	}
	wait := make(chan ended, 1)
	go func() {
		cmd := exec.Command(built.fleetctl, "fleet", "set", fleetName, "--release", "r2", "--wait", "60",
			"--endpoint-url", c.Endpoint, "--ca-file", c.CAFile, "--api-key", c.Service.AdminToken)
		cmd.Env = testutil.FleetctlEnv(t.TempDir())
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		wait <- ended{stdout.String(), stderr.String(), err}
	}()

	// The reboot the host agent asks for ends both agents; the device comes
	// up with the staged image booted, and both start again.
	eventually(t, 30*time.Second, func() string {
		if calls := d.hostChanges(t); count(calls, "systemctl reboot") != 1 {
			return fmt.Sprintf("the host agent asked for no reboot: its stand-ins' record holds %v; the app agent's log:\n%s", calls, qm.Log())
		}
		return ""
	})
	qm.Stop(t)
	d.HostAgent.Stop(t)
	d.Reboot(t)
	host := d.StartHostAgent(t, "--post-boot-timeout-seconds", "10")
	qm = d.StartQM(t, append([]string{"--outcome-interval-seconds", "1"}, qmArgs...)...)

	var printed waited
	select {
	case w := <-wait:
		if w.err != nil {
			t.Fatalf("fleet set --release r2 --wait 60: %v: %s%s\nthe host agent's log:\n%s\nthe app agent's log:\n%s", w.err, w.stdout, w.stderr, host.Log(), qm.Log())
		}
		testutil.DecodeOneJSON(t, w.stdout, &printed)
	case <-time.After(70 * time.Second):
		t.Fatalf("fleet set --release r2 --wait 60 has not ended after 70 s; the host agent's log:\n%s\nthe app agent's log:\n%s", host.Log(), qm.Log())
	}
	if len(printed.Devices) != 1 || printed.Devices[0].DID != d.DID || !printed.Devices[0].Done {
		t.Fatalf("fleet set --release r2 --wait printed the devices %+v, want %s alone and done", printed.Devices, d.DID)
	}
	updates := map[string]string{}
	for _, update := range printed.Devices[0].Updates {
		updates[update.Target] = update.State
	}
	if want := map[string]string{"os": "updated"}; !reflect.DeepEqual(updates, want) {
		t.Fatalf("fleet set --release r2 --wait printed the updates %v, want %v", updates, want)
	}
	shown := c.ShowOS(t, d.DID)
	if a := shown.Actual; a.OS.Booted == nil || a.OS.Booted.Digest != newDigest || a.OS.Rollback == nil || a.OS.Rollback.Digest != bootedDigest ||
		a.OSUpdate == nil || a.OSUpdate.State != "updated" || text(a.OSUpdate.Digest) != newDigest {
		t.Errorf("fleetctl device show prints the OS %+v with the update %+v, want %s booted, %s as the rollback and Updated", a.OS, a.OSUpdate, newDigest, bootedDigest)
	}
	if got, want := d.hostChanges(t), []string{"skopeo inspect --no-tags docker://" + newImage, "bootc switch " + newImage, "systemctl reboot"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the host's stand-ins' record holds %v, want %v", got, want)
	}

	// A release whose OS image is built for another device type: the host
	// agent stages nothing, and the device runs on what it has booted.
	osRelease("r3", foreignDigest)
	if updates := c.SetAndWait(t, "r3", d.DID); !reflect.DeepEqual(updates, map[string]string{"os": "failed"}) {
		t.Fatalf("fleet set --release r3 --wait printed the updates %v, want the OS Failed; the host agent's log:\n%s", updates, host.Log())
	}
	shown = c.ShowOS(t, d.DID)
	if a := shown.Actual; a.OSUpdate == nil || a.OSUpdate.State != "failed" || text(a.OSUpdate.Reason) != "type-mismatch" || text(a.OSUpdate.Digest) != foreignDigest ||
		a.OS.Booted == nil || a.OS.Booted.Digest != newDigest {
		t.Errorf("fleetctl device show prints the OS %+v with the update %+v, want Failed for type-mismatch of %s and %s still booted", a.OS, a.OSUpdate, foreignDigest, newDigest)
	}
	for _, call := range d.hostChanges(t) {
		if strings.HasPrefix(call, "bootc switch "+foreignImage) || strings.HasPrefix(call, "bootc rollback") {
			t.Errorf("the host agent ran %q", call)
		}
	}
	noneDropped(t, c, qm)
}
