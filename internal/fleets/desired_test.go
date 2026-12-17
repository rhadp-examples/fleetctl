package fleets_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/txsvc/apikit"
)

// digest is a valid OS image digest.
var digest = "sha256:" + strings.Repeat("a", 64)

// configApp is an independent app named name with one config file at path
// holding content.
func configApp(name, path, content string) catalog.App {
	image := "ghcr.io/ns/" + name + "@" + digest
	return catalog.App{
		Name:        name,
		Class:       catalog.ClassIndependent,
		Image:       &image,
		ConfigFiles: []catalog.ConfigFile{{Path: path, Content: content}},
		Activation:  catalog.ActivationRestart,
	}
}

// mustCreateReleaseWithApps creates the release name of deviceType with apps
// in the fleet service's catalog, and fails the test when it is refused.
func mustCreateReleaseWithApps(t *testing.T, svc *fleetdtest.Service, name, deviceType string, apps ...catalog.App) {
	t.Helper()
	_, err := svc.Server.Catalog().CreateRelease(context.Background(), catalog.Release{
		Name: name, DeviceType: deviceType, OSImageDigest: digest, Apps: apps,
	})
	if err != nil {
		t.Fatalf("create release %s: %v", name, err)
	}
}

// setDefaultRelease makes release (a name, or nil to clear it) the default
// release of deviceType with the admin token, and fails the test unless the
// fleet service answers 200.
func setDefaultRelease(t *testing.T, svc *fleetdtest.Service, deviceType string, release any) {
	t.Helper()
	status, raw := svc.Do(t, http.MethodPatch, "/api/v1/device-types/"+deviceType, svc.AdminToken, map[string]any{"default_release": release})
	if status != http.StatusOK {
		t.Fatalf("set the default release of %s to %v: status %d, want 200: %s", deviceType, release, status, raw)
	}
}

// lastChange returns the number of the last change the fleet service took.
func lastChange(t *testing.T, svc *fleetdtest.Service) int64 {
	t.Helper()
	var n int64
	if err := svc.Server.DB().SqlDB.QueryRow(`SELECT last FROM fleet_changes`).Scan(&n); err != nil {
		t.Fatalf("read the last change number: %v", err)
	}
	return n
}

// contentOf returns the content of the config file path of the app app in
// the desired state of d, and whether it has one.
func contentOf(d fleets.Device, app, path string) (string, bool) {
	for _, a := range d.Desired.Apps {
		if a.Name != app {
			continue
		}
		for _, f := range a.ConfigFiles {
			if f.Path == path {
				return f.Content, true
			}
		}
	}
	return "", false
}

func TestDesiredReleaseComesFromTheOverrideElseTheFleetElseTheTypeDefault(t *testing.T) {
	tests := []struct {
		name     string
		override *fleets.Override
		fleet    *fleets.Fleet
		def      *string
		want     *string
	}{
		{"override, fleet and default", &fleets.Override{Release: ptr("r3")}, &fleets.Fleet{Release: ptr("r2")}, ptr("r1"), ptr("r3")},
		{"override with only an update mode", &fleets.Override{UpdateMode: ptr("safe")}, &fleets.Fleet{Release: ptr("r2")}, ptr("r1"), ptr("r2")},
		{"fleet without a release", nil, &fleets.Fleet{}, ptr("r1"), ptr("r1")},
		{"no fleet", nil, nil, ptr("r1"), ptr("r1")},
		{"no fleet and no default", nil, nil, nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := fleets.DesiredRelease(tc.override, tc.fleet, tc.def); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("desired release %v, want %v", deref(got), deref(tc.want))
			}
		})
	}
}

// deref is *s, or "none" for nil.
func deref(s *string) string {
	if s == nil {
		return "none"
	}
	return *s
}

