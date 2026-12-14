package features_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/features"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
)

// did is the DID of the tests' device.
const did = "0123456789abcdef0123456789abcdef"

// start starts a fleet service at the time now returns with the device type
// demo-a, its default release r1, which lists the features radio and
// parking, the fleet all of every device of the type, and the device did.
func start(t *testing.T, now func() time.Time) *fleetdtest.Service {
	t.Helper()
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Now: now})
	ctx := context.Background()
	if _, err := svc.Server.Catalog().CreateDeviceType(ctx, catalog.DeviceType{Name: "demo-a", OSImageRepository: "ghcr.io/ns/os", Architecture: "aarch64"}); err != nil {
		t.Fatalf("create the device type: %v", err)
	}
	image := "ghcr.io/ns/feature@sha256:" + strings.Repeat("a", 64)
	feature := func(name string) catalog.App {
		return catalog.App{Name: name, Class: catalog.ClassFeatureOnDemand, Image: &image, Activation: catalog.ActivationRestart}
	}
	if _, err := svc.Server.Catalog().CreateRelease(ctx, catalog.Release{
		Name: "r1", DeviceType: "demo-a", OSImageDigest: "sha256:" + strings.Repeat("b", 64),
		Apps: []catalog.App{feature("radio"), feature("parking")},
	}); err != nil {
		t.Fatalf("create the release: %v", err)
	}
	release := "r1"
	if _, err := svc.Server.Catalog().SetDefaultRelease(ctx, "demo-a", &release); err != nil {
		t.Fatalf("set the default release: %v", err)
	}
	if _, err := svc.Server.Fleets().CreateFleet(ctx, fleets.Fleet{Name: "all", DeviceType: "demo-a"}); err != nil {
		t.Fatalf("create the fleet: %v", err)
	}
	if _, err := svc.Server.Fleets().AddDevice(ctx, fleets.Device{DID: did, DeviceType: "demo-a"}); err != nil {
		t.Fatalf("add the device: %v", err)
	}
	return svc
}

// featuresOf returns the names of the features of the device's desired
// state, each followed by + when it is to be pre-staged and by * when the
// device is entitled to it.
func featuresOf(t *testing.T, svc *fleetdtest.Service) string {
	t.Helper()
	d, err := svc.Server.Fleets().Device(context.Background(), did)
	if err != nil {
		t.Fatalf("read the device: %v", err)
	}
	names := []string{}
	for _, f := range d.Desired.Features {
		name := f.Name
		if f.Prestage {
			name += "+"
		}
		if f.Entitled {
			name += "*"
		}
		names = append(names, name)
	}
	return strings.Join(names, " ")
}

