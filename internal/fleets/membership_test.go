package fleets_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/fleets"
)

// showDeviceObject returns the device did as GET /devices/did answers it,
// and fails the test unless the fleet service answers 200.
func showDeviceObject(t *testing.T, svc *fleetdtest.Service, did string) fleets.Device {
	t.Helper()
	var d fleets.Device
	fleetdtest.Decode(t, showDevice(t, svc, did), &d)
	return d
}

// waitForDevice shows the device did every 50 ms until ok holds for it, for
// at most 5 s, and returns it; it fails the test with the device last shown
// when ok never holds. want says what ok waits for.
func waitForDevice(t *testing.T, svc *fleetdtest.Service, did, want string, ok func(fleets.Device) bool) fleets.Device {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		d := showDeviceObject(t, svc, did)
		if ok(d) {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatalf("device %s is not %s within 5 s: %+v", did, want, d)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// fleetOf is the name of the fleet d belongs to, "" for none.
func fleetOf(d fleets.Device) string {
	if d.Fleet == nil {
		return ""
	}
	return *d.Fleet
}

// releaseOf is the desired release of d, "" for none.
func releaseOf(d fleets.Device) string {
	if d.Desired.Release == nil {
		return ""
	}
	return *d.Desired.Release
}

// conditionsOf returns the conditions of d of the type typ.
func conditionsOf(d fleets.Device, typ string) []fleets.Condition {
	var found []fleets.Condition
	for _, c := range d.Conditions {
		if c.Type == typ {
			found = append(found, c)
		}
	}
	return found
}

// deleteFleet deletes the fleet name with the admin token, and fails the
// test unless the fleet service answers 204.
func deleteFleet(t *testing.T, svc *fleetdtest.Service, name string) {
	t.Helper()
	status, raw := svc.Do(t, http.MethodDelete, "/api/v1/fleets/"+name, svc.AdminToken, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete fleet %s: status %d, want 204: %s", name, status, raw)
	}
}

// patchFleet changes the fleet name as body says with the admin token, fails
// the test unless the fleet service answers 200, and returns the answer.
func patchFleet(t *testing.T, svc *fleetdtest.Service, name string, body any) fleet {
	t.Helper()
	status, raw := svc.Do(t, http.MethodPatch, "/api/v1/fleets/"+name, svc.AdminToken, body)
	if status != http.StatusOK {
		t.Fatalf("change fleet %s with %v: status %d, want 200: %s", name, body, status, raw)
	}
	var f fleet
	fleetdtest.Decode(t, raw, &f)
	return f
}

func TestDeviceBelongsToTheFleetOfItsTypeWhoseSelectorItMatches(t *testing.T) {
	all := []fleets.Fleet{
		{Name: "f-eu", DeviceType: "demo-a", Selector: map[string]string{"region": "eu"}},
		{Name: "f-all-b", DeviceType: "demo-b", Selector: map[string]string{}},
	}
	tests := []struct {
		name       string
		deviceType string
		labels     map[string]string
		fleet      string
		conditions []string
	}{
		{"every pair of the selector and more", "demo-a", map[string]string{"region": "eu", "x": "1"}, "f-eu", nil},
		{"another value for the selector's key", "demo-a", map[string]string{"region": "us"}, "", nil},
		{"no labels against a selector with a pair", "demo-a", map[string]string{}, "", nil},
		{"no labels against an empty selector", "demo-b", map[string]string{}, "f-all-b", nil},
		{"labels against an empty selector", "demo-b", map[string]string{"region": "eu"}, "f-all-b", []string{fleets.ConditionTypeMismatch}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := fleets.Device{DID: didOf(1), DeviceType: tc.deviceType, Labels: tc.labels}
			f, conditions := fleets.Membership(d, all)
			got := ""
			if f != nil {
				got = f.Name
			}
			if got != tc.fleet {
				t.Errorf("fleet %q, want %q", got, tc.fleet)
			}
			var types []string
			for _, c := range conditions {
				types = append(types, c.Type)
			}
			if fmt.Sprint(types) != fmt.Sprint(tc.conditions) {
				t.Errorf("conditions %+v, want the types %v", conditions, tc.conditions)
			}
		})
	}
}

func TestDeviceMatchedByTwoFleetsBelongsToNeitherAndKeepsItsDesiredState(t *testing.T) {
	svc := startWithCatalog(t)
	mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "selector": map[string]string{"region": "eu"}, "release": "r1"})
	mustAddDevice(t, svc, didOf(1), "demo-a", map[string]string{"region": "eu", "line": "a"})
	before := waitForDevice(t, svc, didOf(1), "a member of f1 on r1", func(d fleets.Device) bool {
		return fleetOf(d) == "f1" && releaseOf(d) == "r1"
	})

	mustCreateFleet(t, svc, map[string]any{"name": "f2", "device_type": "demo-a", "selector": map[string]string{"line": "a"}, "release": "r2"})
	d := waitForDevice(t, svc, didOf(1), "in a fleet conflict", func(d fleets.Device) bool {
		return d.Fleet == nil && len(conditionsOf(d, fleets.ConditionFleetConflict)) == 1
	})
	msg := conditionsOf(d, fleets.ConditionFleetConflict)[0].Message
	if !strings.Contains(msg, `"f1"`) || !strings.Contains(msg, `"f2"`) {
		t.Errorf("fleet-conflict message %q does not name both f1 and f2", msg)
	}
	if releaseOf(d) != "r1" || d.Desired.Change != before.Desired.Change || d.Desired.UpdateMode != before.Desired.UpdateMode {
		t.Errorf("desired state in the conflict is %+v, want the one before it: %+v", d.Desired, before.Desired)
	}

	deleteFleet(t, svc, "f2")
	waitForDevice(t, svc, didOf(1), "back in f1 without conditions", func(d fleets.Device) bool {
		return fleetOf(d) == "f1" && len(d.Conditions) == 0 && releaseOf(d) == "r1"
	})
}

