package fleets_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/apikit"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
)

// device is a device as the fleet service answers it.
type device struct {
	DID        string            `json:"did"`
	DeviceType string            `json:"device_type"`
	Labels     map[string]string `json:"labels"`
	State      string            `json:"state"`
	Fleet      *string           `json:"fleet"`
	Override   *override         `json:"override"`
	Conditions []any             `json:"conditions"`
	Desired    map[string]any    `json:"desired"`
	Change     int64             `json:"change"`
	CreatedAt  string            `json:"created_at"`
}

// override is a device's override as the fleet service answers it.
type override struct {
	Release    *string `json:"release"`
	UpdateMode *string `json:"update_mode"`
}

// didOf returns a well-formed DID, 32 lowercase hexadecimal characters, made
// from n.
func didOf(n int) string {
	return fmt.Sprintf("%032x", n)
}

// mustAddDevice adds the device did of deviceType with labels through the
// fleet service's device store, as an approved enrollment does, and fails the
// test when the store refuses it.
func mustAddDevice(t *testing.T, svc *fleetdtest.Service, did, deviceType string, labels map[string]string) fleets.Device {
	t.Helper()
	d, err := svc.Server.Fleets().AddDevice(context.Background(), fleets.Device{DID: did, DeviceType: deviceType, Labels: labels})
	if err != nil {
		t.Fatalf("add device %s: %v", did, err)
	}
	return d
}

// showDevice returns the raw answer of GET /devices/did, and fails the test
// unless the fleet service answers 200.
func showDevice(t *testing.T, svc *fleetdtest.Service, did string) []byte {
	t.Helper()
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/devices/"+did, svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("show device %s: status %d, want 200: %s", did, status, raw)
	}
	return raw
}

// changeDevice sends method to path with body, fails the test unless the
// fleet service answers 200 with the same device a later show answers, and
// returns the answer.
func changeDevice(t *testing.T, svc *fleetdtest.Service, method, did, path string, body any) device {
	t.Helper()
	status, raw := svc.Do(t, method, "/api/v1/devices/"+did+path, svc.AdminToken, body)
	if status != http.StatusOK {
		t.Fatalf("%s %s with %v: status %d, want 200: %s", method, path, body, status, raw)
	}
	var changed, shown device
	fleetdtest.Decode(t, raw, &changed)
	fleetdtest.Decode(t, showDevice(t, svc, did), &shown)
	if !reflect.DeepEqual(shown, changed) {
		t.Errorf("show answered %+v, want the changed %+v", shown, changed)
	}
	return changed
}

