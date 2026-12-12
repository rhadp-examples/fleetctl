package fleetd_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/catalog"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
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
		ref := "quay.io/ns/" + app + "@" + osDigest("1")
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
	laneImage, parkingImage := "quay.io/ns/lane-assist@"+osDigest("1"), "quay.io/ns/parking@"+osDigest("1")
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
	time.Sleep(3 * passInterval)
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
