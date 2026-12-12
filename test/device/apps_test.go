package device_test

// The apps of a device as the fleet service shows them: the QM agent brings
// each app to the revision of its desired state, with the device's stand-ins
// for QM's podman and systemctl, and tells the fleet service where each app
// stands whenever that changes.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// appImage is the image of the app name pinned by a digest of 64 times the
// hexadecimal digit of.
func appImage(name, of string) string {
	return "quay.io/ns/" + name + "@sha256:" + strings.Repeat(of, 64)
}

// independentApp is an app of a release that the agent pulls as image and
// writes a unit for, restarted for a change, with one config file of this
// content at /etc/<name>/config.toml.
func independentApp(name, image, config string) map[string]any {
	return map[string]any{
		"name": name, "class": "independent", "activation": "restart", "image": image,
		"config_files": []map[string]any{{"path": "/etc/" + name + "/config.toml", "content": config}},
	}
}

// bakedApp is an app of a release that comes with the OS image, with one
// config file of this content at /etc/<name>/config.toml, activated as
// activation says: restart, reload or none.
func bakedApp(name, activation, config string) map[string]any {
	return map[string]any{
		"name": name, "class": "platform-bound", "activation": activation,
		"config_files": []map[string]any{{"path": "/etc/" + name + "/config.toml", "content": config}},
	}
}

// CreateReleaseOf has the operator create a release of deviceType with these
// apps, each an independentApp or a bakedApp, whose OS image has a digest of
// the character of.
func (c *cloud) CreateReleaseOf(t *testing.T, name, of string, apps ...map[string]any) {
	t.Helper()
	c.create(t, "release", map[string]any{
		"name": name, "device_type": deviceType, "os_image_digest": "sha256:" + strings.Repeat(of, 64), "apps": apps,
	})
}

// inspectCall is the call of the stand-in for podman with which the agent
// reads the digest and the revision label of image: what AnswerStandIn takes
// to answer it, with `<digest> <label>` as the output.
func inspectCall(image string) string {
	return `podman image inspect --format {{.Digest}} {{index .Labels "org.opencontainers.image.revision"}} ` + image
}

