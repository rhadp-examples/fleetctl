package catalog_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// mustBeInUse sends a DELETE to path and fails the test unless the fleet
// service refuses it with 409 in-use. It returns the refusal's message.
func mustBeInUse(t *testing.T, svc *fleetdtest.Service, path string) string {
	t.Helper()
	status, raw := svc.Do(t, http.MethodDelete, path, svc.AdminToken, nil)
	if status != http.StatusConflict {
		t.Fatalf("delete %s: status %d, want 409: %s", path, status, raw)
	}
	e := fleetdtest.DecodeError(t, raw)
	if e.Error.ErrorType != "in-use" {
		t.Errorf("delete %s: error_type %q, want in-use", path, e.Error.ErrorType)
	}
	return e.Error.Message
}

// mustDelete sends a DELETE to path and fails the test unless the fleet
// service answers 204.
func mustDelete(t *testing.T, svc *fleetdtest.Service, path string) {
	t.Helper()
	if status, raw := svc.Do(t, http.MethodDelete, path, svc.AdminToken, nil); status != http.StatusNoContent {
		t.Fatalf("delete %s: status %d, want 204: %s", path, status, raw)
	}
}

func TestDeviceTypeWithReleasesIsNotDeleted(t *testing.T) {
	tests := []struct {
		name     string
		releases int
		format   string
		named    int
	}{
		{"two releases", 2, "r%d", 2},
		{"twelve releases", 12, "r%02d", 10},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := fleetdtest.Start(t)
			mustCreateDeviceType(t, svc, demoA())
			var names []string
			for i := 1; i <= tc.releases; i++ {
				name := fmt.Sprintf(tc.format, i)
				names = append(names, name)
				mustCreateRelease(t, svc, releaseOf(name, "demo-a"))
			}

			msg := mustBeInUse(t, svc, "/api/v1/device-types/demo-a")
			for i, name := range names {
				if named := strings.Contains(msg, "releases/"+name); named != (i < tc.named) {
					t.Errorf("message %q names releases/%s: %v, want %v", msg, name, named, i < tc.named)
				}
			}
			if !strings.Contains(msg, fmt.Sprintf("in use by %d references", tc.releases)) {
				t.Errorf("message %q does not say there are %d", msg, tc.releases)
			}

			showDeviceType(t, svc, "demo-a")
			for _, name := range names {
				showRelease(t, svc, name)
			}
			if n := releaseCount(t, svc); n != tc.releases {
				t.Errorf("%d releases after the refusal, want %d", n, tc.releases)
			}
		})
	}
}

func TestReleaseThatIsADefaultIsNotDeleted(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))
	if status, raw := setDefaultRelease(t, svc, "demo-a", map[string]any{"default_release": "r1"}); status != http.StatusOK {
		t.Fatalf("set r1: status %d, want 200: %s", status, raw)
	}

	msg := mustBeInUse(t, svc, "/api/v1/releases/r1")
	if !strings.Contains(msg, "demo-a") {
		t.Errorf("message %q does not name demo-a", msg)
	}
	showRelease(t, svc, "r1")

	if status, raw := setDefaultRelease(t, svc, "demo-a", map[string]any{"default_release": nil}); status != http.StatusOK {
		t.Fatalf("clear: status %d, want 200: %s", status, raw)
	}
	mustDelete(t, svc, "/api/v1/releases/r1")
}

func TestDeleteAsksEveryRegisteredKindOfReference(t *testing.T) {
	tests := []struct {
		name string
		kind catalog.Kind
		of   string
		path string
	}{
		{"release", catalog.KindRelease, "r1", "/api/v1/releases/r1"},
		{"device type", catalog.KindDeviceType, "demo-b", "/api/v1/device-types/demo-b"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := fleetdtest.Start(t)
			mustCreateDeviceType(t, svc, demoA())
			demoB := demoA()
			demoB["name"] = "demo-b"
			mustCreateDeviceType(t, svc, demoB)
			mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))

			var holds atomic.Bool
			holds.Store(true)
			var asked atomic.Int32
			svc.Server.Catalog().RegisterReferences(tc.kind, func(ctx context.Context, tx *sql.Tx, name string) ([]string, error) {
				asked.Add(1)
				if name == tc.of && holds.Load() {
					return []string{"fleets/f1"}, nil
				}
				return nil, nil
			})

			msg := mustBeInUse(t, svc, tc.path)
			if !strings.Contains(msg, "fleets/f1") {
				t.Errorf("message %q does not name fleets/f1", msg)
			}
			if asked.Load() == 0 {
				t.Error("the registered source was not asked")
			}

			holds.Store(false)
			mustDelete(t, svc, tc.path)
		})
	}
}
