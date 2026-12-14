package fleets_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// auditEntries returns every entry of the fleet service's audit log, oldest
// first.
func auditEntries(t *testing.T, svc *fleetdtest.Service) []audit.Entry {
	t.Helper()
	page, err := svc.Server.AuditLog().List(context.Background(), audit.Filter{Limit: audit.MaxLimit})
	if err != nil {
		t.Fatalf("list audit entries: %v", err)
	}
	if page.NextCursor != "" {
		t.Fatalf("more than %d audit entries", audit.MaxLimit)
	}
	// The audit log lists the newest entry first.
	entries := make([]audit.Entry, 0, len(page.Items))
	for i := len(page.Items) - 1; i >= 0; i-- {
		entries = append(entries, page.Items[i])
	}
	return entries
}

// everyPermissionBut returns every permission the fleet service registers,
// each "resource:action", except except.
func everyPermissionBut(except string) []string {
	var perms []string
	for _, p := range fleetd.Permissions() {
		if name := p.Resource + ":" + p.Action; name != except {
			perms = append(perms, name)
		}
	}
	return perms
}

func TestRequestsWithoutTheNeededPermissionAreRefusedAndChangeNothing(t *testing.T) {
	svc := startWithCatalog(t)
	mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "selector": map[string]string{"region": "eu"}})
	mustCreateFleet(t, svc, map[string]any{"name": "f2", "device_type": "demo-b"})
	mustAddDevice(t, svc, didOf(1), "demo-a", map[string]string{"region": "eu"})
	mustAddDevice(t, svc, didOf(2), "demo-a", nil)

	endpoints := []struct {
		name   string
		method string
		path   string
		body   any
		needs  string
	}{
		{"list fleets", http.MethodGet, "/api/v1/fleets", nil, "fleets:read"},
		{"show a fleet", http.MethodGet, "/api/v1/fleets/f1", nil, "fleets:read"},
		{"create a fleet", http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f3", "device_type": "demo-a", "selector": map[string]string{"region": "us"}}, "fleets:write"},
		{"change a fleet", http.MethodPatch, "/api/v1/fleets/f1", map[string]any{"release": "r1"}, "fleets:write"},
		{"delete a fleet", http.MethodDelete, "/api/v1/fleets/f2", nil, "fleets:write"},
		{"list devices", http.MethodGet, "/api/v1/devices", nil, "devices:read"},
		{"show a device", http.MethodGet, "/api/v1/devices/" + didOf(1), nil, "devices:read"},
		{"label a device", http.MethodPatch, "/api/v1/devices/" + didOf(1) + "/labels", map[string]any{"zone": "a"}, "devices:write"},
		{"override a device", http.MethodPut, "/api/v1/devices/" + didOf(1) + "/override", map[string]any{"release": "r2"}, "devices:write"},
		{"clear a device's override", http.MethodDelete, "/api/v1/devices/" + didOf(1) + "/override", nil, "devices:write"},
		{"delete a device", http.MethodDelete, "/api/v1/devices/" + didOf(2), nil, "devices:write"},
	}

	userID := svc.CreateLocalUser(t, "agent")
	without := map[string]string{}
	only := map[string]string{}
	for _, ep := range endpoints {
		if _, ok := without[ep.needs]; !ok {
			without[ep.needs] = svc.CreateToken(t, userID, everyPermissionBut(ep.needs)...)
			only[ep.needs] = svc.CreateToken(t, userID, ep.needs)
		}
	}

	for _, ep := range endpoints {
		t.Run("without "+ep.needs+": "+ep.name, func(t *testing.T) {
			fleetsBefore, devicesBefore := fleetCount(t, svc), deviceCount(t, svc)
			entriesBefore, changeBefore := len(auditEntries(t, svc)), lastChange(t, svc)
			f1, f2 := showFleet(t, svc, "f1"), showFleet(t, svc, "f2")
			d1, d2 := showDevice(t, svc, didOf(1)), showDevice(t, svc, didOf(2))

			status, raw := svc.Do(t, ep.method, ep.path, without[ep.needs], ep.body)
			if status != http.StatusForbidden {
				t.Fatalf("status %d, want 403: %s", status, raw)
			}
			if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != "forbidden" {
				t.Errorf("error_type %q, want forbidden", e.Error.ErrorType)
			}

			if n := fleetCount(t, svc); n != fleetsBefore {
				t.Errorf("%d fleets after the refusal, want %d", n, fleetsBefore)
			}
			if n := deviceCount(t, svc); n != devicesBefore {
				t.Errorf("%d devices after the refusal, want %d", n, devicesBefore)
			}
			if n := len(auditEntries(t, svc)); n != entriesBefore {
				t.Errorf("%d audit entries after the refusal, want %d", n, entriesBefore)
			}
			if n := lastChange(t, svc); n != changeBefore {
				t.Errorf("last change %d after the refusal, want %d", n, changeBefore)
			}
			for _, unchanged := range []struct {
				what          string
				before, after []byte
			}{
				{"fleet f1", f1, showFleet(t, svc, "f1")},
				{"fleet f2", f2, showFleet(t, svc, "f2")},
				{"device 1", d1, showDevice(t, svc, didOf(1))},
				{"device 2", d2, showDevice(t, svc, didOf(2))},
			} {
				if string(unchanged.after) != string(unchanged.before) {
					t.Errorf("%s is %s after the refusal, want %s", unchanged.what, unchanged.after, unchanged.before)
				}
			}
		})
	}

	for _, ep := range endpoints {
		t.Run("with only "+ep.needs+": "+ep.name, func(t *testing.T) {
			status, raw := svc.Do(t, ep.method, ep.path, only[ep.needs], ep.body)
			if status == http.StatusForbidden || status < 200 || status > 299 {
				t.Errorf("status %d, want 2xx: %s", status, raw)
			}
		})
	}
}

