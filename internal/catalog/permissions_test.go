package catalog_test

import (
	"net/http"
	"testing"

	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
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
		{"delete a device type", http.MethodDelete, "/api/v1/device-types/demo-a", nil},
		{"create a release", http.MethodPost, "/api/v1/releases", releaseOf("r1", "demo-a")},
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