func TestDesiredUpdateModeComesFromTheOverrideElseTheFleetElseAutomatic(t *testing.T) {
	tests := []struct {
		name     string
		override *fleets.Override
		fleet    *fleets.Fleet
		want     string
	}{
		{"override safe, fleet automatic", &fleets.Override{UpdateMode: ptr("safe")}, &fleets.Fleet{UpdateMode: "automatic"}, "safe"},
		{"override with only a release, fleet safe", &fleets.Override{Release: ptr("r1")}, &fleets.Fleet{UpdateMode: "safe"}, "safe"},
		{"no override, fleet safe", nil, &fleets.Fleet{UpdateMode: "safe"}, "safe"},
		{"no fleet", nil, nil, "automatic"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := fleets.DesiredUpdateMode(tc.override, tc.fleet); got != tc.want {
				t.Errorf("desired update mode %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConfigFilesAreRenderedFromTheDeviceLabelsAndTheFleetValues(t *testing.T) {
	minOS := "9.6"
	agent := configApp("agent", "/etc/agent.conf", "region={{ .labels.region }} interval={{ .values.interval }}")
	agent.ConfigFiles = append(agent.ConfigFiles, catalog.ConfigFile{Path: "/etc/static.conf", Content: "fixed"})
	agent.MinOSVersion = &minOS
	platform := catalog.App{Name: "base", Class: catalog.ClassPlatformBound, ConfigFiles: []catalog.ConfigFile{}, Activation: catalog.ActivationNone}
	apps := []catalog.App{agent, platform}

	rendered, failures := fleets.RenderApps(apps, map[string]string{"region": "eu"}, map[string]string{"interval": "5"})
	if len(failures) != 0 {
		t.Fatalf("render failed: %v", failures)
	}
	if len(rendered) != 2 {
		t.Fatalf("rendered %d apps, want 2: %+v", len(rendered), rendered)
	}
	if got := rendered[0].ConfigFiles; len(got) != 2 ||
		got[0] != (catalog.ConfigFile{Path: "/etc/agent.conf", Content: "region=eu interval=5"}) ||
		got[1] != (catalog.ConfigFile{Path: "/etc/static.conf", Content: "fixed"}) {
		t.Errorf("config files %+v, want the first rendered and the second unchanged", got)
	}
	for i, want := range apps {
		got := rendered[i]
		if got.Name != want.Name || got.Class != want.Class || !reflect.DeepEqual(got.Image, want.Image) ||
			got.Activation != want.Activation || !reflect.DeepEqual(got.MinOSVersion, want.MinOSVersion) {
			t.Errorf("app %d is %+v, want the other fields as the release has them: %+v", i, got, want)
		}
	}
	if apps[0].ConfigFiles[0].Content != "region={{ .labels.region }} interval={{ .values.interval }}" {
		t.Errorf("rendering changed the release's own app: %+v", apps[0].ConfigFiles)
	}

	// A device with no release to run has no apps.
	d := fleets.WorkOut(fleets.Device{DID: didOf(1), DeviceType: "demo-a", Labels: map[string]string{}},
		fleets.Inputs{DeviceTypes: []catalog.DeviceType{{Name: "demo-a"}}}, 7)
	if d.Desired.Release != nil || d.Desired.UpdateMode != "automatic" || d.Desired.Apps == nil || len(d.Desired.Apps) != 0 || d.Desired.Change != 7 {
		t.Errorf("desired state without a release is %+v, want no release, automatic, no apps and change 7", d.Desired)
	}
}

func TestRenderErrorKeepsThePreviousDesiredStateAndNamesTheReference(t *testing.T) {
	tests := []struct {
		name string
		// labels are the device's; fleet says whether it is in fleet f1,
		// which runs r1 and has no config values.
		labels map[string]string
		fleet  bool
		// fail is the change after which the device's release does not
		// render, and mentions what the render-error names.
		fail     func(t *testing.T, svc *fleetdtest.Service)
		mentions []string
		// recover is the change after which it renders on release want.
		recover func(t *testing.T, svc *fleetdtest.Service)
		want    string
	}{
		{"a label the device does not have", map[string]string{"region": "eu"}, true,
			func(t *testing.T, svc *fleetdtest.Service) {
				patchFleet(t, svc, "f1", map[string]any{"release": "r-zone"})
			},
			[]string{"zone-agent", "/etc/zone.conf", ".labels.zone"},
			func(t *testing.T, svc *fleetdtest.Service) {
				changeDevice(t, svc, http.MethodPatch, didOf(1), "/labels", map[string]any{"zone": "z1"})
			}, "r-zone"},
		{"a config value a fleetless device does not have", map[string]string{}, false,
			func(t *testing.T, svc *fleetdtest.Service) { setDefaultRelease(t, svc, "demo-a", "r-value") },
			[]string{"value-agent", "/etc/value.conf", ".values.x"},
			func(t *testing.T, svc *fleetdtest.Service) {
				mustCreateFleet(t, svc, map[string]any{"name": "fx", "device_type": "demo-a", "config_values": map[string]string{"x": "1"}})
			}, "r-value"},
		{"a file that is not a template", map[string]string{"region": "eu"}, true,
			func(t *testing.T, svc *fleetdtest.Service) {
				changeDevice(t, svc, http.MethodPut, didOf(1), "/override", map[string]any{"release": "r-broken"})
			},
			[]string{"broken-agent", "/etc/broken.conf"},
			func(t *testing.T, svc *fleetdtest.Service) {
				changeDevice(t, svc, http.MethodPut, didOf(1), "/override", map[string]any{"release": "r2"})
			}, "r2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := startWithCatalog(t)
			mustCreateReleaseWithApps(t, svc, "r-zone", "demo-a", configApp("zone-agent", "/etc/zone.conf", "zone={{ .labels.zone }}"))
			mustCreateReleaseWithApps(t, svc, "r-value", "demo-a", configApp("value-agent", "/etc/value.conf", "x={{ .values.x }}"))
			mustCreateReleaseWithApps(t, svc, "r-broken", "demo-a", configApp("broken-agent", "/etc/broken.conf", "{{ .labels."))
			setDefaultRelease(t, svc, "demo-a", "r1")
			if tc.fleet {
				mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "selector": map[string]string{"region": "eu"}, "release": "r1"})
			}
			mustAddDevice(t, svc, didOf(1), "demo-a", tc.labels)
			before := waitForDevice(t, svc, didOf(1), "on r1", func(d fleets.Device) bool { return releaseOf(d) == "r1" })

			tc.fail(t, svc)
			d := waitForDevice(t, svc, didOf(1), "shown with a render error", func(d fleets.Device) bool {
				return len(conditionsOf(d, fleets.ConditionRenderError)) > 0
			})
			msg := conditionsOf(d, fleets.ConditionRenderError)[0].Message
			for _, m := range tc.mentions {
				if !strings.Contains(msg, m) {
					t.Errorf("render-error message %q does not name %s", msg, m)
				}
			}
			if !reflect.DeepEqual(d.Desired, before.Desired) {
				t.Errorf("desired state with the render error is %+v, want the previous one %+v", d.Desired, before.Desired)
			}

			tc.recover(t, svc)
			d = waitForDevice(t, svc, didOf(1), "rendered on "+tc.want, func(d fleets.Device) bool {
				return releaseOf(d) == tc.want && len(conditionsOf(d, fleets.ConditionRenderError)) == 0
			})
			if d.Desired.Change <= before.Desired.Change {
				t.Errorf("desired change %d after the recovery, want more than %d", d.Desired.Change, before.Desired.Change)
			}
		})
	}

	// The device's label and the fleet's value are filled in once they exist.
	svc := startWithCatalog(t)
	mustCreateReleaseWithApps(t, svc, "r-both", "demo-a", configApp("agent", "/etc/agent.conf", "{{ .labels.zone }}/{{ .values.x }}"))
	mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "release": "r-both", "config_values": map[string]string{"x": "7"}})
	mustAddDevice(t, svc, didOf(1), "demo-a", map[string]string{"zone": "z1"})
	d := waitForDevice(t, svc, didOf(1), "on r-both", func(d fleets.Device) bool { return releaseOf(d) == "r-both" })
	if content, _ := contentOf(d, "agent", "/etc/agent.conf"); content != "z1/7" {
		t.Errorf("rendered content %q, want z1/7", content)
	}
}

func TestEveryKindOfChangeWorksOutTheDesiredStateOfTheDevicesItAffects(t *testing.T) {
	// d1 is in f1 (region eu, release r-v, config value x=1); d2 (region us)
	// is in no fleet; d9 is of demo-b, in fb on rb, and no change touches it.
	d1, d2, d9 := didOf(1), didOf(2), didOf(9)

	type want struct {
		did     string
		release string
		mode    string
		content string
	}
	tests := []struct {
		name    string
		prepare func(t *testing.T, svc *fleetdtest.Service)
		// change makes the change and returns its number.
		change func(t *testing.T, svc *fleetdtest.Service) int64
		want   []want
	}{
		{"a device type's default release", nil, func(t *testing.T, svc *fleetdtest.Service) int64 {
			setDefaultRelease(t, svc, "demo-a", "r2")
			return lastChange(t, svc)
		}, []want{{did: d2, release: "r2", mode: "automatic"}}},
		{"a fleet's release", nil, func(t *testing.T, svc *fleetdtest.Service) int64 {
			return patchFleet(t, svc, "f1", map[string]any{"release": "r2"}).Change
		}, []want{{did: d1, release: "r2"}}},
		{"a fleet's update mode", nil, func(t *testing.T, svc *fleetdtest.Service) int64 {
			return patchFleet(t, svc, "f1", map[string]any{"update_mode": "safe"}).Change
		}, []want{{did: d1, release: "r-v", mode: "safe"}}},
		{"a fleet's selector", nil, func(t *testing.T, svc *fleetdtest.Service) int64 {
			return patchFleet(t, svc, "f1", map[string]any{"selector": map[string]string{"region": "us"}}).Change
		}, []want{{did: d1, release: ""}, {did: d2, release: "r-v", content: "x=1"}}},
		{"a fleet's config values", nil, func(t *testing.T, svc *fleetdtest.Service) int64 {
			return patchFleet(t, svc, "f1", map[string]any{"config_values": map[string]string{"x": "2"}}).Change
		}, []want{{did: d1, release: "r-v", content: "x=2"}}},
		{"a device's labels", nil, func(t *testing.T, svc *fleetdtest.Service) int64 {
			return changeDevice(t, svc, http.MethodPatch, d2, "/labels", map[string]any{"region": "eu"}).Change
		}, []want{{did: d2, release: "r-v", content: "x=1"}}},
		{"a device's override set", nil, func(t *testing.T, svc *fleetdtest.Service) int64 {
			return changeDevice(t, svc, http.MethodPut, d1, "/override", map[string]any{"release": "r1", "update_mode": "safe"}).Change
		}, []want{{did: d1, release: "r1", mode: "safe"}}},
		{"a device's override cleared", func(t *testing.T, svc *fleetdtest.Service) {
			changeDevice(t, svc, http.MethodPut, d1, "/override", map[string]any{"release": "r1"})
			waitForDevice(t, svc, d1, "on r1", func(d fleets.Device) bool { return releaseOf(d) == "r1" })
		}, func(t *testing.T, svc *fleetdtest.Service) int64 {
			return changeDevice(t, svc, http.MethodDelete, d1, "/override", nil).Change
		}, []want{{did: d1, release: "r-v", content: "x=1"}}},
		{"a fleet created", nil, func(t *testing.T, svc *fleetdtest.Service) int64 {
			return mustCreateFleet(t, svc, map[string]any{"name": "f2", "device_type": "demo-a", "selector": map[string]string{"region": "us"}, "release": "r2", "update_mode": "safe"}).Change
		}, []want{{did: d2, release: "r2", mode: "safe"}}},
		{"a fleet deleted", nil, func(t *testing.T, svc *fleetdtest.Service) int64 {
			deleteFleet(t, svc, "f1")
			return lastChange(t, svc)
		}, []want{{did: d1, release: "", mode: "automatic"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := startWithCatalog(t)
			mustCreateReleaseWithApps(t, svc, "r-v", "demo-a", configApp("agent", "/etc/agent.conf", "x={{ .values.x }}"))
			mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "selector": map[string]string{"region": "eu"},
				"release": "r-v", "config_values": map[string]string{"x": "1"}})
			mustCreateFleet(t, svc, map[string]any{"name": "fb", "device_type": "demo-b", "release": "rb"})
			mustAddDevice(t, svc, d1, "demo-a", map[string]string{"region": "eu"})
			mustAddDevice(t, svc, d2, "demo-a", map[string]string{"region": "us"})
			mustAddDevice(t, svc, d9, "demo-b", map[string]string{})
			waitForDevice(t, svc, d1, "on r-v", func(d fleets.Device) bool { return releaseOf(d) == "r-v" })
			bystander := waitForDevice(t, svc, d9, "on rb", func(d fleets.Device) bool { return releaseOf(d) == "rb" })
			if tc.prepare != nil {
				tc.prepare(t, svc)
			}

			n := tc.change(t, svc)
			if n < 1 {
				t.Fatalf("the change answered the number %d, want a positive one", n)
			}
			for _, w := range tc.want {
				desc := fmt.Sprintf("on release %q (mode %q, content %q) worked out by change %d or later", w.release, w.mode, w.content, n)
				waitForDevice(t, svc, w.did, desc, func(d fleets.Device) bool {
					content, _ := contentOf(d, "agent", "/etc/agent.conf")
					return d.Desired.Change >= n && releaseOf(d) == w.release &&
						(w.mode == "" || d.Desired.UpdateMode == w.mode) &&
						(w.content == "" || content == w.content) &&
						len(d.Conditions) == 0
				})
			}
			if d := showDeviceObject(t, svc, d9); releaseOf(d) != releaseOf(bystander) {
				t.Errorf("the untouched device's desired release is %q, want %q as before", releaseOf(d), releaseOf(bystander))
			}
		})
	}
}