func TestFleetAndDeviceChangesAreAuditedUnderTheirResource(t *testing.T) {
	svc := startWithCatalog(t)
	did := didOf(1)
	// A device is added by an enrollment, not by a request: no entry.
	mustAddDevice(t, svc, did, "demo-a", map[string]string{"region": "eu"})
	mustAddDevice(t, svc, didOf(2), "demo-a", map[string]string{"region": "eu"})
	setup := len(auditEntries(t, svc))

	// Each change works out the desired state of the devices it affects; the
	// working-out is no request and records nothing of its own.
	mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "selector": map[string]string{"region": "eu"}, "release": "r1"})
	patchFleet(t, svc, "f1", map[string]any{"release": "r2"})
	changeDevice(t, svc, http.MethodPatch, did, "/labels", map[string]any{"zone": "a"})
	changeDevice(t, svc, http.MethodPut, did, "/override", map[string]any{"release": "r1"})
	changeDevice(t, svc, http.MethodDelete, did, "/override", nil)
	mustDelete(t, svc, "/api/v1/devices/"+did)
	deleteFleet(t, svc, "f1")

	want := []string{
		"fleet.create fleets/f1",
		"fleet.set fleets/f1",
		"device.label devices/" + did,
		"device.override-set devices/" + did,
		"device.override-clear devices/" + did,
		"device.delete devices/" + did,
		"fleet.delete fleets/f1",
	}
	var got []string
	for _, e := range auditEntries(t, svc)[setup:] {
		got = append(got, e.Action+" "+e.Resource)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("audit entries of the changes, oldest first:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The entries are listed by GET /audit, by their resource too.
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/audit?resource=devices/"+did, svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list audit: status %d, want 200: %s", status, raw)
	}
	var page audit.Page
	fleetdtest.Decode(t, raw, &page)
	if len(page.Items) != 4 {
		t.Errorf("resource=devices/%s listed %d entries, want 4: %s", did, len(page.Items), raw)
	}
}
