package fleetd_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"
	"github.com/txsvc/apikit"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// workOutPatience is how long the fleet service has to work an entitlement's
// end in once its clock is past it; the tests' pass runs every passInterval.
const (
	workOutPatience = 5 * time.Second
	passInterval    = 20 * time.Millisecond
)

// createReleaseWithFeatures adds a release of demo-a with the app gateway and
// three features: lane-assist, with the signal lane=marked and a config file
// that takes the fleet's config value level, parking, without a signal, and
// trailer, with the signal hitch=coupled.
func createReleaseWithFeatures(t *testing.T, svc *fleetdtest.Service, name string) {
	t.Helper()
	image := func(app string) *string {
		ref := "ghcr.io/ns/" + app + "@" + osDigest("1")
		return &ref
	}
	lane, hitch := "lane=marked", "hitch=coupled"
	_, err := svc.Server.Catalog().CreateRelease(context.Background(), catalog.Release{
		Name: name, DeviceType: "demo-a", OSImageDigest: osDigest("a"),
		Apps: []catalog.App{
			{Name: "trailer", Class: catalog.ClassFeatureOnDemand, Image: image("trailer"), Activation: catalog.ActivationRestart, Signal: &hitch},
			{Name: "gateway", Class: catalog.ClassIndependent, Image: image("gateway"), Activation: catalog.ActivationRestart},
			{
				Name: "parking", Class: catalog.ClassFeatureOnDemand, Image: image("parking"), Activation: catalog.ActivationNone,
			},
			{
				Name: "lane-assist", Class: catalog.ClassFeatureOnDemand, Image: image("lane-assist"), Activation: catalog.ActivationReload, Signal: &lane,
				ConfigFiles: []catalog.ConfigFile{{Path: "/etc/lane.conf", Content: "level={{.values.level}}\n"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("create the release %s: %v", name, err)
	}
}

// desiredFeatures is what a device's desired state says of features, stored
// or delivered.
type desiredFeatures struct {
	Change int64 `json:"change"`
	Apps   []struct {
		Name  string `json:"name"`
		Class string `json:"class"`
	} `json:"apps"`
	Features          []map[string]any `json:"features"`
	AvailableFeatures []map[string]any `json:"available_features"`
}

// names returns the names of the features of the desired state.
func (d desiredFeatures) names() []string {
	names := []string{}
	for _, f := range d.Features {
		names = append(names, f["name"].(string))
	}
	return names
}

// featuresOf reads the desired state of the device did as GET
// /api/v1/devices/<did> shows it, which must hold both lists of features, and
// the device's conditions.
func featuresOf(t *testing.T, svc *fleetdtest.Service, did string) (desiredFeatures, []map[string]string) {
	t.Helper()
	var shown struct {
		Desired    json.RawMessage     `json:"desired"`
		Conditions []map[string]string `json:"conditions"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices/"+did, nil, http.StatusOK), &shown)
	var d desiredFeatures
	fleetdtest.Decode(t, shown.Desired, &d)
	if d.Features == nil || d.AvailableFeatures == nil {
		t.Fatalf("the desired state of %s is %s, want features and available_features, each a list", did, shown.Desired)
	}
	return d, shown.Conditions
}

func TestPutsAddedAndEntitledFeaturesIntoTheDesiredStateAndNamesTheOthersAsAvailable(t *testing.T) {
	t.Parallel()
	b, svc, device := startWithDevice(t, fleetdtest.Config{NoNudges: true})
	ctx := context.Background()
	createReleaseWithFeatures(t, svc, "r1")
	mustDo(t, svc, http.MethodPatch, "/api/v1/device-types/demo-a", map[string]any{"default_release": "r1"}, http.StatusOK)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "leads", "device_type": "demo-a", "release": "r1", "selector": map[string]string{"role": "lead"},
		"config_values": map[string]string{"level": "3"},
	}, http.StatusCreated)
	mustDo(t, svc, http.MethodPatch, "/api/v1/devices/"+firstApproved+"/labels", map[string]string{"role": "lead"}, http.StatusOK)
	approve(t, svc, secondApproved)

	// Before anything is added or granted, every feature of the release is
	// one the device could ask for, and none is among its apps.
	none, _ := featuresOf(t, svc, firstApproved)
	available := []map[string]any{
		{"name": "lane-assist", "signal": "lane=marked"},
		{"name": "parking", "signal": nil},
		{"name": "trailer", "signal": "hitch=coupled"},
	}
	if len(none.Features) != 0 || !reflect.DeepEqual(none.AvailableFeatures, available) {
		t.Errorf("without an add or an entitlement the features are %v and the available ones %v, want none and %v", none.Features, none.AvailableFeatures, available)
	}
	if len(none.Apps) != 1 || none.Apps[0].Name != "gateway" {
		t.Errorf("the apps are %v, want gateway alone: a feature is no app of the desired state", none.Apps)
	}

	feats := svc.Server.Features()
	if err := feats.AddToFleet(ctx, "leads", "lane-assist", true); err != nil {
		t.Fatalf("add lane-assist to the fleet: %v", err)
	}
	if _, err := feats.Grant(ctx, firstApproved, "parking", nil, "tester"); err != nil {
		t.Fatalf("grant parking: %v", err)
	}
	// A feature no release of the device lists, added and granted.
	if err := feats.AddToDevice(ctx, firstApproved, "sunroof", false); err != nil {
		t.Fatalf("add sunroof to the device: %v", err)
	}
	if _, err := feats.Grant(ctx, firstApproved, "heated-seats", nil, "tester"); err != nil {
		t.Fatalf("grant heated-seats: %v", err)
	}

	got, conditions := featuresOf(t, svc, firstApproved)
	if names := got.names(); !reflect.DeepEqual(names, []string{"lane-assist", "parking"}) {
		t.Fatalf("the features are %v, want lane-assist and parking", got.Features)
	}
	laneImage, parkingImage := "ghcr.io/ns/lane-assist@"+osDigest("1"), "ghcr.io/ns/parking@"+osDigest("1")
	wantFeatures := []map[string]any{
		{
			"name": "lane-assist", "class": "feature-on-demand", "image": laneImage, "activation": "reload", "min_os_version": nil,
			"config_files": []any{map[string]any{"path": "/etc/lane.conf", "content": "level=3\n"}},
			"signal":       "lane=marked", "prestage": true, "entitled": false,
		},
		{
			"name": "parking", "class": "feature-on-demand", "image": parkingImage, "activation": "none", "min_os_version": nil,
			"config_files": []any{},
			"signal":       nil, "prestage": false, "entitled": true,
		},
	}
	for i, f := range got.Features {
		for _, key := range []string{"revision", "config_digest"} {
			if digest, _ := f[key].(string); !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
				t.Errorf("the feature %v has the %s %v, want a SHA-256 digest", f["name"], key, f[key])
			}
			delete(f, key)
		}
		if !reflect.DeepEqual(f, wantFeatures[i]) {
			t.Errorf("the feature is %v, want %v", f, wantFeatures[i])
		}
	}
	if want := []map[string]any{{"name": "trailer", "signal": "hitch=coupled"}}; !reflect.DeepEqual(got.AvailableFeatures, want) {
		t.Errorf("the available features are %v, want %v", got.AvailableFeatures, want)
	}
	if len(got.Apps) != 1 || got.Apps[0].Name != "gateway" {
		t.Errorf("the apps are %v, want gateway alone", got.Apps)
	}
	if got.Change <= none.Change {
		t.Errorf("the desired state has the change %d after the adds, want a later one than %d", got.Change, none.Change)
	}
	// The added feature the release does not list is named; the entitlement
	// for one is the device's right all the same, and no fault.
	if len(conditions) != 1 || conditions[0]["type"] != "UnknownFeature" ||
		!strings.Contains(conditions[0]["message"], `"sunroof"`) || !strings.Contains(conditions[0]["message"], `"r1"`) {
		t.Errorf("the conditions are %v, want one of the type UnknownFeature naming sunroof and r1", conditions)
	}

	// A device that is no member of the fleet and holds no entitlement has
	// none of them.
	other, otherConditions := featuresOf(t, svc, secondApproved)
	if len(other.Features) != 0 || !reflect.DeepEqual(other.AvailableFeatures, available) || len(otherConditions) != 0 {
		t.Errorf("a device outside the fleet has the features %v, the available ones %v and the conditions %v, want none, %v and none",
			other.Features, other.AvailableFeatures, otherConditions, available)
	}

	// The device is given both lists as they are stored.
	device.Subscribe(t, "fleet/"+firstApproved)
	_, raw := desiredOf(t, device, firstApproved)
	var delivered, stored desiredFeatures
	fleetdtest.Decode(t, raw, &delivered)
	stored, _ = featuresOf(t, svc, firstApproved)
	if !reflect.DeepEqual(delivered, stored) {
		t.Errorf("the device is given %s, want the change, apps, features and available features as stored, %+v", raw, stored)
	}
	var app struct {
		Apps []map[string]any `json:"apps"`
	}
	fleetdtest.Decode(t, raw, &app)
	if _, has := app.Apps[0]["signal"]; has || app.Apps[0]["revision"] == nil {
		t.Errorf("the device is given the app %v, want its revision and no signal", app.Apps[0])
	}

	// A start of the fleet service works nothing out anew: the features
	// stay, under the change number they had.
	svc.Stop(t)
	svc = fleetdtest.StartWith(t, fleetdtest.Config{Dir: svc.Dir, AdminToken: svc.AdminToken, Broker: b, NoNudges: true})
	if again, _ := featuresOf(t, svc, firstApproved); !reflect.DeepEqual(again, stored) {
		t.Errorf("after a start the desired state is %+v, want it as it was, %+v", again, stored)
	}
}

func TestWorksTheDesiredStateOutAgainAndNudgesWhenAFeatureOrAnEntitlementComesOrGoes(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	_, svc, device := startWithDevice(t, fleetdtest.Config{Now: clock.Now, EntitlementPassInterval: passInterval})
	ctx := context.Background()
	createReleaseWithFeatures(t, svc, "r1")
	device.Subscribe(t, "fleet/"+firstApproved)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "all", "device_type": "demo-a", "release": "r1", "config_values": map[string]string{"level": "3"},
	}, http.StatusCreated)
	expectNudge(t, device, firstApproved, "after the fleet was created")
	feats := svc.Server.Features()

	last, _ := featuresOf(t, svc, firstApproved)
	// changed fails the test unless the device's desired state got a later
	// change number, holds the features want, and the device was nudged.
	changed := func(after string, want ...string) {
		t.Helper()
		now, _ := featuresOf(t, svc, firstApproved)
		if now.Change <= last.Change || !reflect.DeepEqual(now.names(), append([]string{}, want...)) {
			t.Fatalf("%s the desired state has the change %d and the features %v, want a later change than %d and %v", after, now.Change, now.names(), last.Change, want)
		}
		expectNudge(t, device, firstApproved, after)
		last = now
	}
	// unchanged fails the test unless the device's desired state is as it
	// was, under the same change number.
	unchanged := func(after string) {
		t.Helper()
		if now, _ := featuresOf(t, svc, firstApproved); !reflect.DeepEqual(now, last) {
			t.Fatalf("%s the desired state is %+v, want it unchanged, %+v", after, now, last)
		}
	}

	if err := feats.AddToDevice(ctx, firstApproved, "parking", false); err != nil {
		t.Fatalf("add parking to the device: %v", err)
	}
	changed("after a feature was added to the device", "parking")
	if err := feats.AddToDevice(ctx, firstApproved, "parking", false); err != nil {
		t.Fatalf("add parking to the device again: %v", err)
	}
	unchanged("after the same feature was added again")
	if err := feats.AddToFleet(ctx, "all", "parking", false); err != nil {
		t.Fatalf("add parking to the fleet: %v", err)
	}
	unchanged("after the device's fleet was added a feature the device has")
	if removed, err := feats.RemoveFromDevice(ctx, firstApproved, "parking"); err != nil || !removed {
		t.Fatalf("remove parking from the device: removed %v, %v", removed, err)
	}
	unchanged("after one of the two adds of a feature was removed")
	if removed, err := feats.RemoveFromFleet(ctx, "all", "parking"); err != nil || !removed {
		t.Fatalf("remove parking from the fleet: removed %v, %v", removed, err)
	}
	changed("after the feature was removed from the fleet")
	if removed, err := feats.RemoveFromFleet(ctx, "all", "parking"); err != nil || removed {
		t.Fatalf("remove parking from the fleet again: removed %v, %v, want nothing removed", removed, err)
	}
	unchanged("after a feature that was not added was removed")

	// An entitlement holds until its end, which the fleet service finds by
	// its own clock.
	end := clock.Now().Add(time.Hour)
	if _, err := feats.Grant(ctx, firstApproved, "lane-assist", &end, "tester"); err != nil {
		t.Fatalf("grant lane-assist: %v", err)
	}
	changed("after an entitlement was granted", "lane-assist")
	if entitled, _ := last.Features[0]["entitled"].(bool); !entitled {
		t.Errorf("the granted feature is %v, want it entitled", last.Features[0])
	}
	clock.Advance(time.Hour - time.Second)
	// A pass at this time, which is what the fleet service runs every
	// passInterval, ends nothing.
	if ended, err := feats.EndEntitlements(ctx); err != nil || ended != 0 {
		t.Fatalf("a pass a second before the entitlement's end ended %d entitlements (%v), want none", ended, err)
	}
	unchanged("a second before the entitlement's end")
	clock.Advance(2 * time.Second)
	deadline := time.Now().Add(workOutPatience)
	for {
		if now, _ := featuresOf(t, svc, firstApproved); len(now.Features) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the feature is still in the desired state %s after its entitlement ended", workOutPatience)
		}
		time.Sleep(passInterval)
	}
	changed("after the entitlement ended")

	if _, err := feats.Grant(ctx, firstApproved, "lane-assist", nil, "tester"); err != nil {
		t.Fatalf("grant lane-assist without an end: %v", err)
	}
	changed("after an entitlement without an end was granted", "lane-assist")
	if err := feats.Revoke(ctx, firstApproved, "lane-assist"); err != nil {
		t.Fatalf("revoke lane-assist: %v", err)
	}
	changed("after the entitlement was revoked")
	expectNothing(t, device, "after every change had its one nudge")
}

// startBesideABroker starts a fleet service with cfg beside a broker that
// does not run: the service signs its devices' certificates under the
// broker's CA, which is the test's own, so that tests of the REST API alone
// run beside one another, and nothing reaches a device.
func startBesideABroker(t *testing.T, cfg fleetdtest.Config) *fleetdtest.Service {
	t.Helper()
	cfg.Broker, cfg.NoNudges = fleetdtest.NewBroker(t), true
	return fleetdtest.StartWith(t, cfg)
}

// refusedAs fails the test unless the answer status and raw is the error
// envelope of the status want with the error type wantType, and returns its
// message.
func refusedAs(t *testing.T, what string, status int, raw []byte, want int, wantType string) string {
	t.Helper()
	if status != want {
		t.Fatalf("%s: status %d, want %d %s: %s", what, status, want, wantType, raw)
	}
	e := fleetdtest.DecodeError(t, raw)
	if e.Error.Code != want || e.Error.ErrorType != wantType || e.Error.Message == "" {
		t.Errorf("%s: error %+v, want the code %d, the error type %s and a message", what, e.Error, want, wantType)
	}
	return e.Error.Message
}

// addedFeatures returns the features added to what GET path shows, a fleet
// or a device, each as "<feature> prestage=<bool>", and fails the test
// unless the answer holds the list features.
func addedFeatures(t *testing.T, svc *fleetdtest.Service, path string) []string {
	t.Helper()
	var shown struct {
		Features []struct {
			Feature  string `json:"feature"`
			Prestage bool   `json:"prestage"`
		} `json:"features"`
	}
	raw := mustDo(t, svc, http.MethodGet, path, nil, http.StatusOK)
	fleetdtest.Decode(t, raw, &shown)
	if shown.Features == nil {
		t.Fatalf("GET %s answers %s, want the list features", path, raw)
	}
	added := []string{}
	for _, f := range shown.Features {
		added = append(added, fmt.Sprintf("%s prestage=%t", f.Feature, f.Prestage))
	}
	return added
}

// auditedAs returns the audit entries of action, oldest first, each as
// "<resource> by <user>".
func auditedAs(t *testing.T, svc *fleetdtest.Service, action string) []string {
	t.Helper()
	found := []string{}
	for _, e := range auditLog(t, svc) {
		if e.Action == action {
			found = append(found, e.Resource+" by "+e.User)
		}
	}
	return found
}

func TestAddsAndRemovesFeaturesOfAFleetAndOfADevice(t *testing.T) {
	t.Parallel()
	svc := startBesideABroker(t, fleetdtest.Config{})
	createDeviceType(t, svc)
	createReleaseWithFeatures(t, svc, "r1")
	for _, fleet := range []map[string]any{
		{"name": "leads", "device_type": "demo-a", "release": "r1", "selector": map[string]string{"role": "lead"}, "config_values": map[string]string{"level": "3"}},
		{"name": "tails", "device_type": "demo-a", "release": "r1", "selector": map[string]string{"role": "tail"}, "config_values": map[string]string{"level": "3"}},
		{"name": "bare", "device_type": "demo-a", "selector": map[string]string{"role": "bare"}},
	} {
		mustDo(t, svc, http.MethodPost, "/api/v1/fleets", fleet, http.StatusCreated)
	}
	approve(t, svc, firstApproved)
	mustDo(t, svc, http.MethodPatch, "/api/v1/devices/"+firstApproved+"/labels", map[string]string{"role": "lead"}, http.StatusOK)
	// The second device is in no fleet, and its device type has no default
	// release: no release is in force for it.
	approve(t, svc, secondApproved)
	operator := svc.CreateLocalUser(t, "operator")
	fleetWriter := svc.CreateToken(t, operator, "fleets:write")
	deviceWriter := svc.CreateToken(t, operator, "devices:write")
	fleetReader := svc.CreateToken(t, operator, "fleets:read", "devices:read")
	device := "/api/v1/devices/" + firstApproved
	ctx := context.Background()

	t.Run("an add is stored with whether it is pre-staged, in place of the one before, and recorded", func(t *testing.T) {
		var answer map[string]any
		status, raw := svc.Do(t, http.MethodPut, "/api/v1/fleets/leads/features/lane-assist", fleetWriter, map[string]any{"prestage": true})
		if status != http.StatusOK {
			t.Fatalf("add lane-assist to the fleet: status %d, want 200: %s", status, raw)
		}
		fleetdtest.Decode(t, raw, &answer)
		if want := map[string]any{"feature": "lane-assist", "prestage": true}; !reflect.DeepEqual(answer, want) {
			t.Errorf("the add is answered %s, want %v", raw, want)
		}
		if got := featuresOfDevice(t, svc, firstApproved); !reflect.DeepEqual(got, []string{"lane-assist prestage=true"}) {
			t.Errorf("after the add to its fleet the device's desired features are %v, want lane-assist pre-staged", got)
		}

		answer = nil
		status, raw = svc.Do(t, http.MethodPut, "/api/v1/fleets/leads/features/lane-assist", fleetWriter, map[string]any{"prestage": false})
		if status != http.StatusOK {
			t.Fatalf("add lane-assist to the fleet again: status %d, want 200: %s", status, raw)
		}
		fleetdtest.Decode(t, raw, &answer)
		if want := map[string]any{"feature": "lane-assist", "prestage": false}; !reflect.DeepEqual(answer, want) {
			t.Errorf("the second add is answered %s, want %v", raw, want)
		}
		if got, want := addedFeatures(t, svc, "/api/v1/fleets/leads"), []string{"lane-assist prestage=false"}; !reflect.DeepEqual(got, want) {
			t.Errorf("the fleet shows the features %v, want the one entry %v", got, want)
		}

		// An add without a body is one that is not pre-staged.
		status, raw = svc.Do(t, http.MethodPut, device+"/features/parking", deviceWriter, map[string]any{"prestage": true})
		if status != http.StatusOK {
			t.Fatalf("add parking to the device: status %d, want 200: %s", status, raw)
		}
		status, raw = svc.Do(t, http.MethodPut, device+"/features/trailer", deviceWriter, nil)
		if status != http.StatusOK {
			t.Fatalf("add trailer to the device without a body: status %d, want 200: %s", status, raw)
		}
		if got, want := addedFeatures(t, svc, device), []string{"parking prestage=true", "trailer prestage=false"}; !reflect.DeepEqual(got, want) {
			t.Errorf("the device shows the features %v, want %v", got, want)
		}
		if got, want := featuresOfDevice(t, svc, firstApproved), []string{"lane-assist prestage=false", "parking prestage=true", "trailer prestage=false"}; !reflect.DeepEqual(got, want) {
			t.Errorf("the device's desired features are %v, want %v", got, want)
		}
		if got := addedFeatures(t, svc, "/api/v1/devices/"+secondApproved); len(got) != 0 {
			t.Errorf("a device nothing was added to shows the features %v, want none", got)
		}
		want := []string{
			"fleets/leads/features/lane-assist by " + operator, "fleets/leads/features/lane-assist by " + operator,
			"devices/" + firstApproved + "/features/parking by " + operator, "devices/" + firstApproved + "/features/trailer by " + operator,
		}
		if got := auditedAs(t, svc, "feature.add"); !reflect.DeepEqual(got, want) {
			t.Errorf("the audit log holds the adds %v, want %v", got, want)
		}
	})

	t.Run("a remove deletes the add and is recorded, and one of a feature that was not added is answered the same", func(t *testing.T) {
		feats := svc.Server.Features()
		if err := feats.AddToFleet(ctx, "tails", "parking", true); err != nil {
			t.Fatalf("add parking to the fleet: %v", err)
		}
		if err := feats.AddToDevice(ctx, secondApproved, "heated-seats", false); err != nil {
			t.Fatalf("add heated-seats to the device: %v", err)
		}
		mustDo(t, svc, http.MethodPatch, "/api/v1/devices/"+secondApproved+"/labels", map[string]string{"role": "tail"}, http.StatusOK)
		defer mustDo(t, svc, http.MethodPatch, "/api/v1/devices/"+secondApproved+"/labels", map[string]any{"role": nil}, http.StatusOK)
		if _, err := feats.Grant(ctx, secondApproved, "parking", nil, "tester"); err != nil {
			t.Fatalf("grant parking: %v", err)
		}
		defer func() { _ = feats.Revoke(ctx, secondApproved, "parking") }()
		before := len(auditedAs(t, svc, "feature.remove"))

		status, removed := svc.Do(t, http.MethodDelete, "/api/v1/fleets/tails/features/parking", fleetWriter, nil)
		if status != http.StatusOK {
			t.Fatalf("remove parking from the fleet: status %d, want 200: %s", status, removed)
		}
		status, never := svc.Do(t, http.MethodDelete, "/api/v1/fleets/tails/features/trailer", fleetWriter, nil)
		if status != http.StatusOK {
			t.Fatalf("remove a feature that was not added: status %d, want 200: %s", status, never)
		}
		var first, second map[string]any
		fleetdtest.Decode(t, removed, &first)
		fleetdtest.Decode(t, never, &second)
		if !reflect.DeepEqual(first, map[string]any{"feature": "parking"}) || !reflect.DeepEqual(second, map[string]any{"feature": "trailer"}) {
			t.Errorf("the removes are answered %s and %s, want each its feature alone", removed, never)
		}
		if got := addedFeatures(t, svc, "/api/v1/fleets/tails"); len(got) != 0 {
			t.Errorf("after the remove the fleet shows the features %v, want none", got)
		}
		// The device is entitled to the feature, which it keeps.
		if got, want := featuresOfDevice(t, svc, secondApproved), []string{"parking prestage=false"}; !reflect.DeepEqual(got, want) {
			t.Errorf("after the remove the entitled device's desired features are %v, want %v", got, want)
		}

		status, raw := svc.Do(t, http.MethodDelete, "/api/v1/devices/"+secondApproved+"/features/heated-seats", deviceWriter, nil)
		if status != http.StatusOK {
			t.Fatalf("remove heated-seats from the device: status %d, want 200: %s", status, raw)
		}
		if got := addedFeatures(t, svc, "/api/v1/devices/"+secondApproved); len(got) != 0 {
			t.Errorf("after the remove the device shows the features %v, want none", got)
		}
		want := []string{"fleets/tails/features/parking by " + operator, "devices/" + secondApproved + "/features/heated-seats by " + operator}
		if got := auditedAs(t, svc, "feature.remove")[before:]; !reflect.DeepEqual(got, want) {
			t.Errorf("the audit log holds the removes %v, want %v: none for a feature that was not added", got, want)
		}
		// The remove that removed nothing is in the log as the request it
		// was, which no handler named.
		for _, e := range auditLog(t, svc) {
			if e.Resource == "fleets/tails/features/trailer" && !strings.HasPrefix(e.Action, http.MethodDelete+" ") {
				t.Errorf("the remove of a feature that was not added is recorded as %q, want the request's method and route", e.Action)
			}
		}
	})

	// Neither group of refusals below stores or records anything.
	unchanged := func(t *testing.T, refuse func(t *testing.T)) {
		t.Helper()
		state := func() string {
			return fmt.Sprint(addedFeatures(t, svc, "/api/v1/fleets/tails"), addedFeatures(t, svc, "/api/v1/fleets/bare"),
				addedFeatures(t, svc, "/api/v1/devices/"+secondApproved), auditedAs(t, svc, "feature.add"), auditedAs(t, svc, "feature.remove"))
		}
		before := state()
		refuse(t)
		if after := state(); after != before {
			t.Errorf("after the refusals the adds and their audit entries are %s, want them as before, %s", after, before)
		}
	}

	t.Run("an add of a feature the release in force does not list is refused", func(t *testing.T) {
		unchanged(t, func(t *testing.T) {
			tests := []struct {
				name      string
				path      string
				errorType string
				named     []string
			}{
				{"a name the fleet's release does not list", "/api/v1/fleets/tails/features/sunroof", "unknown-feature", []string{`"sunroof"`, `"r1"`}},
				{"an app of the fleet's release that is no feature", "/api/v1/fleets/tails/features/gateway", "unknown-feature", []string{`"gateway"`, `"r1"`}},
				{"a fleet without a release", "/api/v1/fleets/bare/features/parking", "unknown-feature", []string{`"parking"`, "no release"}},
				{"a device without a release", "/api/v1/devices/" + secondApproved + "/features/parking", "unknown-feature", []string{`"parking"`, "no release"}},
				{"a fleet that does not exist", "/api/v1/fleets/nope/features/parking", "unknown-fleet", []string{`"nope"`}},
				{"a DID of no device", "/api/v1/devices/" + neverEnrolled + "/features/parking", "unknown-device", []string{neverEnrolled}},
				{"what is no DID", "/api/v1/devices/nope/features/parking", "unknown-device", []string{"nope"}},
			}
			for _, tt := range tests {
				status, raw := svc.Do(t, http.MethodPut, tt.path, svc.AdminToken, map[string]any{"prestage": true})
				message := refusedAs(t, tt.name, status, raw, http.StatusNotFound, tt.errorType)
				for _, name := range tt.named {
					if !strings.Contains(message, name) {
						t.Errorf("%s: the message %q does not name %s", tt.name, message, name)
					}
				}
			}
			status, raw := svc.Do(t, http.MethodDelete, "/api/v1/fleets/nope/features/parking", svc.AdminToken, nil)
			refusedAs(t, "a remove from a fleet that does not exist", status, raw, http.StatusNotFound, "unknown-fleet")
			status, raw = svc.Do(t, http.MethodDelete, "/api/v1/devices/"+neverEnrolled+"/features/parking", svc.AdminToken, nil)
			refusedAs(t, "a remove from a DID of no device", status, raw, http.StatusNotFound, "unknown-device")
		})
	})

	t.Run("a body with another key and a credential without the permission are refused", func(t *testing.T) {
		unchanged(t, func(t *testing.T) {
			fleet, second := "/api/v1/fleets/tails/features/parking", "/api/v1/devices/"+secondApproved+"/features/parking"
			for name, body := range map[string]any{
				"a body with another key":       map[string]any{"prestage": true, "x": 1},
				"a prestage that is no boolean": map[string]any{"prestage": "yes"},
				"a body that is no object":      []string{"prestage"},
			} {
				status, raw := svc.Do(t, http.MethodPut, fleet, svc.AdminToken, body)
				refusedAs(t, name, status, raw, http.StatusBadRequest, "invalid-request")
			}
			body := map[string]any{"prestage": true}
			status, raw := svc.Do(t, http.MethodPut, fleet, fleetReader, body)
			refusedAs(t, "an add to a fleet with fleets:read", status, raw, http.StatusForbidden, "forbidden")
			status, raw = svc.Do(t, http.MethodPut, second, fleetWriter, body)
			refusedAs(t, "an add to a device with fleets:write", status, raw, http.StatusForbidden, "forbidden")
			status, raw = svc.Do(t, http.MethodPut, fleet, deviceWriter, body)
			refusedAs(t, "an add to a fleet with devices:write", status, raw, http.StatusForbidden, "forbidden")
			status, raw = svc.Do(t, http.MethodDelete, fleet, fleetReader, nil)
			refusedAs(t, "a remove from a fleet with fleets:read", status, raw, http.StatusForbidden, "forbidden")
			status, raw = svc.Do(t, http.MethodDelete, second, fleetWriter, nil)
			refusedAs(t, "a remove from a device with fleets:write", status, raw, http.StatusForbidden, "forbidden")
			// The permission is checked first: a refusal tells nothing of
			// the fleets.
			status, raw = svc.Do(t, http.MethodPut, "/api/v1/fleets/nope/features/parking", fleetReader, map[string]any{"x": 1})
			refusedAs(t, "an add to no fleet with fleets:read", status, raw, http.StatusForbidden, "forbidden")
		})
	})
}

// featuresOfDevice returns the features of the desired state of the device
// did, each as "<name> prestage=<bool>".
func featuresOfDevice(t *testing.T, svc *fleetdtest.Service, did string) []string {
	t.Helper()
	d, _ := featuresOf(t, svc, did)
	features := []string{}
	for _, f := range d.Features {
		features = append(features, fmt.Sprintf("%s prestage=%t", f["name"], f["prestage"]))
	}
	return features
}

// isTime reports whether text is the RFC 3339 time at, in UTC.
func isTime(text string, at time.Time) bool {
	got, err := time.Parse(time.RFC3339, text)
	return err == nil && got.Equal(at) && strings.HasSuffix(text, "Z")
}

// listedEntitlement is an entitlement as the fleet service answers it.
type listedEntitlement struct {
	DID       string  `json:"did"`
	Feature   string  `json:"feature"`
	Until     *string `json:"until"`
	GrantedBy string  `json:"granted_by"`
	GrantedAt string  `json:"granted_at"`
}

// entitlements returns the entitlements GET /api/v1/entitlements with query
// lists for the admin token, each as "<did>/<feature>", and the cursor of
// the next page.
func entitlements(t *testing.T, svc *fleetdtest.Service, query string) (names []string, next string) {
	t.Helper()
	var page struct {
		Entitlements []listedEntitlement `json:"entitlements"`
		NextCursor   string              `json:"next_cursor"`
	}
	raw := mustDo(t, svc, http.MethodGet, "/api/v1/entitlements"+query, nil, http.StatusOK)
	fleetdtest.Decode(t, raw, &page)
	if page.Entitlements == nil {
		t.Fatalf("GET /api/v1/entitlements%s answers %s, want the list entitlements", query, raw)
	}
	names = []string{}
	for _, e := range page.Entitlements {
		names = append(names, e.DID+"/"+e.Feature)
	}
	return names, page.NextCursor
}

func TestGrantsRevokesAndListsEntitlements(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	svc := startBesideABroker(t, fleetdtest.Config{Now: clock.Now})
	createDeviceType(t, svc)
	createReleaseWithFeatures(t, svc, "r1")
	mustDo(t, svc, http.MethodPatch, "/api/v1/device-types/demo-a", map[string]any{"default_release": "r1"}, http.StatusOK)
	approve(t, svc, firstApproved)
	approve(t, svc, secondApproved)
	// The devices in the order of their DIDs, which is the list's.
	low, high := firstApproved, secondApproved
	if low > high {
		low, high = high, low
	}
	granter := svc.CreateLocalUser(t, "granter")
	writer := svc.CreateToken(t, granter, "entitlements:write")
	deviceWriter := svc.CreateToken(t, granter, "devices:write", "devices:read", "fleets:write")
	entitlement := func(did, feature string) string { return "/api/v1/devices/" + did + "/entitlements/" + feature }
	ctx := context.Background()
	// revokeAll leaves no entitlement behind for the next group of cases.
	revokeAll := func(t *testing.T) {
		t.Helper()
		names, _ := entitlements(t, svc, "?limit=1000")
		for _, name := range names {
			did, feature, _ := strings.Cut(name, "/")
			if err := svc.Server.Features().Revoke(ctx, did, feature); err != nil {
				t.Fatalf("revoke %s: %v", name, err)
			}
		}
	}
	rfc3339 := func(at time.Time) string { return at.UTC().Format(time.RFC3339) }

	t.Run("a grant is stored in place of the one before and recorded", func(t *testing.T) {
		defer revokeAll(t)
		var first, second, third listedEntitlement
		status, raw := svc.Do(t, http.MethodPut, entitlement(low, "parking"), writer, map[string]any{})
		if status != http.StatusOK {
			t.Fatalf("grant parking: status %d, want 200: %s", status, raw)
		}
		fleetdtest.Decode(t, raw, &first)
		if want := (listedEntitlement{DID: low, Feature: "parking", GrantedBy: granter, GrantedAt: first.GrantedAt}); !reflect.DeepEqual(first, want) || !isTime(first.GrantedAt, clock.Now()) {
			t.Errorf("the grant is answered %s, want %+v, granted at %s", raw, want, rfc3339(clock.Now()))
		}
		var keys map[string]json.RawMessage
		fleetdtest.Decode(t, raw, &keys)
		if len(keys) != 5 || string(keys["until"]) != "null" {
			t.Errorf("the grant is answered %s, want did, feature, until null, granted_by and granted_at alone", raw)
		}
		if d, _ := featuresOf(t, svc, low); len(d.Features) != 1 || d.Features[0]["name"] != "parking" || d.Features[0]["entitled"] != true {
			t.Errorf("after the grant the device's desired features are %v, want parking, entitled", d.Features)
		}

		clock.Advance(time.Minute)
		status, raw = svc.Do(t, http.MethodPut, entitlement(low, "parking"), writer, map[string]any{"until": "2030-01-31"})
		if status != http.StatusOK {
			t.Fatalf("grant parking until a date: status %d, want 200: %s", status, raw)
		}
		fleetdtest.Decode(t, raw, &second)
		if second.Until == nil || *second.Until != "2030-01-31T23:59:59Z" || !isTime(second.GrantedAt, clock.Now()) {
			t.Errorf("the grant until 2030-01-31 is answered %s, want until 2030-01-31T23:59:59Z, granted now", raw)
		}
		if names, _ := entitlements(t, svc, ""); !reflect.DeepEqual(names, []string{low + "/parking"}) {
			t.Errorf("after two grants of one feature the list holds %v, want the one entitlement", names)
		}

		// A time is answered in UTC, null is no end, and the feature need
		// not be one of any release.
		status, raw = svc.Do(t, http.MethodPut, entitlement(low, "heated-seats"), writer, map[string]any{"until": "2030-01-31T12:00:00+02:00"})
		if status != http.StatusOK {
			t.Fatalf("grant a feature of no release until a time: status %d, want 200: %s", status, raw)
		}
		fleetdtest.Decode(t, raw, &third)
		if third.Until == nil || *third.Until != "2030-01-31T10:00:00Z" {
			t.Errorf("the grant until 2030-01-31T12:00:00+02:00 is answered %s, want until 2030-01-31T10:00:00Z", raw)
		}
		status, raw = svc.Do(t, http.MethodPut, entitlement(low, "heated-seats"), svc.AdminToken, map[string]any{"until": nil})
		if status != http.StatusOK {
			t.Fatalf("grant with the until null: status %d, want 200: %s", status, raw)
		}
		var byAdmin listedEntitlement
		fleetdtest.Decode(t, raw, &byAdmin)
		if byAdmin.Until != nil || byAdmin.GrantedBy != "admin-token" {
			t.Errorf("the grant with the admin token and the until null is answered %s, want no until, granted by admin-token", raw)
		}
		on := "devices/" + low + "/entitlements/"
		want := []string{on + "parking by " + granter, on + "parking by " + granter, on + "heated-seats by " + granter, on + "heated-seats by admin-token"}
		if got := auditedAs(t, svc, "entitlement.grant"); !reflect.DeepEqual(got, want) {
			t.Errorf("the audit log holds the grants %v, want %v", got, want)
		}
	})

	t.Run("a revoke deletes the entitlement and is recorded, and one of no entitlement is refused", func(t *testing.T) {
		defer revokeAll(t)
		feats := svc.Server.Features()
		if _, err := feats.Grant(ctx, high, "parking", nil, "tester"); err != nil {
			t.Fatalf("grant parking: %v", err)
		}
		if _, err := feats.Grant(ctx, high, "trailer", nil, "tester"); err != nil {
			t.Fatalf("grant trailer: %v", err)
		}
		if err := feats.AddToDevice(ctx, high, "parking", false); err != nil {
			t.Fatalf("add parking: %v", err)
		}
		defer func() { _, _ = feats.RemoveFromDevice(ctx, high, "parking") }()
		before := len(auditedAs(t, svc, "entitlement.revoke"))

		status, raw := svc.Do(t, http.MethodDelete, entitlement(high, "parking"), writer, nil)
		if status != http.StatusOK {
			t.Fatalf("revoke parking: status %d, want 200: %s", status, raw)
		}
		var answer map[string]any
		fleetdtest.Decode(t, raw, &answer)
		if want := map[string]any{"did": high, "feature": "parking"}; !reflect.DeepEqual(answer, want) {
			t.Errorf("the revoke is answered %s, want %v", raw, want)
		}
		if names, _ := entitlements(t, svc, ""); !reflect.DeepEqual(names, []string{high + "/trailer"}) {
			t.Errorf("after the revoke the list holds %v, want the other entitlement alone", names)
		}
		d, _ := featuresOf(t, svc, high)
		if !reflect.DeepEqual(d.names(), []string{"parking", "trailer"}) || d.Features[0]["entitled"] != false {
			t.Errorf("after the revoke the desired features are %v, want the added parking, no longer entitled, and trailer", d.Features)
		}
		if got, want := auditedAs(t, svc, "entitlement.revoke")[before:], []string{"devices/" + high + "/entitlements/parking by " + granter}; !reflect.DeepEqual(got, want) {
			t.Errorf("the audit log holds the revokes %v, want %v", got, want)
		}

		for name, path := range map[string]string{
			"an entitlement that was revoked":  entitlement(high, "parking"),
			"a feature that was never granted": entitlement(high, "lane-assist"),
			"a device that was never granted":  entitlement(low, "trailer"),
			"a DID of no device":               entitlement(neverEnrolled, "trailer"),
		} {
			status, raw := svc.Do(t, http.MethodDelete, path, writer, nil)
			refusedAs(t, "the revoke of "+name, status, raw, http.StatusNotFound, "unknown-entitlement")
		}
		if got := len(auditedAs(t, svc, "entitlement.revoke")) - before; got != 1 {
			t.Errorf("the audit log holds %d revokes, want the one that revoked", got)
		}
	})

	t.Run("the list holds the entitlements in force by DID and feature, in pages", func(t *testing.T) {
		defer revokeAll(t)
		soon, later := clock.Now().Add(time.Hour), clock.Now().Add(3*time.Hour)
		mustDo(t, svc, http.MethodPut, entitlement(high, "parking"), map[string]any{}, http.StatusOK)
		mustDo(t, svc, http.MethodPut, entitlement(low, "trailer"), map[string]any{"until": rfc3339(later)}, http.StatusOK)
		mustDo(t, svc, http.MethodPut, entitlement(low, "heated-seats"), map[string]any{"until": rfc3339(soon)}, http.StatusOK)
		if names, _ := entitlements(t, svc, ""); !reflect.DeepEqual(names, []string{low + "/heated-seats", low + "/trailer", high + "/parking"}) {
			t.Fatalf("the list holds %v, want the three entitlements by DID and feature", names)
		}

		// One ends: the list is without it at once, whenever the fleet
		// service works its end in.
		clock.Advance(2 * time.Hour)
		want := []string{low + "/trailer", high + "/parking"}
		names, next := entitlements(t, svc, "")
		if !reflect.DeepEqual(names, want) || next != "" {
			t.Errorf("after one ended the list holds %v with the cursor %q, want %v and none", names, next, want)
		}
		if names, _ := entitlements(t, svc, "?did="+high); !reflect.DeepEqual(names, want[1:]) {
			t.Errorf("the list of %s holds %v, want %v", high, names, want[1:])
		}
		if names, _ := entitlements(t, svc, "?did="+neverEnrolled); len(names) != 0 {
			t.Errorf("the list of a DID of no device holds %v, want none", names)
		}
		page, next := entitlements(t, svc, "?limit=1")
		if !reflect.DeepEqual(page, want[:1]) || next == "" {
			t.Fatalf("the first page of one holds %v with the cursor %q, want %v and a cursor", page, next, want[:1])
		}
		rest, last := entitlements(t, svc, "?limit=1&cursor="+next)
		if !reflect.DeepEqual(rest, want[1:]) || last != "" {
			t.Errorf("the second page of one holds %v with the cursor %q, want %v and none", rest, last, want[1:])
		}
		for _, query := range []string{"?cursor=nope", "?limit=0", "?limit=1001"} {
			status, raw := svc.Do(t, http.MethodGet, "/api/v1/entitlements"+query, svc.AdminToken, nil)
			refusedAs(t, "the list with "+query, status, raw, http.StatusBadRequest, "invalid-request")
		}
		// The entitlement that ended is one no more: it cannot be revoked.
		status, raw := svc.Do(t, http.MethodDelete, entitlement(low, "heated-seats"), writer, nil)
		refusedAs(t, "the revoke of an entitlement that ended", status, raw, http.StatusNotFound, "unknown-entitlement")
	})

	t.Run("a grant with an until that is past or no time, a feature that is no name or a DID of no device is refused", func(t *testing.T) {
		defer revokeAll(t)
		mustDo(t, svc, http.MethodPut, entitlement(high, "trailer"), map[string]any{}, http.StatusOK)
		grants := len(auditedAs(t, svc, "entitlement.grant"))
		now := clock.Now()
		tests := []struct {
			name      string
			path      string
			body      any
			status    int
			errorType string
			named     string
		}{
			{"an until a day ago", entitlement(low, "parking"), map[string]any{"until": rfc3339(now.Add(-24 * time.Hour))}, 400, "invalid-request", "until"},
			{"an until a second ago", entitlement(low, "parking"), map[string]any{"until": rfc3339(now.Add(-time.Second))}, 400, "invalid-request", "until"},
			{"an until that is now", entitlement(low, "parking"), map[string]any{"until": rfc3339(now)}, 400, "invalid-request", "until"},
			{"an until that is a day that ended", entitlement(low, "parking"), map[string]any{"until": now.UTC().Add(-48 * time.Hour).Format(time.DateOnly)}, 400, "invalid-request", "until"},
			{"an until that is no time", entitlement(low, "parking"), map[string]any{"until": "soon"}, 400, "invalid-request", "until"},
			{"an until that is a number", entitlement(low, "parking"), map[string]any{"until": 1893456000}, 400, "invalid-request", "until"},
			{"an until that is a day no month has", entitlement(low, "parking"), map[string]any{"until": "2030-02-30"}, 400, "invalid-request", "until"},
			{"an until later than can be kept", entitlement(low, "parking"), map[string]any{"until": "9999-12-31"}, 400, "invalid-request", "until"},
			{"an until a second later than can be kept", entitlement(low, "parking"), map[string]any{"until": "2262-01-01T00:00:00Z"}, 400, "invalid-request", "until"},
			{"a body with another key", entitlement(low, "parking"), map[string]any{"until": nil, "x": 1}, 400, "invalid-request", "x"},
			{"a feature that is no name of the catalog", entitlement(low, "Bad%20Name"), map[string]any{}, 400, "invalid-request", "feature"},
			{"a DID of no device", entitlement(neverEnrolled, "parking"), map[string]any{}, 404, "unknown-device", neverEnrolled},
			{"what is no DID", entitlement("nope", "parking"), map[string]any{}, 404, "unknown-device", "nope"},
		}
		for _, tt := range tests {
			status, raw := svc.Do(t, http.MethodPut, tt.path, writer, tt.body)
			if message := refusedAs(t, tt.name, status, raw, tt.status, tt.errorType); !strings.Contains(message, tt.named) {
				t.Errorf("%s: the message %q does not name %s", tt.name, message, tt.named)
			}
		}
		if names, _ := entitlements(t, svc, ""); !reflect.DeepEqual(names, []string{high + "/trailer"}) {
			t.Errorf("after the refusals the list holds %v, want it unchanged", names)
		}
		if got := len(auditedAs(t, svc, "entitlement.grant")); got != grants {
			t.Errorf("the audit log holds %d grants after the refusals, want the %d before", got, grants)
		}

		status, raw := svc.Do(t, http.MethodPut, entitlement(low, "parking"), writer, map[string]any{"until": rfc3339(now.Add(time.Minute))})
		if status != http.StatusOK {
			t.Errorf("a grant until a minute from now: status %d, want 200: %s", status, raw)
		}
	})

	t.Run("a credential without the permission is refused, the admin token and an API key are not", func(t *testing.T) {
		defer revokeAll(t)
		mustDo(t, svc, http.MethodPut, entitlement(high, "trailer"), map[string]any{}, http.StatusOK)
		recorded := func() int {
			return len(auditedAs(t, svc, "entitlement.grant")) + len(auditedAs(t, svc, "entitlement.revoke"))
		}
		before := recorded()
		reader := svc.CreateToken(t, granter, "entitlements:read")
		status, raw := svc.Do(t, http.MethodPut, entitlement(low, "parking"), deviceWriter, map[string]any{})
		refusedAs(t, "a grant with devices:write", status, raw, http.StatusForbidden, "forbidden")
		status, raw = svc.Do(t, http.MethodPut, entitlement(low, "parking"), reader, map[string]any{})
		refusedAs(t, "a grant with entitlements:read", status, raw, http.StatusForbidden, "forbidden")
		status, raw = svc.Do(t, http.MethodDelete, entitlement(high, "trailer"), deviceWriter, nil)
		refusedAs(t, "a revoke with devices:write", status, raw, http.StatusForbidden, "forbidden")
		status, raw = svc.Do(t, http.MethodGet, "/api/v1/entitlements", deviceWriter, nil)
		refusedAs(t, "the list with devices:write", status, raw, http.StatusForbidden, "forbidden")
		status, raw = svc.Do(t, http.MethodGet, "/api/v1/entitlements", writer, nil)
		refusedAs(t, "the list with entitlements:write", status, raw, http.StatusForbidden, "forbidden")
		// The permission is checked first: a refusal tells nothing of the
		// devices.
		status, raw = svc.Do(t, http.MethodPut, entitlement(neverEnrolled, "Bad%20Name"), deviceWriter, map[string]any{"until": "soon"})
		refusedAs(t, "a grant nothing of which holds, with devices:write", status, raw, http.StatusForbidden, "forbidden")
		if names, _ := entitlements(t, svc, ""); !reflect.DeepEqual(names, []string{high + "/trailer"}) || recorded() != before {
			t.Errorf("after the refusals the list holds %v and the audit log %d grants and revokes, want the list unchanged and %d", names, recorded(), before)
		}

		if status, raw := svc.Do(t, http.MethodGet, "/api/v1/entitlements", reader, nil); status != http.StatusOK {
			t.Errorf("the list with entitlements:read: status %d, want 200: %s", status, raw)
		}
		listed := []string{}
		for _, p := range fleetd.Permissions() {
			listed = append(listed, p.Resource+":"+p.Action)
		}
		for _, want := range []string{"entitlements:read", "entitlements:write"} {
			if !slices.Contains(listed, want) {
				t.Errorf("the fleet service's permissions are %v, want them to name %s", listed, want)
			}
		}
		keyUser := svc.CreateLocalUser(t, "with-a-key")
		key, err := apikit.GenerateAPIKey(svc.Server.DB().SqlDB, keyUser, 0, svc.Server.Echo().Logger)
		if err != nil {
			t.Fatalf("create an API key: %v", err)
		}
		for name, token := range map[string]string{"the admin token": svc.AdminToken, "an API key": key.FullKey} {
			if status, raw := svc.Do(t, http.MethodPut, entitlement(low, "parking"), token, map[string]any{}); status != http.StatusOK {
				t.Errorf("a grant with %s: status %d, want 200: %s", name, status, raw)
			}
			if status, raw := svc.Do(t, http.MethodGet, "/api/v1/entitlements", token, nil); status != http.StatusOK {
				t.Errorf("the list with %s: status %d, want 200: %s", name, status, raw)
			}
			if status, raw := svc.Do(t, http.MethodDelete, entitlement(low, "parking"), token, nil); status != http.StatusOK {
				t.Errorf("a revoke with %s: status %d, want 200: %s", name, status, raw)
			}
		}
	})
}

// askFeature has the client ask the fleet service for the feature as the
// device did, as the device's app agent does when the feature's signal turns
// on, and returns the status and the payload of the response; the status is
// "" for a response that did not fail. The client is subscribed to
// fleet/<did>.
func askFeature(t *testing.T, client *fleetdtest.Client, did, feature string) (status, payload string) {
	t.Helper()
	request, id := fleetdtest.FeatureRequest(did, feature)
	return featureAnswer(t, answerTo(t, client, did, request, id, "//fleet/1/1/2"))
}

// featureAnswer reads the status and the payload of the response p to a
// feature request, which is JSON when it has one.
func featureAnswer(t *testing.T, p *paho.Publish) (status, payload string) {
	t.Helper()
	if len(p.Payload) > 0 && p.Properties.ContentType != "3" {
		t.Errorf("the response's content type is %q, want 3, JSON", p.Properties.ContentType)
	}
	if status = fleetdtest.UserProperty(p, "8"); status == "0" {
		status = ""
	}
	return status, string(p.Payload)
}

func TestAnswersAFeatureRequestGrantedForAFeatureOfTheDevicesDesiredStateAndElseNotEntitled(t *testing.T) {
	t.Parallel()
	b, svc, device := startWithDevice(t, fleetdtest.Config{NoNudges: true})
	ctx := context.Background()
	createReleaseWithFeatures(t, svc, "r1")
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "all", "device_type": "demo-a", "release": "r1", "config_values": map[string]string{"level": "3"},
	}, http.StatusCreated)
	device.Subscribe(t, "fleet/"+firstApproved)
	feats := svc.Server.Features()
	const granted, refused = `{"state":"granted"}`, `{"message":"not-entitled"}`
	// answered fails the test unless a request for the feature is answered
	// with the status and the payload.
	answered := func(when, feature, wantStatus, wantPayload string) {
		t.Helper()
		if status, payload := askFeature(t, device, firstApproved, feature); status != wantStatus || payload != wantPayload {
			t.Errorf("%s a request for %s is answered with the status %q and the payload %s, want %q and %s", when, feature, status, payload, wantStatus, wantPayload)
		}
	}

	// A feature the device could ask for, which nobody added and the device
	// is not entitled to, and one its release does not list.
	if state, _ := featuresOf(t, svc, firstApproved); len(state.Features) != 0 || len(state.AvailableFeatures) != 3 {
		t.Fatalf("the desired state has the features %v and the available ones %v, want none and three", state.Features, state.AvailableFeatures)
	}
	answered("before anything was granted", "trailer", "7", refused)
	answered("before anything was granted", "sunroof", "7", refused)

	// An entitlement, and an operator's add without pre-staging, each put
	// the feature into the desired state: that is what is granted.
	if _, err := feats.Grant(ctx, firstApproved, "trailer", nil, "tester"); err != nil {
		t.Fatalf("grant trailer: %v", err)
	}
	answered("with an entitlement", "trailer", "", granted)
	answered("with an entitlement for another feature", "lane-assist", "7", refused)
	if err := feats.AddToDevice(ctx, firstApproved, "lane-assist", false); err != nil {
		t.Fatalf("add lane-assist to the device: %v", err)
	}
	answered("after an operator added it", "lane-assist", "", granted)
	if err := feats.Revoke(ctx, firstApproved, "trailer"); err != nil {
		t.Fatalf("revoke trailer: %v", err)
	}
	answered("after the entitlement was revoked", "trailer", "7", refused)

	// A request that names no feature is answered that it cannot be read,
	// and one of a DID no device has that there is none. Only the fleet
	// service's name may publish for such a DID.
	for _, payload := range []string{`{}`, `{"feature":7}`, `{"feature":"trailer","more":1}`, `trailer`, ``} {
		request, id := fleetdtest.FeatureRequest(firstApproved, "")
		request.Payload = []byte(payload)
		if status, answer := featureAnswer(t, answerTo(t, device, firstApproved, request, id, "//fleet/1/1/2")); status != "3" || answer != "" {
			t.Errorf("a request with the payload %q is answered with the status %q and the payload %q, want 3, INVALID_ARGUMENT, and none", payload, status, answer)
		}
	}
	stranger := b.Connect(t, broker.FleetService)
	stranger.Subscribe(t, "fleet/"+neverEnrolled)
	if status, answer := askFeature(t, stranger, neverEnrolled, "trailer"); status != "5" || answer != "" {
		t.Errorf("a request of no device is answered with the status %q and the payload %q, want 5, NOT_FOUND, and none", status, answer)
	}
}