func TestAnAddOrAGrantForWhatDoesNotExistIsRefusedAndKeepsNothing(t *testing.T) {
	t.Parallel()
	svc := start(t, nil)
	ctx := context.Background()
	feats := svc.Server.Features()
	const stranger = "ffffffffffffffffffffffffffffffff"

	if err := feats.AddToFleet(ctx, "nope", "radio", false); !errors.Is(err, fleets.ErrUnknownFleet) {
		t.Errorf("an add to a fleet that does not exist: %v, want ErrUnknownFleet", err)
	}
	if _, err := feats.RemoveFromFleet(ctx, "nope", "radio"); !errors.Is(err, fleets.ErrUnknownFleet) {
		t.Errorf("a removal from a fleet that does not exist: %v, want ErrUnknownFleet", err)
	}
	if err := feats.AddToDevice(ctx, stranger, "radio", false); !errors.Is(err, fleets.ErrUnknownDevice) {
		t.Errorf("an add to a device that does not exist: %v, want ErrUnknownDevice", err)
	}
	if _, err := feats.RemoveFromDevice(ctx, stranger, "radio"); !errors.Is(err, fleets.ErrUnknownDevice) {
		t.Errorf("a removal from a device that does not exist: %v, want ErrUnknownDevice", err)
	}
	if _, err := feats.Grant(ctx, stranger, "radio", nil, "tester"); !errors.Is(err, fleets.ErrUnknownDevice) {
		t.Errorf("a grant to a device that does not exist: %v, want ErrUnknownDevice", err)
	}
	if err := feats.Revoke(ctx, did, "radio"); !errors.Is(err, features.ErrUnknownEntitlement) {
		t.Errorf("revoking what was not granted: %v, want ErrUnknownEntitlement", err)
	}
	tooLate := features.LatestEnd.Add(time.Second)
	if _, err := feats.Grant(ctx, did, "radio", &tooLate, "tester"); !errors.Is(err, features.ErrEndTooLate) {
		t.Errorf("a grant until a second after the latest end: %v, want ErrEndTooLate", err)
	}

	// Nothing of it is kept: no entitlement is listed, and neither the fleet
	// nor the device shows or is to have a feature.
	if listed, err := feats.List(ctx, "", "", "", 10); err != nil || len(listed) != 0 {
		t.Errorf("after the refusals the entitlements are %+v (%v), want none", listed, err)
	}
	if fleet, err := svc.Server.Fleets().Fleet(ctx, "all"); err != nil || len(fleet.Features) != 0 {
		t.Errorf("after the refusals the fleet shows the features %+v (%v), want none", fleet.Features, err)
	}
	if device, err := svc.Server.Fleets().Device(ctx, did); err != nil || len(device.Features) != 0 {
		t.Errorf("after the refusals the device shows the features %+v (%v), want none", device.Features, err)
	}
	if got := featuresOf(t, svc); got != "" {
		t.Errorf("after the refusals the device is to have the features %q, want none", got)
	}
}