// deviceCount returns how many devices the fleet service's database holds.
func deviceCount(t *testing.T, svc *fleetdtest.Service) int {
	t.Helper()
	var n int
	if err := svc.Server.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM devices`).Scan(&n); err != nil {
		t.Fatalf("count devices: %v", err)
	}
	return n
}

// ptr returns a pointer to s.
func ptr(s string) *string { return &s }

func TestAddedDeviceIsShownWithEveryFieldOfTheDeviceObject(t *testing.T) {
	svc := startWithCatalog(t)
	before := time.Now().UTC().Add(-time.Second)
	added := mustAddDevice(t, svc, didOf(1), "demo-a", map[string]string{"region": "eu"})

	raw := showDevice(t, svc, didOf(1))
	var shown map[string]any
	fleetdtest.Decode(t, raw, &shown)

	keys := make([]string, 0, len(shown))
	for k := range shown {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	want := []string{"actual", "certificate", "change", "conditions", "created_at", "desired", "device_type", "did", "features", "fleet", "labels", "last_seen", "metrics_override", "override", "state"}
	if !slices.Equal(keys, want) {
		t.Errorf("show answered the fields %v, want %v: %s", keys, want, raw)
	}
	if shown["did"] != didOf(1) || shown["device_type"] != "demo-a" || shown["state"] != "Enrolled" {
		t.Errorf("show answered did %v, device_type %v, state %v; want %s, demo-a, Enrolled",
			shown["did"], shown["device_type"], shown["state"], didOf(1))
	}
	if !reflect.DeepEqual(shown["labels"], map[string]any{"region": "eu"}) {
		t.Errorf("labels %v, want {region: eu}", shown["labels"])
	}
	if fleet, ok := shown["fleet"]; !ok || fleet != nil {
		t.Errorf("fleet %v, want null: the device matches no fleet", fleet)
	}
	if override, ok := shown["override"]; !ok || override != nil {
		t.Errorf("override %v, want null", override)
	}
	if override, ok := shown["metrics_override"]; !ok || override != nil {
		t.Errorf("metrics_override %v, want null", override)
	}
	if shown["actual"] != nil || shown["last_seen"] != nil {
		t.Errorf("actual %v seen at %v, want null for both: the device never reported", shown["actual"], shown["last_seen"])
	}
	if conditions, ok := shown["conditions"].([]any); !ok || len(conditions) != 0 {
		t.Errorf("conditions %#v, want []", shown["conditions"])
	}
	desired, ok := shown["desired"].(map[string]any)
	if !ok {
		t.Fatalf("desired %#v, want an object", shown["desired"])
	}
	for _, k := range []string{"release", "update_mode", "apps", "change"} {
		if _, ok := desired[k]; !ok {
			t.Errorf("desired %v has no %s", desired, k)
		}
	}
	if apps, ok := desired["apps"].([]any); !ok || len(apps) != 0 {
		t.Errorf("desired apps %#v, want []: the device has no release", desired["apps"])
	}
	if desired["release"] != nil || desired["update_mode"] != "automatic" {
		t.Errorf("desired release %v and update mode %v, want null and automatic", desired["release"], desired["update_mode"])
	}
	if _, ok := desired["change"].(float64); !ok {
		t.Errorf("desired change %#v, want a number", desired["change"])
	}
	if want := map[string]any{"enabled": false, "interval_seconds": float64(10)}; !reflect.DeepEqual(desired["metrics"], want) {
		t.Errorf("desired metrics %#v, want %v: the device has no fleet and no override", desired["metrics"], want)
	}
	if change, ok := shown["change"].(float64); !ok || change < 1 || change != float64(int64(change)) {
		t.Errorf("change %#v, want a positive integer", shown["change"])
	}
	createdAt, _ := shown["created_at"].(string)
	at, err := time.Parse(time.RFC3339, createdAt)
	if err != nil || !strings.HasSuffix(createdAt, "Z") {
		t.Errorf("created_at %q is not an RFC 3339 time in UTC (%v)", createdAt, err)
	} else if at.Before(before) || at.After(time.Now().Add(time.Second)) {
		t.Errorf("created_at %s is not the time the device was added", createdAt)
	}

	// The store answers the device it added as the fleet service shows it.
	addedJSON, err := json.Marshal(added)
	if err != nil {
		t.Fatalf("marshal the added device: %v", err)
	}
	var addedMap map[string]any
	fleetdtest.Decode(t, addedJSON, &addedMap)
	if !reflect.DeepEqual(addedMap, shown) {
		t.Errorf("AddDevice returned %s, want the shown %s", addedJSON, raw)
	}
}

func TestAddingADeviceRefusesWhatCannotBeStoredAndAddsNothing(t *testing.T) {
	svc := startWithCatalog(t)
	mustAddDevice(t, svc, didOf(1), "demo-a", nil)
	store := svc.Server.Fleets()
	long := strings.Repeat("k", 64)

	tests := []struct {
		name string
		dev  fleets.Device
		want error
	}{
		{"a DID that is not hexadecimal", fleets.Device{DID: "xyz", DeviceType: "demo-a"}, fleets.ErrInvalidDevice},
		{"a DID of 31 characters", fleets.Device{DID: didOf(2)[1:], DeviceType: "demo-a"}, fleets.ErrInvalidDevice},
		{"a DID in capitals", fleets.Device{DID: strings.ToUpper(didOf(0xabc)), DeviceType: "demo-a"}, fleets.ErrInvalidDevice},
		{"an empty label key", fleets.Device{DID: didOf(2), DeviceType: "demo-a", Labels: map[string]string{"": "eu"}}, fleets.ErrInvalidDevice},
		{"a label key of 64 characters", fleets.Device{DID: didOf(2), DeviceType: "demo-a", Labels: map[string]string{long: "eu"}}, fleets.ErrInvalidDevice},
		{"an empty label value", fleets.Device{DID: didOf(2), DeviceType: "demo-a", Labels: map[string]string{"region": ""}}, fleets.ErrInvalidDevice},
		{"a label value of 64 characters", fleets.Device{DID: didOf(2), DeviceType: "demo-a", Labels: map[string]string{"region": long}}, fleets.ErrInvalidDevice},
		{"an unknown device type", fleets.Device{DID: didOf(2), DeviceType: "nope"}, catalog.ErrUnknownDeviceType},
		{"a DID a device has", fleets.Device{DID: didOf(1), DeviceType: "demo-b"}, fleets.ErrDeviceExists},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := store.AddDevice(context.Background(), tc.dev)
			if !errors.Is(err, tc.want) {
				t.Errorf("AddDevice returned %v, want %v", err, tc.want)
			}
			if n := deviceCount(t, svc); n != 1 {
				t.Errorf("%d devices after the refusal, want 1", n)
			}
		})
	}
	var kept device
	fleetdtest.Decode(t, showDevice(t, svc, didOf(1)), &kept)
	if kept.DeviceType != "demo-a" {
		t.Errorf("the device with the taken DID is of %s, want demo-a as it was added", kept.DeviceType)
	}
}

func TestUnknownOrMalformedDeviceIsRefused(t *testing.T) {
	svc := startWithCatalog(t)
	mustAddDevice(t, svc, didOf(1), "demo-a", nil)

	routes := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"show", http.MethodGet, "", nil},
		{"label", http.MethodPatch, "/labels", map[string]any{"site": "x"}},
		{"override set", http.MethodPut, "/override", map[string]any{"release": "r1"}},
		{"override clear", http.MethodDelete, "/override", nil},
		{"delete", http.MethodDelete, "", nil},
	}
	for _, did := range []string{didOf(2), "xyz"} {
		for _, r := range routes {
			t.Run(r.name+"/"+did, func(t *testing.T) {
				status, raw := svc.Do(t, r.method, "/api/v1/devices/"+did+r.path, svc.AdminToken, r.body)
				if status != http.StatusNotFound {
					t.Fatalf("status %d, want 404: %s", status, raw)
				}
				e := fleetdtest.DecodeError(t, raw)
				if e.Error.ErrorType != "unknown-device" || !strings.Contains(e.Error.Message, `"`+did+`"`) {
					t.Errorf("error %+v, want unknown-device naming %q", e.Error, did)
				}
			})
		}
	}
	if n := deviceCount(t, svc); n != 1 {
		t.Errorf("%d devices after the refusals, want 1", n)
	}
}

func TestLabelChangeSetsAndRemovesOnlyTheGivenLabels(t *testing.T) {
	svc := startWithCatalog(t)
	added := mustAddDevice(t, svc, didOf(1), "demo-a", map[string]string{"region": "eu", "role": "a"})

	d := changeDevice(t, svc, http.MethodPatch, didOf(1), "/labels", map[string]any{"role": nil, "site": "x"})
	if want := map[string]string{"region": "eu", "site": "x"}; !reflect.DeepEqual(d.Labels, want) {
		t.Errorf("labels %v, want %v", d.Labels, want)
	}
	if d.Change <= added.Change {
		t.Errorf("change %d, want more than the addition's %d", d.Change, added.Change)
	}
	last := d.Change

	// A new value replaces the old one, and removing a label the device does
	// not have leaves the others as they are.
	d = changeDevice(t, svc, http.MethodPatch, didOf(1), "/labels", map[string]any{"site": "y", "line": nil})
	if want := map[string]string{"region": "eu", "site": "y"}; !reflect.DeepEqual(d.Labels, want) {
		t.Errorf("labels %v, want %v", d.Labels, want)
	}
	if d.Change <= last {
		t.Errorf("change %d, want more than the last %d", d.Change, last)
	}
	if d.DID != didOf(1) || d.DeviceType != "demo-a" || d.State != "Enrolled" {
		t.Errorf("the label change answered %+v, want the device", d)
	}
}

func TestInvalidLabelChangeIsRefusedNamingTheKeyAndChangesNoLabel(t *testing.T) {
	svc := startWithCatalog(t)
	mustAddDevice(t, svc, didOf(1), "demo-a", map[string]string{"region": "eu", "role": "a"})
	before := showDevice(t, svc, didOf(1))
	long := strings.Repeat("k", 64)

	tests := []struct {
		name     string
		body     any
		mentions string
	}{
		{"empty key", map[string]any{"site": "x", "": "a"}, `""`},
		{"key of 64 characters", map[string]any{"site": "x", long: "a"}, `"` + long + `"`},
		{"empty value", map[string]any{"site": "x", "zone": ""}, `"zone"`},
		{"value of 64 characters", map[string]any{"site": "x", "zone": long}, `"zone"`},
		{"value that is a number", map[string]any{"site": "x", "zone": 7}, `"zone"`},
		{"value that is an object", map[string]any{"site": "x", "zone": map[string]any{}}, `"zone"`},
		{"not JSON", []byte(`{"site": "x",`), "body"},
		{"not an object", []byte(`["site"]`), "body"},
		{"no label", map[string]any{}, "labels"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodPatch, "/api/v1/devices/"+didOf(1)+"/labels", svc.AdminToken, tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "invalid-request" {
				t.Errorf("error_type %q, want invalid-request", e.Error.ErrorType)
			}
			if !strings.Contains(e.Error.Message, tc.mentions) {
				t.Errorf("message %q does not name %s", e.Error.Message, tc.mentions)
			}
			if after := showDevice(t, svc, didOf(1)); string(after) != string(before) {
				t.Errorf("device after the refusal is %s, want it as it was: %s", after, before)
			}
		})
	}
}

func TestOverrideIsStoredForTheDeviceAloneAndReplacedNotMerged(t *testing.T) {
	svc := startWithCatalog(t)
	added := mustAddDevice(t, svc, didOf(1), "demo-a", nil)
	mustAddDevice(t, svc, didOf(2), "demo-a", nil)
	other := showDevice(t, svc, didOf(2))

	d := changeDevice(t, svc, http.MethodPut, didOf(1), "/override", map[string]any{"release": "r2"})
	if want := (&override{Release: ptr("r2")}); !reflect.DeepEqual(d.Override, want) {
		t.Errorf("override %+v, want release r2 and no update mode", d.Override)
	}
	if d.Change <= added.Change {
		t.Errorf("change %d, want more than the addition's %d", d.Change, added.Change)
	}
	last := d.Change

	// The answer carries both parts of the override, the one not given null.
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/devices/"+didOf(1), svc.AdminToken, nil)
	var shown map[string]any
	fleetdtest.Decode(t, raw, &shown)
	if want := map[string]any{"release": "r2", "update_mode": nil}; status != http.StatusOK || !reflect.DeepEqual(shown["override"], want) {
		t.Errorf("show answered override %#v, want %v", shown["override"], want)
	}

	d = changeDevice(t, svc, http.MethodPut, didOf(1), "/override", map[string]any{"update_mode": "safe"})
	if want := (&override{UpdateMode: ptr("safe")}); !reflect.DeepEqual(d.Override, want) {
		t.Errorf("override %+v, want no release and update mode safe: the override is replaced, not merged", d.Override)
	}
	if d.Change <= last {
		t.Errorf("change %d, want more than the last %d", d.Change, last)
	}
	last = d.Change

	d = changeDevice(t, svc, http.MethodPut, didOf(1), "/override", map[string]any{"release": "r1", "update_mode": "automatic"})
	if want := (&override{Release: ptr("r1"), UpdateMode: ptr("automatic")}); !reflect.DeepEqual(d.Override, want) {
		t.Errorf("override %+v, want release r1 and update mode automatic", d.Override)
	}
	if d.Change <= last {
		t.Errorf("change %d, want more than the last %d", d.Change, last)
	}

	if after := showDevice(t, svc, didOf(2)); string(after) != string(other) {
		t.Errorf("the other device is %s after the overrides, want it as it was: %s", after, other)
	}
}

func TestInvalidOverrideIsRefusedAndTheOverrideKept(t *testing.T) {
	svc := startWithCatalog(t)
	mustAddDevice(t, svc, didOf(1), "demo-a", nil)
	changeDevice(t, svc, http.MethodPut, didOf(1), "/override", map[string]any{"release": "r1"})
	before := showDevice(t, svc, didOf(1))

	tests := []struct {
		name      string
		body      any
		status    int
		errorType string
		mentions  []string
	}{
		{"release of another device type", map[string]any{"release": "rb"}, http.StatusConflict, "type-mismatch", []string{"rb"}},
		{"release that does not exist", map[string]any{"release": "nope", "update_mode": "safe"}, http.StatusNotFound, "unknown-release", []string{"nope"}},
		{"update mode fast", map[string]any{"update_mode": "fast"}, http.StatusBadRequest, "invalid-request", []string{"update_mode"}},
		{"neither a release nor an update mode", map[string]any{}, http.StatusBadRequest, "invalid-request", []string{"release", "update_mode"}},
		{"both null", map[string]any{"release": nil, "update_mode": nil}, http.StatusBadRequest, "invalid-request", []string{"release", "update_mode"}},
		{"release that is not a name", map[string]any{"release": "R 1"}, http.StatusBadRequest, "invalid-request", []string{"release"}},
		{"unknown extra field", map[string]any{"release": "r2", "colour": "blue"}, http.StatusBadRequest, "invalid-request", []string{"colour"}},
		{"not JSON", []byte(`{"release": "r2",`), http.StatusBadRequest, "invalid-request", []string{"body"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodPut, "/api/v1/devices/"+didOf(1)+"/override", svc.AdminToken, tc.body)
			if status != tc.status {
				t.Fatalf("status %d, want %d: %s", status, tc.status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != tc.errorType {
				t.Errorf("error_type %q, want %s", e.Error.ErrorType, tc.errorType)
			}
			for _, m := range tc.mentions {
				if !strings.Contains(e.Error.Message, m) {
					t.Errorf("message %q does not name %s", e.Error.Message, m)
				}
			}
			if after := showDevice(t, svc, didOf(1)); string(after) != string(before) {
				t.Errorf("device after the refusal is %s, want it as it was: %s", after, before)
			}
		})
	}
}

func TestClearedOverrideIsGoneAndClearingAgainIsAnswered(t *testing.T) {
	svc := startWithCatalog(t)
	mustAddDevice(t, svc, didOf(1), "demo-a", nil)
	set := changeDevice(t, svc, http.MethodPut, didOf(1), "/override", map[string]any{"release": "r2", "update_mode": "safe"})

	d := changeDevice(t, svc, http.MethodDelete, didOf(1), "/override", nil)
	if d.Override != nil {
		t.Errorf("override %+v after clearing it, want null", d.Override)
	}
	if d.Change <= set.Change {
		t.Errorf("change %d, want more than the override's %d", d.Change, set.Change)
	}

	again := changeDevice(t, svc, http.MethodDelete, didOf(1), "/override", nil)
	if again.Override != nil {
		t.Errorf("override %+v after clearing it again, want null", again.Override)
	}
	if again.Change <= d.Change {
		t.Errorf("change %d, want more than the last %d", again.Change, d.Change)
	}
}

func TestTellsThatTheDevicesChangedOnceADeviceIsAddedOrDeletedAndNotAfterARefusal(t *testing.T) {
	svc := startWithCatalog(t)
	store := svc.Server.Fleets()
	ctx := context.Background()
	// What a reader of the store finds each time it is told: it is told
	// after the change is committed, so it finds the change.
	var seen [][]string
	store.OnDevicesChanged(func() {
		devices, err := store.ListDevices(ctx, fleets.DeviceFilter{}, "", 10)
		if err != nil {
			t.Errorf("list the devices: %v", err)
		}
		dids := []string{}
		for _, d := range devices {
			dids = append(dids, d.DID)
		}
		seen = append(seen, dids)
	})

	mustAddDevice(t, svc, didOf(1), "demo-a", nil)
	if _, err := store.AddDevice(ctx, fleets.Device{DID: didOf(1), DeviceType: "demo-a"}); !errors.Is(err, fleets.ErrDeviceExists) {
		t.Fatalf("add the device again: %v, want ErrDeviceExists", err)
	}
	if err := store.DeleteDevice(ctx, didOf(1)); err != nil {
		t.Fatalf("delete the device: %v", err)
	}
	if err := store.DeleteDevice(ctx, didOf(1)); !errors.Is(err, fleets.ErrUnknownDevice) {
		t.Fatalf("delete the device again: %v, want ErrUnknownDevice", err)
	}
	mustAddDevice(t, svc, didOf(2), "demo-a", nil)
	// A deletion that what goes with the device undoes is none.
	undone := errors.New("kept")
	store.OnDeviceDelete(func(context.Context, *sql.Tx, string) error { return undone })
	if err := store.DeleteDevice(ctx, didOf(2)); !errors.Is(err, undone) {
		t.Fatalf("delete a device whose deletion is undone: %v, want the error that undid it", err)
	}

	if want := [][]string{{didOf(1)}, {}, {didOf(2)}}; !reflect.DeepEqual(seen, want) {
		t.Errorf("told of the devices %v, want after the two additions and the one deletion: %v", seen, want)
	}
}

func TestDeletedDeviceIsGone(t *testing.T) {
	svc := startWithCatalog(t)
	mustAddDevice(t, svc, didOf(1), "demo-a", map[string]string{"region": "eu"})
	mustAddDevice(t, svc, didOf(2), "demo-a", nil)
	other := showDevice(t, svc, didOf(2))

	status, raw := svc.Do(t, http.MethodDelete, "/api/v1/devices/"+didOf(1), svc.AdminToken, nil)
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("delete: status %d with %q, want 204 and no body", status, raw)
	}
	status, raw = svc.Do(t, http.MethodGet, "/api/v1/devices/"+didOf(1), svc.AdminToken, nil)
	if status != http.StatusNotFound {
		t.Fatalf("show after the delete: status %d, want 404: %s", status, raw)
	}
	if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != "unknown-device" {
		t.Errorf("show after the delete: error_type %q, want unknown-device", e.Error.ErrorType)
	}
	var dids []string
	rows, err := svc.Server.DB().SqlDB.Query(`SELECT did FROM devices`)
	if err != nil {
		t.Fatalf("read the devices: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var did string
		if err := rows.Scan(&did); err != nil {
			t.Fatalf("read a device: %v", err)
		}
		dids = append(dids, did)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the devices: %v", err)
	}
	if want := []string{didOf(2)}; !slices.Equal(dids, want) {
		t.Errorf("the store holds %v after the delete, want %v", dids, want)
	}
	if listed, want := listDIDs(t, svc, ""), []string{didOf(2)}; !slices.Equal(listed, want) {
		t.Errorf("the device list holds %v after the delete, want %v", listed, want)
	}
	if after := showDevice(t, svc, didOf(2)); string(after) != string(other) {
		t.Errorf("the other device is %s after the delete, want it as it was: %s", after, other)
	}

	// The DID is free again for a device an enrollment adds later.
	again := mustAddDevice(t, svc, didOf(1), "demo-b", nil)
	if again.DeviceType != "demo-b" || len(again.Labels) != 0 {
		t.Errorf("added again as %+v, want a new device of demo-b without labels", again)
	}
}

func TestADeviceTableMadeBeforeDevicesReportedTakesReportsAfterAStart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleetd.db")
	now := time.Now()

	// open opens the database at path with the catalog and the fleets in it.
	open := func() (*apikit.DB, *catalog.Store, *fleets.Store) {
		t.Helper()
		db, err := apikit.OpenDatabase(path)
		if err != nil {
			t.Fatalf("open database: %v", err)
		}
		cat, err := catalog.NewStore(db, nil)
		if err != nil {
			t.Fatalf("catalog.NewStore: %v", err)
		}
		s, err := fleets.NewStore(db, cat, func() time.Time { return now })
		if err != nil {
			t.Fatalf("fleets.NewStore: %v", err)
		}
		return db, cat, s
	}

	db, cat, s := open()
	if _, err := cat.CreateDeviceType(ctx, catalog.DeviceType{Name: "demo-a", OSImageRepository: "ghcr.io/ns/os", Architecture: "aarch64"}); err != nil {
		t.Fatalf("create device type: %v", err)
	}
	added, err := s.AddDevice(ctx, fleets.Device{DID: didOf(1), DeviceType: "demo-a"})
	if err != nil {
		t.Fatalf("add device: %v", err)
	}
	// The table as it was before a device's report had a place in it.
	for _, column := range []string{"actual", "last_seen_ns"} {
		if _, err := db.SqlDB.Exec(`ALTER TABLE devices DROP COLUMN ` + column); err != nil {
			t.Fatalf("drop the column %s: %v", column, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	db, _, s = open()
	d, err := s.Device(ctx, didOf(1))
	if err != nil || d.State != fleets.StateEnrolled || d.Actual != nil || d.LastSeen != nil {
		t.Fatalf("the device of the older table is read as %+v, %v; want it Enrolled without a report", d, err)
	}
	seen, err := s.KeepReport(ctx, didOf(1), json.RawMessage(`{"did":"`+didOf(1)+`"}`))
	if err != nil || !seen.Equal(now) {
		t.Fatalf("KeepReport: arrived at %s, %v; want the clock's time %s", seen, err, now)
	}
	if _, err := s.KeepReport(ctx, didOf(2), json.RawMessage(`{}`)); !errors.Is(err, fleets.ErrUnknownDevice) {
		t.Errorf("KeepReport for a DID of no device: %v, want ErrUnknownDevice", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	// A start on the table with the columns adds nothing and keeps the report.
	db, _, s = open()
	defer db.Close()
	d, err = s.Device(ctx, didOf(1))
	if err != nil || d.State != fleets.StateOnline || string(d.Actual) != `{"did":"`+didOf(1)+`"}` || d.LastSeen == nil || !d.LastSeen.Equal(now) {
		t.Errorf("the device is read as %+v, %v; want it Online with its report of %s", d, err, now)
	}
	if d.Change != added.Change || !reflect.DeepEqual(d.Desired, added.Desired) {
		t.Errorf("the report changed the device: change %d and desired %+v, want %d and %+v as added",
			d.Change, d.Desired, added.Change, added.Desired)
	}
	now = now.Add(fleets.OnlineFor)
	counts, err := s.CountDevices(ctx)
	if d, _ := s.Device(ctx, didOf(1)); err != nil || d.State != fleets.StateOffline || counts != (fleets.DeviceCounts{Offline: 1}) {
		t.Errorf("%s later the device is %s and the counts are %+v, %v; want it Offline and counted so", fleets.OnlineFor, d.State, counts, err)
	}
}

func TestListsTheDIDsOfTheDevicesAFilterChoosesInTheirOrderAndInPages(t *testing.T) {
	svc := startWithCatalog(t)
	store := svc.Server.Fleets()
	ctx := context.Background()
	for _, n := range []int{3, 1, 2} {
		mustAddDevice(t, svc, didOf(n), "demo-a", nil)
	}
	for _, tt := range []struct {
		name   string
		filter fleets.DeviceFilter
		after  string
		limit  int
		want   []string
	}{
		{"every device", fleets.DeviceFilter{}, "", 10, []string{didOf(1), didOf(2), didOf(3)}},
		{"a first page", fleets.DeviceFilter{}, "", 2, []string{didOf(1), didOf(2)}},
		{"the page after it", fleets.DeviceFilter{}, didOf(2), 2, []string{didOf(3)}},
		{"a state every device is in", fleets.DeviceFilter{State: fleets.StateEnrolled}, "", 10, []string{didOf(1), didOf(2), didOf(3)}},
		{"a state none is in", fleets.DeviceFilter{State: fleets.StateOnline}, "", 10, []string{}},
		{"a state that is none", fleets.DeviceFilter{State: "Sleeping"}, "", 10, []string{}},
		{"a fleet without members", fleets.DeviceFilter{Fleet: "none"}, "", 10, []string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := store.ListDIDs(ctx, tt.filter, tt.after, tt.limit)
			if err != nil {
				t.Fatalf("list the DIDs: %v", err)
			}
			if got == nil || !slices.Equal(got, tt.want) {
				t.Errorf("the DIDs are %v, want %v", got, tt.want)
			}
			devices, err := store.ListDevices(ctx, tt.filter, tt.after, tt.limit)
			if err != nil {
				t.Fatalf("list the devices: %v", err)
			}
			if len(devices) != len(got) {
				t.Errorf("%d devices are listed for %d DIDs, want as many", len(devices), len(got))
			}
		})
	}
}
