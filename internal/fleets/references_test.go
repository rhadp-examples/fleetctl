package fleets_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
)

// mustDelete deletes path with the admin token, and fails the test unless
// the fleet service answers 204.
func mustDelete(t *testing.T, svc *fleetdtest.Service, path string) {
	t.Helper()
	status, raw := svc.Do(t, http.MethodDelete, path, svc.AdminToken, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete %s: status %d, want 204: %s", path, status, raw)
	}
}

// mustExist fails the test unless GET path answers 200 with the admin token.
func mustExist(t *testing.T, svc *fleetdtest.Service, path string) {
	t.Helper()
	if status, raw := svc.Do(t, http.MethodGet, path, svc.AdminToken, nil); status != http.StatusOK {
		t.Fatalf("show %s: status %d, want 200: %s", path, status, raw)
	}
}

// referToReleaseByAKeptDesiredState leaves r1 named by nothing but the
// desired state a device keeps in a fleet conflict: the device is on r1 in
// f1, f2 matches it too, and f1 moves on to r2. It returns the device as the
// refusal names it.
func referToReleaseByAKeptDesiredState(t *testing.T, svc *fleetdtest.Service) string {
	t.Helper()
	mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "selector": map[string]string{"region": "eu"}, "release": "r1"})
	mustAddDevice(t, svc, didOf(7), "demo-a", map[string]string{"region": "eu", "line": "a"})
	mustCreateFleet(t, svc, map[string]any{"name": "f2", "device_type": "demo-a", "selector": map[string]string{"line": "a"}, "release": "r2"})
	patchFleet(t, svc, "f1", map[string]any{"release": "r2"})
	waitForDevice(t, svc, didOf(7), "in a fleet conflict, kept on r1", func(d fleets.Device) bool {
		return len(conditionsOf(d, fleets.ConditionFleetConflict)) == 1 && releaseOf(d) == "r1"
	})
	return "devices/" + didOf(7)
}

func TestDeleteOfWhatAFleetOrADeviceRefersToIsRefusedUntilTheReferenceIsGone(t *testing.T) {
	cases := []struct {
		name string
		// refer makes the reference and returns the referrer as the refusal
		// names it.
		refer func(t *testing.T, svc *fleetdtest.Service) string
		// deleted is the path of the object whose delete is refused.
		deleted string
		// unrefer removes the reference.
		unrefer func(t *testing.T, svc *fleetdtest.Service)
	}{
		{
			name: "device type of a fleet",
			refer: func(t *testing.T, svc *fleetdtest.Service) string {
				mustCreateDeviceType(t, svc, "demo-c")
				mustCreateFleet(t, svc, map[string]any{"name": "fc", "device_type": "demo-c"})
				return "fleets/fc"
			},
			deleted: "/api/v1/device-types/demo-c",
			unrefer: func(t *testing.T, svc *fleetdtest.Service) { deleteFleet(t, svc, "fc") },
		},
		{
			name: "device type of a device",
			refer: func(t *testing.T, svc *fleetdtest.Service) string {
				mustCreateDeviceType(t, svc, "demo-c")
				mustAddDevice(t, svc, didOf(7), "demo-c", nil)
				return "devices/" + didOf(7)
			},
			deleted: "/api/v1/device-types/demo-c",
			unrefer: func(t *testing.T, svc *fleetdtest.Service) { mustDelete(t, svc, "/api/v1/devices/"+didOf(7)) },
		},
		{
			name: "release named by a fleet",
			refer: func(t *testing.T, svc *fleetdtest.Service) string {
				mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "release": "r2"})
				return "fleets/f1"
			},
			deleted: "/api/v1/releases/r2",
			unrefer: func(t *testing.T, svc *fleetdtest.Service) {
				patchFleet(t, svc, "f1", map[string]any{"release": nil})
			},
		},
		{
			name: "release named by a device override",
			refer: func(t *testing.T, svc *fleetdtest.Service) string {
				mustAddDevice(t, svc, didOf(7), "demo-a", nil)
				changeDevice(t, svc, http.MethodPut, didOf(7), "/override", map[string]any{"release": "r2"})
				return "devices/" + didOf(7)
			},
			deleted: "/api/v1/releases/r2",
			unrefer: func(t *testing.T, svc *fleetdtest.Service) {
				changeDevice(t, svc, http.MethodDelete, didOf(7), "/override", nil)
			},
		},
		{
			name:    "release kept in the desired state of a device in a fleet conflict",
			refer:   referToReleaseByAKeptDesiredState,
			deleted: "/api/v1/releases/r1",
			unrefer: func(t *testing.T, svc *fleetdtest.Service) {
				deleteFleet(t, svc, "f2")
				waitForDevice(t, svc, didOf(7), "in f1 on r2", func(d fleets.Device) bool {
					return fleetOf(d) == "f1" && releaseOf(d) == "r2"
				})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := startWithCatalog(t)
			referrer := tc.refer(t, svc)

			status, raw := svc.Do(t, http.MethodDelete, tc.deleted, svc.AdminToken, nil)
			if status != http.StatusConflict {
				t.Fatalf("delete %s: status %d, want 409: %s", tc.deleted, status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "in-use" || !strings.Contains(e.Error.Message, referrer) {
				t.Errorf("error %+v, want in-use naming %s", e.Error, referrer)
			}
			mustExist(t, svc, tc.deleted)
			mustExist(t, svc, "/api/v1/"+referrer)

			tc.unrefer(t, svc)
			mustDelete(t, svc, tc.deleted)
		})
	}
}

func TestRefusedDeleteNamesAtMostTenReferrersAndHowManyThereAre(t *testing.T) {
	svc := startWithCatalog(t)
	mustCreateDeviceType(t, svc, "demo-c")
	mustCreateFleet(t, svc, map[string]any{"name": "fc", "device_type": "demo-c"})
	for n := 1; n <= 11; n++ {
		mustAddDevice(t, svc, didOf(n), "demo-c", nil)
	}

	status, raw := svc.Do(t, http.MethodDelete, "/api/v1/device-types/demo-c", svc.AdminToken, nil)
	if status != http.StatusConflict {
		t.Fatalf("delete: status %d, want 409: %s", status, raw)
	}
	e := fleetdtest.DecodeError(t, raw)
	if e.Error.ErrorType != "in-use" {
		t.Errorf("error_type %q, want in-use", e.Error.ErrorType)
	}
	// The devices sort before the fleet, so the ten named are devices and
	// the fleet is one of the two more.
	for n := 1; n <= 10; n++ {
		if !strings.Contains(e.Error.Message, "devices/"+didOf(n)) {
			t.Errorf("message %q does not name devices/%s", e.Error.Message, didOf(n))
		}
	}
	for _, unnamed := range []string{"devices/" + didOf(11), "fleets/fc"} {
		if strings.Contains(e.Error.Message, unnamed) {
			t.Errorf("message %q names %s, want at most ten referrers", e.Error.Message, unnamed)
		}
	}
	if !strings.Contains(e.Error.Message, "12 references") || !strings.Contains(e.Error.Message, "and 2 more") {
		t.Errorf("message %q, want it to say 12 references and 2 more", e.Error.Message)
	}
	mustExist(t, svc, "/api/v1/device-types/demo-c")
}
