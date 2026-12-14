package catalog_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// refuseWrites makes every write to table fail while the fleet service runs,
// as a database that cannot be written does; reads still work.
func refuseWrites(t *testing.T, svc *fleetdtest.Service, table string) {
	t.Helper()
	for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
		stmt := `CREATE TRIGGER refuse_` + op + `_` + table + ` BEFORE ` + op + ` ON ` + table +
			` BEGIN SELECT RAISE(ABORT, 'the database cannot be written'); END`
		if _, err := svc.Server.DB().SqlDB.Exec(stmt); err != nil {
			t.Fatalf("make %s on %s fail: %v", op, table, err)
		}
	}
}

func TestChangesAreRefusedAsUnavailableWhileTheDatabaseCannotBeWritten(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	mustCreateRelease(t, svc, releaseOf("r0", "demo-a"))
	demoC := demoA()
	demoC["name"] = "demo-c"
	mustCreateDeviceType(t, svc, demoC)
	refuseWrites(t, svc, "device_types")
	refuseWrites(t, svc, "releases")

	demoB := demoA()
	demoB["name"] = "demo-b"
	changes := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"create a device type", http.MethodPost, "/api/v1/device-types", demoB},
		{"change a device type", http.MethodPatch, "/api/v1/device-types/demo-a", map[string]any{"default_release": "r0"}},
		{"delete a device type", http.MethodDelete, "/api/v1/device-types/demo-c", nil},
		{"create a release", http.MethodPost, "/api/v1/releases", releaseOf("r1", "demo-a")},
		{"delete a release", http.MethodDelete, "/api/v1/releases/r0", nil},
	}
	for _, tc := range changes {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, tc.method, tc.path, svc.AdminToken, tc.body)
			if status != http.StatusServiceUnavailable {
				t.Fatalf("status %d, want 503: %s", status, raw)
			}
			if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != "unavailable" {
				t.Errorf("error_type %q, want unavailable", e.Error.ErrorType)
			}
		})
	}

	status, raw := svc.Do(t, http.MethodGet, "/api/v1/device-types/demo-a", svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("show while writes fail: status %d, want 200: %s", status, raw)
	}
	var dt deviceType
	fleetdtest.Decode(t, raw, &dt)
	if dt.Name != "demo-a" {
		t.Errorf("show answered %+v, want demo-a", dt)
	}
}

// auditEntryCount returns how many entries the fleet service's audit log
// holds.
func auditEntryCount(t *testing.T, svc *fleetdtest.Service) int {
	t.Helper()
	page, err := svc.Server.AuditLog().List(context.Background(), audit.Filter{Limit: audit.MaxLimit})
	if err != nil {
		t.Fatalf("list audit entries: %v", err)
	}
	if page.NextCursor != "" {
		t.Fatalf("more than %d audit entries", audit.MaxLimit)
	}
	return len(page.Items)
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
	svc := fleetdtest.Start(t)
	demoB := demoA()
	demoB["name"] = "demo-b"
	demoC := demoA()
	demoC["name"] = "demo-c"
	mustCreateDeviceType(t, svc, demoA())
	mustCreateDeviceType(t, svc, demoB)
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))
	mustCreateRelease(t, svc, releaseOf("r2", "demo-a"))

	endpoints := []struct {
		name   string
		method string
		path   string
		body   any
		needs  string
	}{
		{"create a device type", http.MethodPost, "/api/v1/device-types", demoC, "device_types:write"},
		{"list device types", http.MethodGet, "/api/v1/device-types", nil, "device_types:read"},
		{"show a device type", http.MethodGet, "/api/v1/device-types/demo-a", nil, "device_types:read"},
		{"set a default release", http.MethodPatch, "/api/v1/device-types/demo-a", map[string]any{"default_release": "r1"}, "device_types:write"},
		{"delete a device type", http.MethodDelete, "/api/v1/device-types/demo-b", nil, "device_types:write"},
		{"create a release", http.MethodPost, "/api/v1/releases", releaseOf("r3", "demo-a"), "releases:write"},
		{"list releases", http.MethodGet, "/api/v1/releases", nil, "releases:read"},
		{"show a release", http.MethodGet, "/api/v1/releases/r1", nil, "releases:read"},
		{"delete a release", http.MethodDelete, "/api/v1/releases/r2", nil, "releases:write"},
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
			types, releases, entries := deviceTypeCount(t, svc), releaseCount(t, svc), auditEntryCount(t, svc)
			status, raw := svc.Do(t, ep.method, ep.path, without[ep.needs], ep.body)
			if status != http.StatusForbidden {
				t.Fatalf("status %d, want 403: %s", status, raw)
			}
			if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != "forbidden" {
				t.Errorf("error_type %q, want forbidden", e.Error.ErrorType)
			}
			if n := deviceTypeCount(t, svc); n != types {
				t.Errorf("%d device types after the refusal, want %d", n, types)
			}
			if n := releaseCount(t, svc); n != releases {
				t.Errorf("%d releases after the refusal, want %d", n, releases)
			}
			if n := auditEntryCount(t, svc); n != entries {
				t.Errorf("%d audit entries after the refusal, want %d", n, entries)
			}
			if dt := showDeviceType(t, svc, "demo-a"); dt.DefaultRelease != nil {
				t.Errorf("demo-a has default release %q after the refusal, want none", *dt.DefaultRelease)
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

func TestChangesAreAuditedUnderTheirResource(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))
	for _, body := range []any{map[string]any{"default_release": "r1"}, map[string]any{"default_release": nil}} {
		if status, raw := setDefaultRelease(t, svc, "demo-a", body); status != http.StatusOK {
			t.Fatalf("set default release %v: status %d, want 200: %s", body, status, raw)
		}
	}
	mustDelete(t, svc, "/api/v1/releases/r1")
	mustDelete(t, svc, "/api/v1/device-types/demo-a")

	entries := func(query string) []audit.Entry {
		t.Helper()
		status, raw := svc.Do(t, http.MethodGet, "/api/v1/audit"+query, svc.AdminToken, nil)
		if status != http.StatusOK {
			t.Fatalf("list audit%s: status %d, want 200: %s", query, status, raw)
		}
		var page audit.Page
		fleetdtest.Decode(t, raw, &page)
		return page.Items
	}

	want := []string{
		"device-type.create device-types/demo-a",
		"release.create releases/r1",
		"device-type.set device-types/demo-a",
		"device-type.set device-types/demo-a",
		"release.delete releases/r1",
		"device-type.delete device-types/demo-a",
	}
	all := entries("")
	var got []string
	// The audit log lists the newest entry first.
	for i := len(all) - 1; i >= 0; i-- {
		got = append(got, all[i].Action+" "+all[i].Resource)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("audit log, oldest first:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	if n := len(entries("?resource=device-types/demo-a")); n != 4 {
		t.Errorf("resource=device-types/demo-a listed %d entries, want 4", n)
	}
	if n := len(entries("?resource=releases/r1")); n != 2 {
		t.Errorf("resource=releases/r1 listed %d entries, want 2", n)
	}
}