// FailHealthOf makes the health check fail for every app whose unit runs
// image, from now on: `podman healthcheck run <name>` exits 1 while
// <units-dir>/<name>.container names the image, and is answered as any other
// call when it names another. The call is recorded either way.
func (d *device) FailHealthOf(t *testing.T, image string) {
	t.Helper()
	listed := filepath.Join(d.StandIns, ".unhealthy")
	// The images listed before: none when this is the first.
	before, _ := os.ReadFile(listed)
	d.write(t, listed, string(before)+image+"\n", 0o644)
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1 $2" = "healthcheck run" ]; then
    while read -r image; do
        if grep -q -x -F "Image=$image" "%s/$3.container" 2>/dev/null; then
            printf '%%s\n' "podman $*" >>"$(dirname "$0")/.calls"
            echo unhealthy
            exit 1
        fi
    done <"%s"
fi
`, d.UnitsDir, listed) + strings.TrimPrefix(standIn, "#!/bin/sh\n")
	d.script(t, filepath.Join(d.StandIns, "podman"), script)
}

// shownApp is an app of a device's inventory as the fleet service holds it.
type shownApp struct {
	Name          string  `json:"name"`
	Class         string  `json:"class"`
	Revision      *string `json:"revision"`
	ImageDigest   *string `json:"image_digest"`
	ImageRevision *string `json:"image_revision"`
	ConfigDigest  *string `json:"config_digest"`
	UnitState     string  `json:"unit_state"`
	Health        string  `json:"health"`
	Update        *struct {
		State          string  `json:"state"`
		Reason         *string `json:"reason"`
		Revision       *string `json:"revision"`
		FailedRevision *string `json:"failed_revision"`
	} `json:"update"`

	// Keys are the keys of the entry as the device sent it, sorted.
	Keys []string `json:"-"`
}

// state is the state of the app's update, "" for an app without one.
func (a shownApp) state() string {
	if a.Update == nil {
		return ""
	}
	return a.Update.State
}

// App returns the app name of the device's last inventory, and whether the
// inventory lists it.
func (s shownDevice) App(t *testing.T, name string) (shownApp, bool) {
	t.Helper()
	entries, _ := s.Actual["apps"].([]any)
	for _, entry := range entries {
		fields, _ := entry.(map[string]any)
		if fields["name"] != name {
			continue
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatalf("encode the entry of %s: %v", name, err)
		}
		var app shownApp
		if err := json.Unmarshal(raw, &app); err != nil {
			t.Fatalf("the entry of %s, %s, is not an app's: %v", name, raw, err)
		}
		for key := range fields {
			app.Keys = append(app.Keys, key)
		}
		sort.Strings(app.Keys)
		return app, true
	}
	return shownApp{}, false
}

// text is what s points to, "<null>" for nil.
func text(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}

func TestTheFleetServiceShowsAnAppsUpdateStateWithin5sOfEachChangeOnTheDevice(t *testing.T) {
	const app = "ticker-extra"
	one, two, bad := appImage(app, "a"), appImage(app, "b"), appImage(app, "c")
	c := startCloud(t)
	baked := bakedApp("ticker", "reload", "message = \"fleet\"\n")
	c.CreateReleaseOf(t, "r1", "a", independentApp(app, one, "message = \"one\"\n"), baked)
	c.CreateReleaseOf(t, "r2", "a", independentApp(app, two, "message = \"two\"\n"), baked)
	c.CreateReleaseOf(t, "r3", "a", independentApp(app, bad, "message = \"three\"\n"), baked)
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c, "--health-timeout-seconds", "3")
	// The update the agent logged as number n for the app, in state.
	ended := func(n int, state string) logged {
		t.Helper()
		lines := qm.WaitCount(t, 20*time.Second, n, "app-update", map[string]any{"app": app})
		if got := lines[n-1].Fields["state"]; got != state {
			t.Fatalf("update %d of %s ended in %v, want %s; the agent's log:\n%s", n, app, got, state, qm.Log())
		}
		return lines[n-1]
	}
	// The device as the fleet service holds it once it shows the app in
	// state for revision, which must be within 5 s of the agent's line.
	shown := func(line logged, state, revision string) (shownDevice, shownApp) {
		t.Helper()
		var stored shownDevice
		var entry shownApp
		eventually(t, 5*time.Second, func() string {
			stored = c.Stored(t, d.DID)
			entry, _ = stored.App(t, app)
			if entry.Update == nil || entry.Update.State != state || text(entry.Update.Revision) != revision {
				return fmt.Sprintf("the fleet service shows %s as %+v, want its update %s for %s", app, stored.Actual["apps"], state, revision)
			}
			return ""
		})
		if took := time.Since(line.At); took > 5*time.Second {
			t.Errorf("the fleet service showed %s as %s %s after the agent logged it, want within 5 s", app, state, took)
		}
		return stored, entry
	}
	first := ended(1, "Updated")
	revisionOne, _ := first.Fields["revision"].(string)
	shown(first, "Updated", revisionOne)

	// A change of the image: the app ends on the new revision, and the fleet
	// service shows that with what the device read of the image and the unit.
	digestTwo := "sha256:" + strings.Repeat("2", 64)
	d.AnswerStandIn(t, inspectCall(two), 0, digestTwo+" 4f2a9c1")
	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r2")
	second := ended(2, "Updated")
	revisionTwo, _ := second.Fields["revision"].(string)
	if revisionTwo == "" || revisionTwo == revisionOne {
		t.Fatalf("the second update is for the revision %q, want another than the first, %q", revisionTwo, revisionOne)
	}
	stored, entry := shown(second, "Updated", revisionTwo)
	wantKeys := []string{"class", "config_digest", "health", "image_digest", "image_revision", "name", "revision", "unit_state", "update"}
	if !reflect.DeepEqual(entry.Keys, wantKeys) {
		t.Errorf("the entry of %s has the keys %v, want %v", app, entry.Keys, wantKeys)
	}
	if entry.Class != "independent" || text(entry.Revision) != revisionTwo || !strings.HasPrefix(text(entry.ConfigDigest), "sha256:") {
		t.Errorf("the entry is of the class %s at the revision %s with the config digest %s, want independent at %s with a digest",
			entry.Class, text(entry.Revision), text(entry.ConfigDigest), revisionTwo)
	}
	if text(entry.ImageDigest) != digestTwo || text(entry.ImageRevision) != "4f2a9c1" {
		t.Errorf("the entry names the image digest %s and the image revision %s, want what podman answers, %s and 4f2a9c1",
			text(entry.ImageDigest), text(entry.ImageRevision), digestTwo)
	}
	if entry.UnitState != "active" || entry.Health != "healthy" {
		t.Errorf("the entry names the unit state %q and the health %q, want active and healthy", entry.UnitState, entry.Health)
	}
	if entry.Update.Reason != nil || entry.Update.FailedRevision != nil {
		t.Errorf("the update has the reason %s and the failed revision %s, want neither", text(entry.Update.Reason), text(entry.Update.FailedRevision))
	}
	// The app of the OS image is listed beside it, at the revision of its
	// config.
	if ticker, listed := stored.App(t, "ticker"); !listed || ticker.Class != "platform-bound" || ticker.state() != "Updated" ||
		!reflect.DeepEqual(ticker.Keys, wantKeys) || text(ticker.Revision) != text(ticker.Update.Revision) {
		t.Errorf("the fleet service shows ticker as %+v (listed: %v), want platform-bound and Updated at its desired revision, with the keys %v",
			ticker, listed, wantKeys)
	}
	if stored.Actual["desired_change"] != float64(stored.Desired.Change) {
		t.Errorf("the inventory that shows the update names the desired change %v, want the desired state's, %d",
			stored.Actual["desired_change"], stored.Desired.Change)
	}

	// An image that is not healthy: the fleet service shows the app on its
	// way while the device waits for it, and then back on the revision before.
	d.FailHealthOf(t, bad)
	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r3")
	var states []string
	eventually(t, 20*time.Second, func() string {
		now, _ := c.Stored(t, d.DID).App(t, app)
		if state := now.state(); len(states) == 0 || states[len(states)-1] != state {
			states = append(states, state)
		}
		if now.state() != "RolledBack" {
			return fmt.Sprintf("the fleet service showed %s in the states %v, want RolledBack at the end", app, states)
		}
		return ""
	})
	third := ended(3, "RolledBack")
	revisionThree, _ := third.Fields["revision"].(string)
	_, entry = shown(third, "RolledBack", revisionThree)
	if len(states) < 2 || states[len(states)-2] != "Activating" {
		t.Errorf("the fleet service showed %s in the states %v, want Activating before RolledBack", app, states)
	}
	if text(entry.Revision) != revisionTwo || text(entry.Update.Reason) != "health-check-failed" || text(entry.Update.FailedRevision) != revisionThree {
		t.Errorf("the entry is at the revision %s after the update %+v, want at %s after health-check-failed of the failed revision %s",
			text(entry.Revision), *entry.Update, revisionTwo, revisionThree)
	}
	if text(entry.ImageDigest) != digestTwo {
		t.Errorf("the entry names the image digest %s, want the one of the revision that runs again, %s", text(entry.ImageDigest), digestTwo)
	}
	var checks int
	for _, call := range d.StandInCalls(t) {
		if call == "podman healthcheck run "+app {
			checks++
		}
	}
	if checks == 0 {
		t.Errorf("the stand-ins' record holds no health check of %s: %v", app, d.StandInCalls(t))
	}
}
