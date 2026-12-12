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

	"github.com/txsvc/fleetctl/internal/catalog"
	"github.com/txsvc/fleetctl/internal/fleets"
	"github.com/txsvc/fleetctl/internal/testutil"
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
        if grep -q -x -F "Image=$image" %s/"$3.container" 2>/dev/null; then
            printf '%%s\n' "podman $*" >>"$(dirname "$0")/.calls"
            echo unhealthy
            exit 1
        fi
    done <%s
fi
`, shellQuoted(d.UnitsDir), shellQuoted(listed)) + strings.TrimPrefix(standIn(t), "#!/bin/sh\n")
	d.script(t, filepath.Join(d.StandIns, "podman"), script)
}

// shellQuoted is text as one word of a shell script, whatever it holds: in
// single quotes, with each single quote of its own closed around.
func shellQuoted(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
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

// appWatch follows one app of a device through its updates: what the agent
// logs of them and what the fleet service shows.
type appWatch struct {
	c   *cloud
	d   *device
	qm  *process
	app string
}

// ended returns the update the agent logged as number n for the app, which
// must be in state.
func (w appWatch) ended(t *testing.T, n int, state string) logged {
	t.Helper()
	lines := w.qm.WaitCount(t, 20*time.Second, n, "app-update", map[string]any{"app": w.app})
	if got := lines[n-1].Fields["state"]; got != state {
		t.Fatalf("update %d of %s ended in %v, want %s; the agent's log:\n%s", n, w.app, got, state, w.qm.Log())
	}
	return lines[n-1]
}

// shown returns the device as the fleet service holds it once it shows the
// app in state for revision, which must be within 5 s of the agent's line.
func (w appWatch) shown(t *testing.T, line logged, state, revision string) (shownDevice, shownApp) {
	t.Helper()
	var stored shownDevice
	var entry shownApp
	eventually(t, 5*time.Second, func() string {
		stored = w.c.Stored(t, w.d.DID)
		entry, _ = stored.App(t, w.app)
		if entry.Update == nil || entry.Update.State != state || text(entry.Update.Revision) != revision {
			return fmt.Sprintf("the fleet service shows %s as %+v, want its update %s for %s", w.app, stored.Actual["apps"], state, revision)
		}
		return ""
	})
	if took := time.Since(line.At); took > 5*time.Second {
		t.Errorf("the fleet service showed %s as %s %s after the agent logged it, want within 5 s", w.app, state, took)
	}
	return stored, entry
}

// appKeys are the keys of an app's entry in an inventory, sorted.
var appKeys = []string{"class", "config_digest", "health", "image_digest", "image_revision", "name", "revision", "unit_state", "update"}

// checkUpdatedEntry checks the entry of the independent app as the fleet
// service shows it once it is Updated at revision: what the device read of
// the image, digest and the revision label 4f2a9c1, and of the unit, the app
// of the OS image beside it, and the change the inventory names.
func checkUpdatedEntry(t *testing.T, app string, stored shownDevice, entry shownApp, revision, digest string) {
	t.Helper()
	if !reflect.DeepEqual(entry.Keys, appKeys) {
		t.Errorf("the entry of %s has the keys %v, want %v", app, entry.Keys, appKeys)
	}
	if entry.Class != "independent" || text(entry.Revision) != revision || !strings.HasPrefix(text(entry.ConfigDigest), "sha256:") {
		t.Errorf("the entry is of the class %s at the revision %s with the config digest %s, want independent at %s with a digest",
			entry.Class, text(entry.Revision), text(entry.ConfigDigest), revision)
	}
	if text(entry.ImageDigest) != digest || text(entry.ImageRevision) != "4f2a9c1" {
		t.Errorf("the entry names the image digest %s and the image revision %s, want what podman answers, %s and 4f2a9c1",
			text(entry.ImageDigest), text(entry.ImageRevision), digest)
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
		!reflect.DeepEqual(ticker.Keys, appKeys) || text(ticker.Revision) != text(ticker.Update.Revision) {
		t.Errorf("the fleet service shows ticker as %+v (listed: %v), want platform-bound and Updated at its desired revision, with the keys %v",
			ticker, listed, appKeys)
	}
	if stored.Actual["desired_change"] != float64(stored.Desired.Change) {
		t.Errorf("the inventory that shows the update names the desired change %v, want the desired state's, %d",
			stored.Actual["desired_change"], stored.Desired.Change)
	}
}

// statesUntilRolledBack returns the states the fleet service shows the app
// in, each change of them once, until it shows RolledBack.
func (w appWatch) statesUntilRolledBack(t *testing.T) []string {
	t.Helper()
	var states []string
	eventually(t, 20*time.Second, func() string {
		now, _ := w.c.Stored(t, w.d.DID).App(t, w.app)
		if state := now.state(); len(states) == 0 || states[len(states)-1] != state {
			states = append(states, state)
		}
		if now.state() != "RolledBack" {
			return fmt.Sprintf("the fleet service showed %s in the states %v, want RolledBack at the end", w.app, states)
		}
		return ""
	})
	return states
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
	w := appWatch{c: c, d: d, qm: qm, app: app}
	first := w.ended(t, 1, "Updated")
	revisionOne, _ := first.Fields["revision"].(string)
	w.shown(t, first, "Updated", revisionOne)

	// A change of the image: the app ends on the new revision, and the fleet
	// service shows that with what the device read of the image and the unit.
	digestTwo := "sha256:" + strings.Repeat("2", 64)
	d.AnswerStandIn(t, inspectCall(two), 0, digestTwo+" 4f2a9c1")
	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r2")
	second := w.ended(t, 2, "Updated")
	revisionTwo, _ := second.Fields["revision"].(string)
	if revisionTwo == "" || revisionTwo == revisionOne {
		t.Fatalf("the second update is for the revision %q, want another than the first, %q", revisionTwo, revisionOne)
	}
	stored, entry := w.shown(t, second, "Updated", revisionTwo)
	checkUpdatedEntry(t, app, stored, entry, revisionTwo, digestTwo)

	// An image that is not healthy: the fleet service shows the app on its
	// way while the device waits for it, and then back on the revision before.
	d.FailHealthOf(t, bad)
	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r3")
	states := w.statesUntilRolledBack(t)
	third := w.ended(t, 3, "RolledBack")
	revisionThree, _ := third.Fields["revision"].(string)
	_, entry = w.shown(t, third, "RolledBack", revisionThree)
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

// waited is what `fleetctl fleet set --wait` prints once every member rests.
type waited struct {
	Devices []struct {
		DID            string  `json:"did"`
		State          string  `json:"state"`
		DesiredRelease *string `json:"desired_release"`
		Done           bool    `json:"done"`
		Updates        []struct {
			Target string  `json:"target"`
			State  string  `json:"state"`
			Reason *string `json:"reason"`
		} `json:"updates"`
	} `json:"devices"`
}

// SetAndWait has the operator set release for the fleet and wait up to 30 s
// for its members to rest, and returns the updates the wait printed for the
// device did, each app's state by its name. A wait that does not exit 0, or
// that prints anything but that one device as done at the release, fails the
// test.
func (c *cloud) SetAndWait(t *testing.T, release, did string) map[string]string {
	t.Helper()
	var printed waited
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "fleet", "set", fleetName, "--release", release, "--wait", "30"), &printed)
	if len(printed.Devices) != 1 || printed.Devices[0].DID != did || !printed.Devices[0].Done || text(printed.Devices[0].DesiredRelease) != release {
		t.Fatalf("fleet set --release %s --wait printed the devices %+v, want %s alone, done, at %s", release, printed.Devices, did, release)
	}
	updates := map[string]string{}
	for _, update := range printed.Devices[0].Updates {
		updates[update.Target] = update.State
	}
	return updates
}

// desiredRevisions returns, for a device as `fleetctl device show` prints it,
// the revision and the config digest the fleet service works out for each app
// of its desired state, by the app's name.
func desiredRevisions(t *testing.T, shown string) (revisions, configDigests map[string]string) {
	t.Helper()
	var device struct {
		Desired struct {
			Apps []catalog.App `json:"apps"`
		} `json:"desired"`
	}
	testutil.DecodeOneJSON(t, shown, &device)
	revisions, configDigests = map[string]string{}, map[string]string{}
	for _, app := range device.Desired.Apps {
		revisions[app.Name], configDigests[app.Name] = fleets.AppRevision(app)
	}
	return revisions, configDigests
}

// count returns how many of calls are call.
func count(calls []string, call string) int {
	n := 0
	for _, c := range calls {
		if c == call {
			n++
		}
	}
	return n
}

func TestAnOperatorAssignsAReleaseWithANewAppImageAndConfigAndSeesItUpdatedThenAnUnhealthyOneRolledBack(t *testing.T) {
	const app = "ticker-extra"
	good := appImage(app, "a")
	goodDigest := "sha256:" + strings.Repeat("a", 64)
	bad := "quay.io/ns/" + app + "@sha256:" + strings.Repeat("0", 61) + "bad"
	c := startCloud(t)
	// The fleet's release so far gives ticker a config file already: the
	// first one is shown to the app by a new drop-in of its unit, which takes
	// a restart whatever the activation mode says. From then on a change of
	// the file's content alone is a reload.
	c.CreateReleaseOf(t, "r0", "a", bakedApp("ticker", "reload", "message = \"zero\"\n"))
	c.CreateFleet(t, "r0")
	d, qm, _ := connectedDevice(t, c, "--health-timeout-seconds", "3")
	qm.Wait(t, 20*time.Second, "app-update", map[string]any{"app": "ticker", "state": "Updated"})
	eventually(t, 10*time.Second, func() string {
		stored := c.Stored(t, d.DID)
		if ticker, _ := stored.App(t, "ticker"); ticker.state() != "Updated" || stored.Actual["desired_change"] != float64(stored.Desired.Change) {
			return fmt.Sprintf("the fleet service shows the apps %v at the change %v, want ticker Updated at %d", stored.Actual["apps"], stored.Actual["desired_change"], stored.Desired.Change)
		}
		return ""
	})
	before := len(d.StandInCalls(t))
	d.AnswerStandIn(t, inspectCall(good), 0, goodDigest+" 1f0e9d2")
	d.FailHealthOf(t, bad)

	// The operator creates a release with a new app and another config for
	// ticker, sets it and waits: both apps end Updated.
	c.CreateReleaseOf(t, "r1", "a", independentApp(app, good, "message = \"one\"\n"), bakedApp("ticker", "reload", "message = \"one\"\n"))
	updates := c.SetAndWait(t, "r1", d.DID)
	if want := map[string]string{"ticker": "Updated", app: "Updated"}; !reflect.DeepEqual(updates, want) {
		t.Fatalf("fleet set --release r1 --wait printed the updates %v, want %v; the agent's log:\n%s", updates, want, qm.Log())
	}
	shown := c.Fleetctl(t, "device", "show", d.DID)
	revisions, configDigests := desiredRevisions(t, shown)
	var first shownDevice
	testutil.DecodeOneJSON(t, shown, &first)
	extra, listed := first.App(t, app)
	if !listed || text(extra.Revision) != revisions[app] || revisions[app] == "" || text(extra.ImageDigest) != goodDigest {
		t.Errorf("fleetctl device show prints %s as %+v (listed: %v), want at the desired revision %s with the image digest %s",
			app, extra, listed, revisions[app], goodDigest)
	}
	if ticker, listed := first.App(t, "ticker"); !listed || text(ticker.ConfigDigest) != configDigests["ticker"] || configDigests["ticker"] == "" {
		t.Errorf("fleetctl device show prints ticker as %+v (listed: %v), want with the desired config digest %s", ticker, listed, configDigests["ticker"])
	}
	calls := d.StandInCalls(t)[before:]
	for call, want := range map[string]int{
		"podman pull " + good:                           1,
		"systemctl restart " + app + ".service":         1,
		"systemctl kill --signal=SIGHUP ticker.service": 1,
		"systemctl restart ticker.service":              0,
	} {
		if got := count(calls, call); got != want {
			t.Errorf("the stand-ins' record holds %q %d times since r1 was set, want %d: %v", call, got, want, calls)
		}
	}
	revisionOne := revisions[app]

	// A release whose image is not healthy: the wait ends with the app
	// rolled back, and the first revision runs again.
	c.CreateReleaseOf(t, "r2", "a", independentApp(app, bad, "message = \"two\"\n"), bakedApp("ticker", "reload", "message = \"one\"\n"))
	updates = c.SetAndWait(t, "r2", d.DID)
	if want := map[string]string{"ticker": "Updated", app: "RolledBack"}; !reflect.DeepEqual(updates, want) {
		t.Fatalf("fleet set --release r2 --wait printed the updates %v, want %v; the agent's log:\n%s", updates, want, qm.Log())
	}
	shown = c.Fleetctl(t, "device", "show", d.DID)
	revisions, _ = desiredRevisions(t, shown)
	var second shownDevice
	testutil.DecodeOneJSON(t, shown, &second)
	extra, _ = second.App(t, app)
	if extra.Update == nil || extra.Update.State != "RolledBack" || text(extra.Update.Reason) != "health-check-failed" ||
		text(extra.Update.FailedRevision) != revisions[app] || revisions[app] == revisionOne || text(extra.Revision) != revisionOne {
		t.Errorf("fleetctl device show prints %s as %+v, want RolledBack for health-check-failed of the failed revision %s, at the revision %s",
			app, extra, revisions[app], revisionOne)
	}
	noneDropped(t, c, qm)
}