// refuseDeviceUpdates makes every update of a stored device fail while the
// fleet service runs, as a database that cannot be written does.
func refuseDeviceUpdates(t *testing.T, svc *fleetdtest.Service) {
	t.Helper()
	stmt := `CREATE TRIGGER refuse_device_updates BEFORE UPDATE ON devices
		BEGIN SELECT RAISE(ABORT, 'the database cannot be written'); END`
	if _, err := svc.Server.DB().SqlDB.Exec(stmt); err != nil {
		t.Fatalf("make updates of devices fail: %v", err)
	}
}

func TestDefaultReleaseChangeWhoseDevicesCannotBeWorkedOutIsRefusedAndChangesNothing(t *testing.T) {
	svc := startWithCatalog(t)
	setDefaultRelease(t, svc, "demo-a", "r1")
	mustAddDevice(t, svc, didOf(1), "demo-a", nil)
	before := waitForDevice(t, svc, didOf(1), "on r1", func(d fleets.Device) bool { return releaseOf(d) == "r1" })
	refuseDeviceUpdates(t, svc)

	status, raw := svc.Do(t, http.MethodPatch, "/api/v1/device-types/demo-a", svc.AdminToken, map[string]any{"default_release": "r2"})
	if status != http.StatusServiceUnavailable {
		t.Fatalf("set the default release: status %d, want 503: %s", status, raw)
	}
	if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != "unavailable" {
		t.Errorf("error_type %q, want unavailable", e.Error.ErrorType)
	}

	status, raw = svc.Do(t, http.MethodGet, "/api/v1/device-types/demo-a", svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("show the device type: status %d, want 200: %s", status, raw)
	}
	var dt catalog.DeviceType
	fleetdtest.Decode(t, raw, &dt)
	if deref(dt.DefaultRelease) != "r1" {
		t.Errorf("default release after the refused change is %s, want r1 as before", deref(dt.DefaultRelease))
	}
	if d := showDeviceObject(t, svc, didOf(1)); !reflect.DeepEqual(d.Desired, before.Desired) {
		t.Errorf("desired state after the refused change is %+v, want it as before: %+v", d.Desired, before.Desired)
	}
}

func TestChangeAnsweredButNotWorkedInIsWorkedInAtTheNextStart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleetd.db")
	open := func() (*apikit.DB, *catalog.Store) {
		t.Helper()
		db, err := apikit.OpenDatabase(path)
		if err != nil {
			t.Fatalf("open database: %v", err)
		}
		cat, err := catalog.NewStore(db, nil)
		if err != nil {
			t.Fatalf("catalog.NewStore: %v", err)
		}
		return db, cat
	}

	db, cat := open()
	if _, err := cat.CreateDeviceType(ctx, catalog.DeviceType{Name: "demo-a", OSImageRepository: "ghcr.io/ns/os", Architecture: "aarch64"}); err != nil {
		t.Fatalf("create device type: %v", err)
	}
	if _, err := cat.CreateRelease(ctx, catalog.Release{Name: "r1", DeviceType: "demo-a", OSImageDigest: digest}); err != nil {
		t.Fatalf("create release: %v", err)
	}
	s, err := fleets.NewStore(db, cat, nil)
	if err != nil {
		t.Fatalf("fleets.NewStore: %v", err)
	}
	added, err := s.AddDevice(ctx, fleets.Device{DID: didOf(1), DeviceType: "demo-a"})
	if err != nil {
		t.Fatalf("add device: %v", err)
	}
	db.Close()

	// The default release changes while no fleets store is registered with
	// the catalog to work the change out.
	db, cat = open()
	if _, err := cat.SetDefaultRelease(ctx, "demo-a", ptr("r1")); err != nil {
		t.Fatalf("set the default release: %v", err)
	}
	db.Close()

	db, cat = open()
	s, err = fleets.NewStore(db, cat, nil)
	if err != nil {
		t.Fatalf("fleets.NewStore after the restart: %v", err)
	}
	d, err := s.Device(ctx, didOf(1))
	if err != nil {
		t.Fatalf("read the device: %v", err)
	}
	if releaseOf(d) != "r1" || d.Desired.Change <= added.Desired.Change {
		t.Errorf("desired state after the restart is %+v, want r1 under a later change than %d", d.Desired, added.Desired.Change)
	}
	db.Close()

	// A start with nothing left to work in changes no device.
	db, cat = open()
	defer db.Close()
	if s, err = fleets.NewStore(db, cat, nil); err != nil {
		t.Fatalf("fleets.NewStore after the second restart: %v", err)
	}
	again, err := s.Device(ctx, didOf(1))
	if err != nil {
		t.Fatalf("read the device: %v", err)
	}
	if !reflect.DeepEqual(again.Desired, d.Desired) {
		t.Errorf("desired state after a start with nothing to work in is %+v, want it as it was: %+v", again.Desired, d.Desired)
	}
}