func TestDeviceMatchingAFleetOfAnotherTypeIsShownWithATypeMismatch(t *testing.T) {
	svc := startWithCatalog(t)
	mustCreateFleet(t, svc, map[string]any{"name": "f-eu", "device_type": "demo-a", "selector": map[string]string{"region": "eu"}, "release": "r1"})
	mustCreateFleet(t, svc, map[string]any{"name": "f-all-a", "device_type": "demo-a", "release": "r2"})
	mustCreateFleet(t, svc, map[string]any{"name": "fb", "device_type": "demo-b", "selector": map[string]string{"region": "eu"}, "release": "rb"})
	mustAddDevice(t, svc, didOf(1), "demo-b", map[string]string{"region": "eu"})

	d := waitForDevice(t, svc, didOf(1), "shown with a type mismatch", func(d fleets.Device) bool {
		return len(d.Conditions) > 0
	})
	if len(d.Conditions) != 1 || d.Conditions[0].Type != fleets.ConditionTypeMismatch {
		t.Fatalf("conditions %+v, want one type-mismatch", d.Conditions)
	}
	if msg := d.Conditions[0].Message; !strings.Contains(msg, `"f-eu"`) || strings.Contains(msg, "f-all-a") {
		t.Errorf("type-mismatch message %q, want it to name f-eu and not f-all-a", msg)
	}
	if fleetOf(d) != "fb" || releaseOf(d) != "rb" {
		t.Errorf("fleet %q with desired release %q, want what its own type's fleet gives it: fb and rb", fleetOf(d), releaseOf(d))
	}
}

func TestMembershipIsWorkedOutAgainAfterEachKindOfChange(t *testing.T) {
	tests := []struct {
		name string
		// labels are the device's labels before the change; nil when the
		// change adds the device.
		labels map[string]string
		before string
		change func(t *testing.T, svc *fleetdtest.Service)
		want   string
	}{
		{"label added so the device matches", map[string]string{}, "", func(t *testing.T, svc *fleetdtest.Service) {
			changeDevice(t, svc, http.MethodPatch, didOf(1), "/labels", map[string]any{"region": "eu"})
		}, "f1"},
		{"label removed so it no longer matches", map[string]string{"region": "eu"}, "f1", func(t *testing.T, svc *fleetdtest.Service) {
			changeDevice(t, svc, http.MethodPatch, didOf(1), "/labels", map[string]any{"region": nil})
		}, ""},
		{"selector changed", map[string]string{"region": "us"}, "", func(t *testing.T, svc *fleetdtest.Service) {
			patchFleet(t, svc, "f1", map[string]any{"selector": map[string]string{"region": "us"}})
		}, "f1"},
		{"fleet deleted", map[string]string{"region": "eu"}, "f1", func(t *testing.T, svc *fleetdtest.Service) {
			deleteFleet(t, svc, "f1")
		}, ""},
		{"device added with matching labels", nil, "", func(t *testing.T, svc *fleetdtest.Service) {
			mustAddDevice(t, svc, didOf(1), "demo-a", map[string]string{"region": "eu"})
		}, "f1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := startWithCatalog(t)
			mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "selector": map[string]string{"region": "eu"}, "release": "r1"})
			if tc.labels != nil {
				mustAddDevice(t, svc, didOf(1), "demo-a", tc.labels)
				waitForDevice(t, svc, didOf(1), fmt.Sprintf("in fleet %q before the change", tc.before), func(d fleets.Device) bool {
					return fleetOf(d) == tc.before
				})
			}
			tc.change(t, svc)
			waitForDevice(t, svc, didOf(1), fmt.Sprintf("in fleet %q after the change", tc.want), func(d fleets.Device) bool {
				return fleetOf(d) == tc.want
			})
		})
	}
}