func TestAFleetAndADeviceAreReadWhileAChangeIsBeingWritten(t *testing.T) {
	t.Parallel()
	svc := start(t, nil)
	ctx := context.Background()
	feats, fl := svc.Server.Features(), svc.Server.Fleets()
	if err := feats.AddToFleet(ctx, "all", "radio", true); err != nil {
		t.Fatalf("add radio to the fleet: %v", err)
	}
	if err := feats.AddToDevice(ctx, did, "parking", false); err != nil {
		t.Fatalf("add parking to the device: %v", err)
	}
	if _, err := fl.AddDevice(ctx, fleets.Device{DID: strings.Repeat("f", 32), DeviceType: "demo-a"}); err != nil {
		t.Fatalf("add a second device: %v", err)
	}

	// A read does not wait for the change that is being written: each one
	// here runs while the transaction of a change is open, and would wait
	// for its end, which comes only after the reads.
	err := fl.WorkIn(ctx, func(*sql.Tx) error {
		reading, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		fleet, err := fl.Fleet(reading, "all")
		if err != nil {
			return fmt.Errorf("read the fleet: %w", err)
		}
		device, err := fl.Device(reading, did)
		if err != nil {
			return fmt.Errorf("read the device: %w", err)
		}
		listedFleets, err := fl.ListFleets(reading, "", 10)
		if err != nil {
			return fmt.Errorf("list the fleets: %w", err)
		}
		listedDevices, err := fl.ListDevices(reading, fleets.DeviceFilter{}, "", 10)
		if err != nil {
			return fmt.Errorf("list the devices: %w", err)
		}
		radio, parking := []fleets.AddedFeature{{Feature: "radio", Prestage: true}}, []fleets.AddedFeature{{Feature: "parking"}}
		if !reflect.DeepEqual(fleet.Features, radio) || len(listedFleets) != 1 || !reflect.DeepEqual(listedFleets[0].Features, radio) {
			t.Errorf("the fleet shows the features %+v and the list %+v, want radio pre-staged in both", fleet.Features, listedFleets)
		}
		if !reflect.DeepEqual(device.Features, parking) || len(listedDevices) != 2 ||
			!reflect.DeepEqual(listedDevices[0].Features, parking) || len(listedDevices[1].Features) != 0 {
			t.Errorf("the device shows the features %+v and the list %+v, want parking for the first device alone", device.Features, listedDevices)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("reading while a change is written: %v", err)
	}
}

func TestAnEntitlementThatEndedWhileTheServiceWasStoppedEndsAtThePassAndIsTold(t *testing.T) {
	t.Parallel()
	var passed atomic.Int64
	at := time.Date(2030, 1, 31, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return at.Add(time.Duration(passed.Load())) }
	svc := start(t, now)
	ctx := context.Background()
	end := at.Add(time.Minute)
	if _, err := svc.Server.Features().Grant(ctx, did, "parking", &end, "tester"); err != nil {
		t.Fatalf("grant parking: %v", err)
	}
	if got := featuresOf(t, svc); got != "parking*" {
		t.Fatalf("after the grant the features are %q, want parking*", got)
	}

	// The entitlement ends while nothing looks, and the stores are made
	// again on the database, as a start of the fleet service makes them.
	passed.Store(int64(2 * time.Minute))
	feats, err := features.NewStore(svc.Server.DB(), now)
	if err != nil {
		t.Fatalf("make the features store again: %v", err)
	}
	fl, err := fleets.NewStore(svc.Server.DB(), svc.Server.Catalog(), now, fleets.WithFeatures(feats.Read, feats.Added))
	if err != nil {
		t.Fatalf("make the fleets store again: %v", err)
	}
	feats.Attach(fl)
	var told [][]string
	fl.OnDesiredChange(func(dids []string) { told = append(told, dids) })

	if ended, err := feats.EndEntitlements(ctx); err != nil || ended != 1 {
		t.Fatalf("the first pass after the start ended %d entitlements (%v), want 1", ended, err)
	}
	if !reflect.DeepEqual(told, [][]string{{did}}) {
		t.Errorf("the pass told of the devices %v, want the one device whose entitlement ended, once", told)
	}
	d, err := fl.Device(ctx, did)
	if err != nil || len(d.Desired.Features) != 0 {
		t.Errorf("after the pass the device is to have the features %+v (%v), want none", d.Desired.Features, err)
	}
}

func TestAnAddIsReplacedByTheNextAndAGrantIsAnsweredAsStored(t *testing.T) {
	t.Parallel()
	at := time.Date(2030, 1, 31, 12, 0, 0, 0, time.UTC)
	svc := start(t, func() time.Time { return at })
	ctx := context.Background()
	feats := svc.Server.Features()

	if err := feats.AddToDevice(ctx, did, "radio", true); err != nil {
		t.Fatalf("add radio: %v", err)
	}
	if got := featuresOf(t, svc); got != "radio+" {
		t.Errorf("after an add that asks for pre-staging the features are %q, want radio+", got)
	}
	if err := feats.AddToDevice(ctx, did, "radio", false); err != nil {
		t.Fatalf("add radio again: %v", err)
	}
	if got := featuresOf(t, svc); got != "radio" {
		t.Errorf("after the add was made again without pre-staging the features are %q, want radio", got)
	}
	// The fleet's add asks for what the device's does not.
	if err := feats.AddToFleet(ctx, "all", "radio", true); err != nil {
		t.Fatalf("add radio to the fleet: %v", err)
	}
	if got := featuresOf(t, svc); got != "radio+" {
		t.Errorf("with the fleet's add the features are %q, want radio+", got)
	}

	end := at.Add(time.Minute).In(time.FixedZone("east", 3600))
	e, err := feats.Grant(ctx, did, "parking", &end, "ops@example.invalid")
	want := features.Entitlement{DID: did, Feature: "parking", Until: &end, GrantedBy: "ops@example.invalid", GrantedAt: at}
	if err != nil || e.Until == nil || !e.Until.Equal(end) || e.Until.Location() != time.UTC ||
		e.DID != want.DID || e.Feature != want.Feature || e.GrantedBy != want.GrantedBy || !e.GrantedAt.Equal(at) {
		t.Errorf("the grant is answered %+v (%v), want %+v with the end in UTC", e, err, want)
	}
	if got := featuresOf(t, svc); got != "parking* radio+" {
		t.Errorf("after the grant the features are %q, want parking* radio+", got)
	}
	// An entitlement whose end has passed is not listed and cannot be
	// revoked; its feature leaves the desired state with the pass that
	// removes it.
	past := at.Add(-time.Second)
	if _, err := feats.Grant(ctx, did, "parking", &past, "ops@example.invalid"); err != nil {
		t.Fatalf("grant parking until a time that has passed: %v", err)
	}
	if listed, err := feats.List(ctx, "", "", "", 10); err != nil || len(listed) != 0 {
		t.Errorf("with an entitlement that has ended the list holds %+v (%v), want none", listed, err)
	}
	if err := feats.Revoke(ctx, did, "parking"); !errors.Is(err, features.ErrUnknownEntitlement) {
		t.Errorf("revoking an entitlement that has ended: %v, want ErrUnknownEntitlement", err)
	}
	if got := featuresOf(t, svc); got != "parking* radio+" {
		t.Errorf("before the pass the features are %q, want parking* radio+", got)
	}
	if ended, err := feats.EndEntitlements(ctx); err != nil || ended != 1 {
		t.Errorf("the pass ended %d entitlements (%v), want 1", ended, err)
	}
	if got := featuresOf(t, svc); got != "radio+" {
		t.Errorf("after the pass the features are %q, want radio+", got)
	}
	if ended, err := feats.EndEntitlements(ctx); err != nil || ended != 0 {
		t.Errorf("the next pass ended %d entitlements (%v), want none", ended, err)
	}
}

func TestWhatIsKeptForAFleetOrADeviceGoesWithIt(t *testing.T) {
	t.Parallel()
	svc := start(t, nil)
	ctx := context.Background()
	feats := svc.Server.Features()
	if err := feats.AddToFleet(ctx, "all", "radio", false); err != nil {
		t.Fatalf("add radio to the fleet: %v", err)
	}
	if err := feats.AddToDevice(ctx, did, "parking", false); err != nil {
		t.Fatalf("add parking to the device: %v", err)
	}
	if _, err := feats.Grant(ctx, did, "parking", nil, "tester"); err != nil {
		t.Fatalf("grant parking: %v", err)
	}
	if got := featuresOf(t, svc); got != "parking* radio" {
		t.Fatalf("the features are %q, want parking* radio", got)
	}

	// A fleet of the same name made later does not inherit the features of
	// the one that was deleted.
	if status, raw := svc.Do(t, http.MethodDelete, "/api/v1/fleets/all", svc.AdminToken, nil); status != http.StatusNoContent {
		t.Fatalf("delete the fleet: status %d: %s", status, raw)
	}
	if got := featuresOf(t, svc); got != "parking*" {
		t.Errorf("after its fleet was deleted the device's features are %q, want parking*", got)
	}
	if _, err := svc.Server.Fleets().CreateFleet(ctx, fleets.Fleet{Name: "all", DeviceType: "demo-a"}); err != nil {
		t.Fatalf("create the fleet again: %v", err)
	}
	if got := featuresOf(t, svc); got != "parking*" {
		t.Errorf("in a new fleet of the old name the device's features are %q, want parking*", got)
	}

	// Likewise a device.
	if err := svc.Server.Fleets().DeleteDevice(ctx, did); err != nil {
		t.Fatalf("delete the device: %v", err)
	}
	if _, err := svc.Server.Fleets().AddDevice(ctx, fleets.Device{DID: did, DeviceType: "demo-a"}); err != nil {
		t.Fatalf("add the device again: %v", err)
	}
	if got := featuresOf(t, svc); got != "" {
		t.Errorf("a device added again has the features %q, want none", got)
	}
}