func TestDesiredStateIsTheSameForTheSameInputsInAnyOrder(t *testing.T) {
	rng := rand.New(rand.NewSource(20261211))
	keys := []string{"region", "line", "zone"}
	vals := []string{"eu", "us", "a"}
	pick := func(xs []string) string { return xs[rng.Intn(len(xs))] }
	pairs := func(max int) map[string]string {
		m := map[string]string{}
		for range rng.Intn(max + 1) {
			m[pick(keys)] = pick(vals)
		}
		return m
	}
	maybe := func(s string) *string {
		if rng.Intn(3) == 0 {
			return nil
		}
		return &s
	}

	var members, released, conditioned int
	for i := range 300 {
		var in fleets.Inputs
		types := []string{"t0", "t1", "t2"}
		var releasesOf = map[string][]string{}
		for ti, tn := range types {
			for ri := range 1 + rng.Intn(3) {
				name := fmt.Sprintf("r%d-%d", ti, ri)
				content := fmt.Sprintf("%s={{ .labels.%s }} v={{ .values.%s }}", pick(keys), pick(keys), pick(keys))
				if rng.Intn(10) == 0 {
					content = "{{ .labels."
				}
				in.Releases = append(in.Releases, catalog.Release{Name: name, DeviceType: tn, OSImageDigest: digest,
					Apps: []catalog.App{configApp("agent", "/etc/agent.conf", content), configApp("plain", "/etc/plain.conf", "fixed")}})
				releasesOf[tn] = append(releasesOf[tn], name)
			}
			in.DeviceTypes = append(in.DeviceTypes, catalog.DeviceType{Name: tn, DefaultRelease: maybe(pick(releasesOf[tn]))})
		}
		for fi := range rng.Intn(5) {
			tn := pick(types)
			in.Fleets = append(in.Fleets, fleets.Fleet{
				Name: fmt.Sprintf("f%d", fi), DeviceType: tn, Selector: pairs(2),
				Release: maybe(pick(releasesOf[tn])), UpdateMode: pick([]string{"automatic", "safe"}),
				ConfigValues: pairs(3),
			})
		}
		tn := pick(types)
		d := fleets.Device{
			DID: didOf(i + 1), DeviceType: tn, Labels: pairs(3), State: fleets.StateEnrolled, Conditions: []fleets.Condition{},
			Desired: fleets.Desired{Release: maybe(pick(releasesOf[tn])), UpdateMode: "automatic", Apps: []catalog.App{}, Change: int64(rng.Intn(5))},
		}
		if rng.Intn(3) == 0 {
			d.Override = &fleets.Override{Release: maybe(pick(releasesOf[tn])), UpdateMode: maybe(pick([]string{"automatic", "safe"}))}
		}
		change := int64(10 + i)

		first := fleets.WorkOut(d, in, change)
		second := fleets.WorkOut(d, in, change)
		shuffled := fleets.Inputs{
			DeviceTypes: shuffle(rng, in.DeviceTypes),
			Releases:    shuffle(rng, in.Releases),
			Fleets:      shuffle(rng, in.Fleets),
		}
		third := fleets.WorkOut(d, shuffled, change)
		if !reflect.DeepEqual(first, second) || !reflect.DeepEqual(first, third) {
			t.Fatalf("case %d: the same inputs gave\n%+v\n%+v\n%+v", i, first, second, third)
		}
		if first.Fleet != nil {
			members++
		}
		if first.Desired.Release != nil && first.Desired.Change == change {
			released++
		}
		if len(first.Conditions) > 0 {
			conditioned++
		}
	}
	// The generated inputs reach every outcome: memberships, worked-out
	// releases and conditions.
	if members == 0 || released == 0 || conditioned == 0 {
		t.Errorf("of 300 generated cases %d gave a fleet, %d a worked-out release and %d conditions; want each in some", members, released, conditioned)
	}
}

// shuffle returns a shuffled copy of xs.
func shuffle[T any](rng *rand.Rand, xs []T) []T {
	out := append([]T(nil), xs...)
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

func TestAnAppsRevisionIsTheSHA256OfItsImageAndConfigFilesInPathOrderAsCompactJSON(t *testing.T) {
	image := "ghcr.io/ns/a@" + digest
	tests := []struct {
		name string
		app  catalog.App
		// revised and configured are the bytes each digest is of.
		revised, configured          string
		wantRevision, wantConfigured string
	}{
		{
			name: "an image and one file",
			app:  catalog.App{Name: "a", Image: &image, ConfigFiles: []catalog.ConfigFile{{Path: "/etc/a.conf", Content: "level=1\n"}}},
			revised: `{"image":"ghcr.io/ns/a@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",` +
				`"config_files":[{"path":"/etc/a.conf","content":"level=1\n"}]}`,
			configured:     `[{"path":"/etc/a.conf","content":"level=1\n"}]`,
			wantRevision:   "sha256:8bcba1ccb6c8cbb35e7d12c8b7f48d915b6dcaf4b204c6c3c453615b3b5af765",
			wantConfigured: "sha256:cd2e601fc8346804581072cd0cc5591775dac4e66805a2d07cf008f9ea6c3e03",
		},
		{
			name:           "no image and no file, as a platform-bound app has",
			app:            catalog.App{Name: "p"},
			revised:        `{"image":null,"config_files":[]}`,
			configured:     `[]`,
			wantRevision:   "sha256:4dbcae4c1cda698ff766c2d18ef789798ad97d53d7942c9736445d163da1db28",
			wantConfigured: "sha256:4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945",
		},
		{
			// The files are taken in the order of their paths, and the
			// characters of HTML are written as they are.
			name: "files out of order with characters JSON escapes",
			app: catalog.App{Name: "c", ConfigFiles: []catalog.ConfigFile{
				{Path: "b", Content: "é\ttab"}, {Path: "a/1", Content: `<a & "b">`},
			}},
			configured:     `[{"path":"a/1","content":"<a & \"b\">"},{"path":"b","content":"é\ttab"}]`,
			wantConfigured: "sha256:9e63f33ea06cdcdb500f0ca7a82bfd8c09c826f8c7f075267d459aa5a630baf2",
		},
		{
			// A toolchain that wrote these otherwise would give every
			// such app another revision.
			name:           "the characters below a space and the two line separators",
			app:            catalog.App{Name: "c", ConfigFiles: []catalog.ConfigFile{{Path: "c", Content: "\x00\b\f\x1f\u2028"}}},
			configured:     `[{"path":"c","content":"\u0000\b\f\u001f\u2028"}]`,
			wantConfigured: "sha256:39093ade8167edbc8b371844dfe5674e542110d7ec004bb982829758e37890e1",
		},
	}
	sum := func(text string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(text))) }
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sum(tt.configured); got != tt.wantConfigured {
				t.Fatalf("the test's own digest of %s is %s, want %s", tt.configured, got, tt.wantConfigured)
			}
			revision, configured := fleets.AppRevision(tt.app)
			if configured != tt.wantConfigured {
				t.Errorf("the config digest is %q, want %s, the SHA-256 of %s", configured, tt.wantConfigured, tt.configured)
			}
			if tt.revised != "" && (sum(tt.revised) != tt.wantRevision || revision != tt.wantRevision) {
				t.Errorf("the revision is %q, want %s, the SHA-256 of %s", revision, tt.wantRevision, tt.revised)
			}
		})
	}

	// Only the image and the config files make a revision: the same two under
	// another name, class, activation and OS version are the same revision,
	// and the order the files are stored in does not matter.
	first := configApp("a", "/etc/a.conf", "level=1\n")
	other := first
	minimum := "2.0"
	other.Name, other.Class, other.Activation, other.MinOSVersion = "b", catalog.ClassPlatformBound, catalog.ActivationNone, &minimum
	firstRevision, firstConfigured := fleets.AppRevision(first)
	if revision, configured := fleets.AppRevision(other); revision != firstRevision || configured != firstConfigured {
		t.Errorf("an app that differs in neither image nor config files has the revision %q and the config digest %q, want %q and %q",
			revision, configured, firstRevision, firstConfigured)
	}
	newImage := "ghcr.io/ns/a@sha256:" + strings.Repeat("b", 64)
	other = first
	other.Image = &newImage
	if revision, configured := fleets.AppRevision(other); revision == firstRevision || configured != firstConfigured {
		t.Errorf("another image gives the revision %q and the config digest %q, want a new revision and the same config digest %q",
			revision, configured, firstConfigured)
	}
	other = configApp("a", "/etc/a.conf", "level=2\n")
	if revision, configured := fleets.AppRevision(other); revision == firstRevision || configured == firstConfigured {
		t.Errorf("another config file gives the revision %q and the config digest %q, want both new", revision, configured)
	}
	two := first
	two.ConfigFiles = []catalog.ConfigFile{{Path: "z", Content: "1"}, {Path: "a", Content: "2"}}
	swapped := first
	swapped.ConfigFiles = []catalog.ConfigFile{{Path: "a", Content: "2"}, {Path: "z", Content: "1"}}
	r1, c1 := fleets.AppRevision(two)
	if r2, c2 := fleets.AppRevision(swapped); r1 != r2 || c1 != c2 {
		t.Errorf("the same files stored in another order give %q and %q, then %q and %q; want the same", r1, c1, r2, c2)
	}
	if len(two.ConfigFiles) != 2 || two.ConfigFiles[0].Path != "z" {
		t.Errorf("working out a revision changed the order of the app's files: %v", two.ConfigFiles)
	}
}

func TestADeviceIsGivenItsDesiredStateWithTheOSImageAsOneReferenceAndEachAppsRevision(t *testing.T) {
	release := "r1"
	app := configApp("a", "/etc/a.conf", "level=1\n")
	desired := fleets.Desired{Release: &release, UpdateMode: fleets.UpdateModeSafe, Apps: []catalog.App{app}, Change: 7}

	got := fleets.Deliver(desired, "ghcr.io/ns/os", digest, fleets.Registry{})
	revision, configured := fleets.AppRevision(app)
	if got.Change != 7 || got.Release == nil || *got.Release != "r1" || got.UpdateMode != fleets.UpdateModeSafe {
		t.Errorf("delivered %+v, want the change 7, the release r1 and the update mode safe", got)
	}
	if got.OSImage == nil || *got.OSImage != "ghcr.io/ns/os@"+digest {
		t.Errorf("the OS image is %v, want ghcr.io/ns/os@%s", got.OSImage, digest)
	}
	if len(got.Apps) != 1 || !reflect.DeepEqual(got.Apps[0].App, app) || got.Apps[0].Revision != revision || got.Apps[0].ConfigDigest != configured || revision == "" {
		t.Errorf("the apps are %+v, want the app as stored with the revision %q and the config digest %q", got.Apps, revision, configured)
	}

	// Without a release there is no OS image to name, and no app.
	none := fleets.Deliver(fleets.Desired{UpdateMode: fleets.UpdateModeAutomatic, Apps: []catalog.App{}, Change: 3}, "ghcr.io/ns/os", "", fleets.Registry{})
	raw, err := json.Marshal(none)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if want := `{"change":3,"release":null,"update_mode":"automatic","os_image":null,"apps":[],"features":[],"available_features":[],"approvals":[],"metrics":{"enabled":false,"interval_seconds":10}}`; string(raw) != want {
		t.Errorf("a desired state without a release is delivered as %s, want %s", raw, want)
	}
}

func TestWorkOutGivesADeviceTheFeaturesAddedToItOrItsFleetOrGrantedAndNamesTheRest(t *testing.T) {
	t.Parallel()
	feature := func(name, content string, signal *string) catalog.App {
		a := configApp(name, "/etc/"+name+".conf", content)
		a.Class, a.Signal = catalog.ClassFeatureOnDemand, signal
		return a
	}
	signal := "door=open"
	release := "r1"
	in := fleets.Inputs{
		DeviceTypes: []catalog.DeviceType{{Name: "demo-a"}},
		Releases: []catalog.Release{{Name: "r1", DeviceType: "demo-a", Apps: []catalog.App{
			feature("zebra", "z\n", nil),
			configApp("base", "/etc/base.conf", "b\n"),
			feature("alarm", "zone={{.labels.zone}}\n", &signal),
			// No device has the value this file needs.
			feature("broken", "{{.values.missing}}\n", nil),
		}}},
		Fleets: []fleets.Fleet{{Name: "north", DeviceType: "demo-a", Selector: map[string]string{"zone": "n"}, Release: &release}},
		FeatureAdds: []fleets.FeatureAdd{
			{Fleet: "north", Feature: "alarm"},
			{DID: "d1", Feature: "alarm", Prestage: true},
			{Fleet: "south", Feature: "zebra"},
			{DID: "d2", Feature: "zebra"},
			{DID: "d1", Feature: "gone"},
		},
		Entitlements: []fleets.FeatureEntitlement{{DID: "d1", Feature: "zebra"}, {DID: "d1", Feature: "later"}, {DID: "d2", Feature: "alarm"}},
	}

	got := fleets.WorkOut(fleets.Device{DID: "d1", DeviceType: "demo-a", Labels: map[string]string{"zone": "n"}}, in, 9)
	if len(got.Desired.Apps) != 1 || got.Desired.Apps[0].Name != "base" {
		t.Errorf("the apps are %+v, want base alone", got.Desired.Apps)
	}
	if fs := got.Desired.Features; len(fs) != 2 || fs[0].Name != "alarm" || !fs[0].Prestage || fs[0].Entitled ||
		fs[1].Name != "zebra" || fs[1].Prestage || !fs[1].Entitled {
		t.Fatalf("the features are %+v, want alarm, pre-staged, and zebra, entitled", fs)
	}
	alarm := got.Desired.Features[0]
	if revision, configured := fleets.AppRevision(alarm.App); alarm.ConfigFiles[0].Content != "zone=n\n" || alarm.Revision != revision || alarm.ConfigDigest != configured || revision == "" {
		t.Errorf("alarm is %+v, want its file rendered and the revision and the config digest of that", alarm)
	}
	if want := []fleets.AvailableFeature{{Name: "broken"}}; !reflect.DeepEqual(got.Desired.AvailableFeatures, want) {
		t.Errorf("the available features are %+v, want %+v", got.Desired.AvailableFeatures, want)
	}
	if cs := got.Conditions; len(cs) != 1 || cs[0].Type != fleets.ConditionUnknownFeature || !strings.Contains(cs[0].Message, `"gone"`) || !strings.Contains(cs[0].Message, `"r1"`) {
		t.Errorf("the conditions are %+v, want one of the type UnknownFeature naming gone and r1", cs)
	}

	// A feature is written with its signal, null for none, and what the
	// desired state adds to it; an app of another class has no such key.
	raw, err := json.Marshal(fleets.Deliver(got.Desired, "ghcr.io/ns/os", digest, fleets.Registry{}))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var delivered struct {
		Apps     []map[string]any `json:"apps"`
		Features []map[string]any `json:"features"`
	}
	if err := json.Unmarshal(raw, &delivered); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if _, has := delivered.Apps[0]["signal"]; has || delivered.Apps[0]["revision"] == "" || len(delivered.Apps[0]) != 8 {
		t.Errorf("the app is delivered as %v, want its six fields, its revision and its config digest", delivered.Apps[0])
	}
	if f := delivered.Features; f[0]["signal"] != "door=open" || f[0]["prestage"] != true || f[0]["revision"] != alarm.Revision || len(f[0]) != 11 {
		t.Errorf("alarm is delivered as %v, want the app with signal, revision, config_digest, prestage and entitled", f[0])
	} else if signal, has := f[1]["signal"]; !has || signal != nil {
		t.Errorf("zebra is delivered as %v, want its signal null", f[1])
	}
	// What is stored reads back as it was worked out.
	stored, err := json.Marshal(got.Desired)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var back fleets.Desired
	if err := json.Unmarshal(stored, &back); err != nil || !reflect.DeepEqual(back, got.Desired) {
		t.Errorf("the desired state reads back as %+v (%v), want %+v", back, err, got.Desired)
	}

	// A device without a release has no feature to get or to ask for, and
	// an add for it is named; so is none of another device's.
	bare := fleets.WorkOut(fleets.Device{DID: "d2", DeviceType: "demo-a", Labels: map[string]string{}}, in, 9)
	if len(bare.Desired.Features) != 0 || len(bare.Desired.AvailableFeatures) != 0 || bare.Desired.Features == nil || bare.Desired.AvailableFeatures == nil {
		t.Errorf("a device without a release has the features %+v and the available ones %+v, want none of either, as empty lists", bare.Desired.Features, bare.Desired.AvailableFeatures)
	}
	if cs := bare.Conditions; len(cs) != 1 || cs[0].Type != fleets.ConditionUnknownFeature || !strings.Contains(cs[0].Message, `"zebra"`) || !strings.Contains(cs[0].Message, "no release") {
		t.Errorf("the conditions are %+v, want one of the type UnknownFeature naming zebra and that there is no release", cs)
	}
}

// A feature the device gets is rendered as an app is: one whose config file
// cannot be rendered for the device holds the whole desired state, whether
// an operator added it or the device is only entitled to it.
func TestWorkOutKeepsThePreviousDesiredStateForAFeatureTheDeviceGetsThatCannotBeRendered(t *testing.T) {
	t.Parallel()
	broken := configApp("broken", "/etc/broken.conf", "{{.values.missing}}\n")
	broken.Class = catalog.ClassFeatureOnDemand
	old, release := "r0", "r1"
	base := fleets.Inputs{
		DeviceTypes: []catalog.DeviceType{{Name: "demo-a", DefaultRelease: &release}},
		Releases: []catalog.Release{{Name: "r1", DeviceType: "demo-a", Apps: []catalog.App{
			configApp("base", "/etc/base.conf", "b\n"), broken,
		}}},
	}
	previous := fleets.Desired{Release: &old, Apps: []catalog.App{}, Features: []fleets.Feature{}, AvailableFeatures: []fleets.AvailableFeature{}, Change: 3}
	device := fleets.Device{DID: "d1", DeviceType: "demo-a", Labels: map[string]string{}, Desired: previous}

	wants := map[string]func(in *fleets.Inputs){
		"an entitlement alone": func(in *fleets.Inputs) {
			in.Entitlements = []fleets.FeatureEntitlement{{DID: "d1", Feature: "broken"}}
		},
		"an add to the device": func(in *fleets.Inputs) {
			in.FeatureAdds = []fleets.FeatureAdd{{DID: "d1", Feature: "broken"}}
		},
	}
	for name, give := range wants {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := base
			give(&in)
			got := fleets.WorkOut(device, in, 9)
			if !reflect.DeepEqual(got.Desired, previous) {
				t.Errorf("the desired state is %+v, want the previous one, %+v", got.Desired, previous)
			}
			cs := got.Conditions
			if len(cs) != 1 || cs[0].Type != fleets.ConditionRenderError {
				t.Fatalf("the conditions are %+v, want one of the type render-error", cs)
			}
			for _, m := range []string{`"r1"`, `"broken"`, "/etc/broken.conf", ".values.missing", "the previous desired state stays in force"} {
				if !strings.Contains(cs[0].Message, m) {
					t.Errorf("the render-error message %q does not name %s", cs[0].Message, m)
				}
			}
		})
	}

	// Without the entitlement or the add the feature is only available, and
	// the device is worked out.
	got := fleets.WorkOut(device, base, 9)
	if len(got.Conditions) != 0 || got.Desired.Release == nil || *got.Desired.Release != "r1" || got.Desired.Change != 9 ||
		len(got.Desired.Apps) != 1 || len(got.Desired.Features) != 0 ||
		!reflect.DeepEqual(got.Desired.AvailableFeatures, []fleets.AvailableFeature{{Name: "broken"}}) {
		t.Errorf("without the feature the device is %+v with the conditions %+v, want r1 under change 9, base, and broken available", got.Desired, got.Conditions)
	}
}

func TestWorkOutGivesADeviceTheMetricsOfItsOverrideElseOfItsFleetElseOffAtTenSeconds(t *testing.T) {
	t.Parallel()
	setting := func(enabled bool, interval int64) *fleets.Metrics {
		return &fleets.Metrics{Enabled: enabled, IntervalSeconds: interval}
	}
	for _, tt := range []struct {
		name     string
		fleet    *fleets.Metrics
		override *fleets.Metrics
		want     fleets.Metrics
	}{
		{"a device without a fleet and without an override is off at 10 s", nil, nil, fleets.Metrics{Enabled: false, IntervalSeconds: 10}},
		{"a member of a fleet that is on at 5 s is on at 5 s", setting(true, 5), nil, fleets.Metrics{Enabled: true, IntervalSeconds: 5}},
		{"an override that is off holds in place of the fleet's", setting(true, 5), setting(false, 10), fleets.Metrics{Enabled: false, IntervalSeconds: 10}},
		{"an override that is on at 2 s holds in place of a fleet that is off", setting(false, 10), setting(true, 2), fleets.Metrics{Enabled: true, IntervalSeconds: 2}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := fleets.Inputs{DeviceTypes: []catalog.DeviceType{{Name: "demo-a"}}}
			if tt.fleet != nil {
				in.Fleets = []fleets.Fleet{{Name: "all", DeviceType: "demo-a", Selector: map[string]string{}, Metrics: *tt.fleet}}
			}
			device := fleets.Device{DID: "d1", DeviceType: "demo-a", Labels: map[string]string{}, MetricsOverride: tt.override}

			got := fleets.WorkOut(device, in, 7)
			if got.Desired.Metrics != tt.want || got.Desired.Change != 7 {
				t.Errorf("the desired state has the metrics %+v under the change %d, want %+v under 7", got.Desired.Metrics, got.Desired.Change, tt.want)
			}
			if (tt.fleet != nil) != (got.Fleet != nil) {
				t.Errorf("the device is in the fleet %v, want it in a fleet: %t", got.Fleet, tt.fleet != nil)
			}

			// The desired state is stored with its metrics and reads back so.
			raw, err := json.Marshal(got.Desired)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			var stored struct {
				Metrics map[string]any `json:"metrics"`
			}
			if err := json.Unmarshal(raw, &stored); err != nil {
				t.Fatalf("decode %s: %v", raw, err)
			}
			if want := map[string]any{"enabled": tt.want.Enabled, "interval_seconds": float64(tt.want.IntervalSeconds)}; !reflect.DeepEqual(stored.Metrics, want) {
				t.Errorf("the desired state is stored with the metrics %v, want %v: %s", stored.Metrics, want, raw)
			}
			var back fleets.Desired
			if err := json.Unmarshal(raw, &back); err != nil || !reflect.DeepEqual(back, got.Desired) {
				t.Errorf("the desired state reads back as %+v (%v), want %+v", back, err, got.Desired)
			}
		})
	}
}

// front is the registry front the tests' fleet service is told of.
var front = fleets.Registry{PublicURL: "https://reg.example.com", CredentialURL: "https://cred.example.com"}

func imageApp(name, image string) catalog.App {
	return catalog.App{Name: name, Class: catalog.ClassIndependent, Image: &image, Activation: catalog.ActivationRestart}
}

func TestADeviceIsGivenEveryImageThroughTheRegistryFrontWhenOneIsSet(t *testing.T) {
	t.Parallel()
	release := "r1"
	feature := imageApp("lane", "quay.io/acme/lane:1.2@"+digest)
	feature.Class = catalog.ClassFeatureOnDemand
	featureRevision, featureConfig := fleets.AppRevision(feature)
	desired := fleets.Desired{
		Release: &release, UpdateMode: fleets.UpdateModeSafe, Change: 7,
		Apps: []catalog.App{
			imageApp("app", "quay.io/acme/app@"+digest),
			{Name: "files", Class: catalog.ClassIndependent, Activation: catalog.ActivationNone, ConfigFiles: []catalog.ConfigFile{{Path: "/etc/a.conf", Content: "level=1\n"}}},
			imageApp("hub", "acme/app@"+digest),
			imageApp("one", "nginx@"+digest),
			imageApp("port", "localhost:5000/app@"+digest),
		},
		Features: []fleets.Feature{{App: feature, Revision: featureRevision, ConfigDigest: featureConfig}},
	}

	got := fleets.Deliver(desired, "ghcr.io/acme/os", digest, front)
	plain := fleets.Deliver(desired, "ghcr.io/acme/os", digest, fleets.Registry{})

	// The front's host stands in place of the registry, which the device is
	// not told.
	if got.OSImage == nil || *got.OSImage != "reg.example.com/acme/os@"+digest {
		t.Errorf("the OS image is %v, want it under the front by its path", deref(got.OSImage))
	}
	for i, want := range []string{
		"reg.example.com/acme/app@" + digest,
		"",
		"reg.example.com/acme/app@" + digest,
		"reg.example.com/library/nginx@" + digest,
		"reg.example.com/app@" + digest,
	} {
		if image := got.Apps[i].Image; (want == "") != (image == nil) || (image != nil && *image != want) {
			t.Errorf("the image of %s is %q, want %q", got.Apps[i].Name, deref(image), want)
		}
		if got.Apps[i].Revision != plain.Apps[i].Revision || got.Apps[i].ConfigDigest != plain.Apps[i].ConfigDigest || got.Apps[i].Revision == "" {
			t.Errorf("the revision of %s is %s over %s, want those without a front, %s over %s",
				got.Apps[i].Name, got.Apps[i].Revision, got.Apps[i].ConfigDigest, plain.Apps[i].Revision, plain.Apps[i].ConfigDigest)
		}
	}
	if f := got.Features[0]; deref(f.Image) != "reg.example.com/acme/lane:1.2@"+digest || f.Revision != featureRevision || f.ConfigDigest != featureConfig {
		t.Errorf("the feature is given with the image %q and the revision %s, want it under the front, tag kept, with the revision %s", deref(f.Image), f.Revision, featureRevision)
	}
	if got.RegistryHost != "reg.example.com" || got.RegistryCredentialURL != "https://cred.example.com" {
		t.Errorf("registry_host is %q and registry_credential_url %q, want reg.example.com and https://cred.example.com", got.RegistryHost, got.RegistryCredentialURL)
	}
	// What is stored is not what was rewritten.
	if *desired.Apps[0].Image != "quay.io/acme/app@"+digest || *desired.Features[0].Image != "quay.io/acme/lane:1.2@"+digest {
		t.Errorf("delivering changed the stored references: %q, %q", *desired.Apps[0].Image, *desired.Features[0].Image)
	}

	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"registry_host":"reg.example.com"`) || !strings.Contains(string(raw), `"registry_credential_url":"https://cred.example.com"`) {
		t.Errorf("the desired state is written without the front's two fields: %s", raw)
	}

	// A front on a port of its own is named with it, and an OS image
	// repository that is no reference is left as it is.
	ported := fleets.Deliver(desired, "ghcr.io/acme/os", digest, fleets.Registry{PublicURL: "https://reg.example.com:8443", CredentialURL: "https://cred.example.com"})
	if deref(ported.OSImage) != "reg.example.com:8443/acme/os@"+digest || ported.RegistryHost != "reg.example.com:8443" {
		t.Errorf("with a front on port 8443 the OS image is %q and registry_host %q", deref(ported.OSImage), ported.RegistryHost)
	}
	if odd := fleets.Deliver(desired, "Not A Repository", digest, front); deref(odd.OSImage) != "Not A Repository@"+digest {
		t.Errorf("an OS image repository that is no reference is given as %q, want as it is", deref(odd.OSImage))
	}
}

func TestADeviceIsGivenTheReleasesOwnReferencesWithoutARegistryFront(t *testing.T) {
	t.Parallel()
	release := "r1"
	desired := fleets.Desired{Release: &release, UpdateMode: fleets.UpdateModeSafe, Change: 7, Apps: []catalog.App{imageApp("app", "quay.io/acme/app@"+digest)}}

	raw, err := json.Marshal(fleets.Deliver(desired, "ghcr.io/acme/os", digest, fleets.Registry{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"registry_host", "registry_credential_url"} {
		if strings.Contains(string(raw), key) {
			t.Errorf("the desired state names %s without a front: %s", key, raw)
		}
	}
	for _, want := range []string{`"os_image":"ghcr.io/acme/os@` + digest + `"`, `"image":"quay.io/acme/app@` + digest + `"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the desired state does not hold %s: %s", want, raw)
		}
	}
	// One of the two addresses alone is no front.
	if half := fleets.Deliver(desired, "ghcr.io/acme/os", digest, fleets.Registry{PublicURL: "https://reg.example.com"}); deref(half.OSImage) != "ghcr.io/acme/os@"+digest || half.RegistryHost != "" {
		t.Errorf("with one address alone the OS image is %q and registry_host %q, want as without a front", deref(half.OSImage), half.RegistryHost)
	}
}

// upstreamPort is the type of the condition an earlier version gave a
// device whose change named an image of a registry with a port behind a
// front, and held back.
const upstreamPort = "upstream-port"

// imagesOf returns the images of the apps and the features of d's desired
// state.
func imagesOf(d fleets.Device) []string {
	var images []string
	for _, a := range d.Desired.Apps {
		images = append(images, deref(a.Image))
	}
	for _, f := range d.Desired.Features {
		images = append(images, deref(f.Image))
	}
	return images
}

// The work-out does not depend on a front: a device behind one is given
// every image by its path, which a registry with a port has too.
func TestWorkOutTakesAChangeNamingAnImageOfARegistryWithAPortBehindAFront(t *testing.T) {
	t.Parallel()
	feature := imageApp("lane", "registry.example:5000/lane@"+digest)
	feature.Class = catalog.ClassFeatureOnDemand
	for _, tc := range []struct {
		name       string
		repository string
		apps       []catalog.App
		adds       []fleets.FeatureAdd
		// image is the app's or feature's image, "" when the OS image is
		// the one with a port.
		image string
	}{
		{"an app's image", "ghcr.io/ns/os", []catalog.App{imageApp("app", "localhost:5000/app@"+digest)}, nil, "localhost:5000/app@" + digest},
		{"the device type's OS image repository", "registry.example:5000/os", nil, nil, ""},
		{"a feature's image", "ghcr.io/ns/os", []catalog.App{feature}, []fleets.FeatureAdd{{DID: "d1", Feature: "lane"}}, "registry.example:5000/lane@" + digest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before, after := "r0", "r1"
			in := fleets.Inputs{
				DeviceTypes: []catalog.DeviceType{{Name: "demo-a", OSImageRepository: tc.repository, DefaultRelease: &after}},
				Releases:    []catalog.Release{{Name: "r1", DeviceType: "demo-a", OSImageDigest: digest, Apps: tc.apps}},
				FeatureAdds: tc.adds,
			}
			d := fleets.Device{DID: "d1", DeviceType: "demo-a", Desired: fleets.Desired{Release: &before, UpdateMode: fleets.UpdateModeAutomatic, Change: 4}}

			got := fleets.WorkOut(d, in, 9)

			if releaseOf(got) != "r1" || got.Desired.Change != 9 {
				t.Errorf("the device is on %q under change %d, want r1 under 9", releaseOf(got), got.Desired.Change)
			}
			if tc.image != "" && !slices.Contains(imagesOf(got), tc.image) {
				t.Errorf("the desired state's images are %v, want %s among them", imagesOf(got), tc.image)
			}
			if held := conditionsOf(got, upstreamPort); len(held) != 0 {
				t.Errorf("the device has the conditions %+v, want none of the type upstream-port", held)
			}
		})
	}
}

// heldBackByAnEarlierVersion stores the device did of demo-a as an earlier
// version left one it held back from r2: its desired state on r1, as it was
// before r2 became the default release, and the condition upstream-port. It
// returns the device as the fleet service then shows it. The device is added
// on r1 and r2 made the default, which the fleet service works out; the
// earlier version's state is written into the database after that, past the
// store, as only an earlier version writes it.
func heldBackByAnEarlierVersion(t *testing.T, svc *fleetdtest.Service, did string) fleets.Device {
	t.Helper()
	db := svc.Server.DB().SqlDB
	waitForDevice(t, svc, did, "on r1", func(d fleets.Device) bool { return releaseOf(d) == "r1" })
	var onR1 string
	if err := db.QueryRow(`SELECT desired FROM devices WHERE did = ?`, did).Scan(&onR1); err != nil {
		t.Fatalf("read the desired state of %s: %v", did, err)
	}
	setDefaultRelease(t, svc, "demo-a", "r2")
	waitForDevice(t, svc, did, "on r2", func(d fleets.Device) bool { return releaseOf(d) == "r2" })
	conditions, err := json.Marshal([]fleets.Condition{{Type: upstreamPort,
		Message: "release \"r2\": image localhost:5000/app@" + digest + " names a registry with a port"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE devices SET desired = ?, conditions = ? WHERE did = ?`, onR1, string(conditions), did); err != nil {
		t.Fatalf("store %s as an earlier version left it: %v", did, err)
	}
	stored := showDeviceObject(t, svc, did)
	if releaseOf(stored) != "r1" || len(conditionsOf(stored, upstreamPort)) != 1 {
		t.Fatalf("the device stored as an earlier version left it shows %+v, want r1 and the condition upstream-port", stored)
	}
	return stored
}

func TestADeviceKeepsTheConditionUpstreamPortAnEarlierVersionGaveAndItsDesiredStateUntilAChangeWorksItOut(t *testing.T) {
	svc := startWithCatalog(t)
	setDefaultRelease(t, svc, "demo-a", "r1")
	d1, d2 := didOf(1), didOf(2)
	mustAddDevice(t, svc, d1, "demo-a", map[string]string{"zone": "a"})
	mustAddDevice(t, svc, d2, "demo-a", map[string]string{"zone": "a"})
	stored := heldBackByAnEarlierVersion(t, svc, d1)

	// Reading it, and a change that works out another device alone, leave
	// it as stored.
	before := lastChange(t, svc)
	changeDevice(t, svc, http.MethodPatch, d2, "/labels", map[string]any{"zone": "b"})
	if lastChange(t, svc) <= before {
		t.Fatalf("the change of %s's labels took no change number", d2)
	}
	for range 3 {
		if got := showDeviceObject(t, svc, d1); !reflect.DeepEqual(got.Desired, stored.Desired) || !reflect.DeepEqual(got.Conditions, stored.Conditions) {
			t.Fatalf("before a change worked it out the device shows the desired state %+v and the conditions %+v, want as stored: %+v and %+v",
				got.Desired, got.Conditions, stored.Desired, stored.Conditions)
		}
	}

	// A change of the device works it out: it takes r2 under that change,
	// and the condition is gone.
	changeDevice(t, svc, http.MethodPatch, d1, "/labels", map[string]any{"zone": "b"})
	got := showDeviceObject(t, svc, d1)
	if releaseOf(got) != "r2" || got.Desired.Change != lastChange(t, svc) || got.Desired.Change <= stored.Desired.Change {
		t.Errorf("after the change the device is on %q under change %d, want r2 under the last change %d", releaseOf(got), got.Desired.Change, lastChange(t, svc))
	}
	if held := conditionsOf(got, upstreamPort); len(held) != 0 {
		t.Errorf("after the change the device has the conditions %+v, want none of the type upstream-port", held)
	}
}

func TestAStartWorksOutADeviceAnEarlierVersionLeftWithTheConditionUpstreamPort(t *testing.T) {
	svc := startWithCatalog(t)
	setDefaultRelease(t, svc, "demo-a", "r1")
	d1 := didOf(1)
	mustAddDevice(t, svc, d1, "demo-a", nil)
	stored := heldBackByAnEarlierVersion(t, svc, d1)

	// The fleet service starts on the database the earlier version left,
	// which works out every device that comes out other than stored.
	svc.Stop(t)
	again := fleetdtest.StartWith(t, fleetdtest.Config{Dir: svc.Dir, AdminToken: svc.AdminToken})
	got := showDeviceObject(t, again, d1)
	if releaseOf(got) != "r2" || got.Desired.Change != lastChange(t, again) || got.Desired.Change <= stored.Desired.Change {
		t.Errorf("after the start the device is on %q under change %d, want r2 under the last change %d", releaseOf(got), got.Desired.Change, lastChange(t, again))
	}
	if held := conditionsOf(got, upstreamPort); len(held) != 0 {
		t.Errorf("after the start the device has the conditions %+v, want none of the type upstream-port", held)
	}
}

func TestWorkOutDropsTheConditionUpstreamPortAnEarlierVersionGaveWithTheNextChange(t *testing.T) {
	t.Parallel()
	before, after := "r0", "r1"
	in := fleets.Inputs{
		DeviceTypes: []catalog.DeviceType{{Name: "demo-a", OSImageRepository: "ghcr.io/ns/os", DefaultRelease: &after}},
		Releases:    []catalog.Release{{Name: "r1", DeviceType: "demo-a", OSImageDigest: digest, Apps: []catalog.App{imageApp("app", "localhost:5000/app@"+digest)}}},
	}
	// The device was held back from r1 by an earlier version.
	d := fleets.Device{DID: "d1", DeviceType: "demo-a", Labels: map[string]string{"zone": "a"},
		Conditions: []fleets.Condition{{Type: upstreamPort, Message: "release \"r1\": image localhost:5000/app@" + digest + " names a registry with a port"}},
		Desired:    fleets.Desired{Release: &before, UpdateMode: fleets.UpdateModeAutomatic, Change: 4}}

	// A change of its labels works its desired state out anew.
	d.Labels["zone"] = "b"
	got := fleets.WorkOut(d, in, 10)

	if releaseOf(got) != "r1" || got.Desired.Change != 10 {
		t.Errorf("the device is on %q under change %d, want r1 under 10", releaseOf(got), got.Desired.Change)
	}
	if held := conditionsOf(got, upstreamPort); len(held) != 0 {
		t.Errorf("the device has the conditions %+v, want none of the type upstream-port", held)
	}
}
