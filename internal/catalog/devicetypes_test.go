package catalog_test

import (
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// The tests of this package start the real fleet service, which sets
// XDG_CONFIG_HOME, so they run one at a time.
func TestMain(m *testing.M) {
	// apikit logs every request as JSON on stderr; the tests read answers, not logs.
	logrus.SetOutput(io.Discard)
	m.Run()
}

// deviceType is a device type as the fleet service answers it.
type deviceType struct {
	Name              string  `json:"name"`
	OSImageRepository string  `json:"os_image_repository"`
	Architecture      string  `json:"architecture"`
	DefaultRelease    *string `json:"default_release"`
	CreatedAt         string  `json:"created_at"`
}

// demoA is the body of a valid device type.
func demoA() map[string]any {
	return map[string]any{
		"name":                "demo-a",
		"os_image_repository": "ghcr.io/ns/os",
		"architecture":        "aarch64",
	}
}

// mustCreateDeviceType creates a device type from body with the admin token,
// and fails the test unless the fleet service answers 201.
func mustCreateDeviceType(t *testing.T, svc *fleetdtest.Service, body any) deviceType {
	t.Helper()
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/device-types", svc.AdminToken, body)
	if status != http.StatusCreated {
		t.Fatalf("create device type: status %d, want 201: %s", status, raw)
	}
	var dt deviceType
	fleetdtest.Decode(t, raw, &dt)
	return dt
}

// deviceTypeCount returns how many device types the fleet service's database
// holds.
func deviceTypeCount(t *testing.T, svc *fleetdtest.Service) int {
	t.Helper()
	var n int
	if err := svc.Server.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM device_types`).Scan(&n); err != nil {
		t.Fatalf("count device types: %v", err)
	}
	return n
}

func TestCreatedDeviceTypeIsAnsweredAndShownTheSame(t *testing.T) {
	svc := fleetdtest.Start(t)
	before := time.Now().UTC().Add(-time.Second)

	status, raw := svc.Do(t, http.MethodPost, "/api/v1/device-types", svc.AdminToken, demoA())
	if status != http.StatusCreated {
		t.Fatalf("create: status %d, want 201: %s", status, raw)
	}
	var created map[string]any
	fleetdtest.Decode(t, raw, &created)
	want := map[string]any{"name": "demo-a", "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64"}
	for k, v := range want {
		if created[k] != v {
			t.Errorf("create answered %s = %v, want %v", k, created[k], v)
		}
	}
	if dr, ok := created["default_release"]; !ok || dr != nil {
		t.Errorf("create answered default_release = %v (present %v), want null", dr, ok)
	}
	if len(created) != 5 {
		t.Errorf("create answered %d fields, want 5: %s", len(created), raw)
	}
	createdAt, _ := created["created_at"].(string)
	at, err := time.Parse(time.RFC3339, createdAt)
	if err != nil || !strings.HasSuffix(createdAt, "Z") {
		t.Errorf("created_at %q is not an RFC 3339 time in UTC (%v)", createdAt, err)
	} else if at.Before(before) || at.After(time.Now().Add(time.Second)) {
		t.Errorf("created_at %s is not the time of the creation", createdAt)
	}

	status, raw = svc.Do(t, http.MethodGet, "/api/v1/device-types/demo-a", svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("show: status %d, want 200: %s", status, raw)
	}
	var shown map[string]any
	fleetdtest.Decode(t, raw, &shown)
	if !reflect.DeepEqual(shown, created) {
		t.Errorf("show answered %v, want the created %v", shown, created)
	}
}

func TestDeviceTypeNamesAndArchitecturesWithinTheRulesAreAccepted(t *testing.T) {
	svc := fleetdtest.Start(t)
	for _, body := range []map[string]any{
		{"name": "a", "os_image_repository": "ghcr.io/ns/os", "architecture": "x86_64"},
		{"name": "0.x_y-z", "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64"},
		{"name": strings.Repeat("n", 63), "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64"},
	} {
		dt := mustCreateDeviceType(t, svc, body)
		if dt.Name != body["name"] || dt.Architecture != body["architecture"] {
			t.Errorf("created %+v, want %v", dt, body)
		}
	}
}

func TestInvalidDeviceTypeIsRefusedNamingTheFieldAndCreatesNothing(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())

	without := func(field string) map[string]any {
		b := demoA()
		b["name"] = "demo-b"
		delete(b, field)
		return b
	}
	with := func(field string, value any) map[string]any {
		b := demoA()
		b["name"] = "demo-b"
		b[field] = value
		return b
	}
	tests := []struct {
		name  string
		body  any
		field string
	}{
		{"not JSON", []byte(`{"name": "demo-b",`), "body"},
		{"not an object", []byte(`["demo-b"]`), "body"},
		{"no name", without("name"), "name"},
		{"name with capitals and a space", with("name", "Demo A"), "name"},
		{"name of 64 characters", with("name", strings.Repeat("n", 64)), "name"},
		{"name starting with a dot", with("name", ".demo"), "name"},
		{"name that is not a string", with("name", 7), "name"},
		{"no architecture", without("architecture"), "architecture"},
		{"architecture arm", with("architecture", "arm"), "architecture"},
		{"no repository", without("os_image_repository"), "os_image_repository"},
		{"empty repository", with("os_image_repository", ""), "os_image_repository"},
		{"unknown extra field", with("colour", "blue"), "colour"},
		{"default release on create", with("default_release", "r1"), "default_release"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodPost, "/api/v1/device-types", svc.AdminToken, tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "invalid-request" {
				t.Errorf("error_type %q, want invalid-request", e.Error.ErrorType)
			}
			if !strings.Contains(e.Error.Message, tc.field) {
				t.Errorf("message %q does not name %s", e.Error.Message, tc.field)
			}
			if n := deviceTypeCount(t, svc); n != 1 {
				t.Errorf("%d device types after the refusal, want 1", n)
			}
		})
	}
}

func TestDuplicateDeviceTypeIsRefusedAndTheExistingOneKept(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())

	again := demoA()
	again["os_image_repository"] = "ghcr.io/other/os"
	again["architecture"] = "x86_64"
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/device-types", svc.AdminToken, again)
	if status != http.StatusConflict {
		t.Fatalf("second create: status %d, want 409: %s", status, raw)
	}
	if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != "already-exists" || !strings.Contains(e.Error.Message, "demo-a") {
		t.Errorf("error %+v, want already-exists naming demo-a", e.Error)
	}

	status, raw = svc.Do(t, http.MethodGet, "/api/v1/device-types/demo-a", svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("show: status %d, want 200: %s", status, raw)
	}
	var dt deviceType
	fleetdtest.Decode(t, raw, &dt)
	if dt.OSImageRepository != "ghcr.io/ns/os" || dt.Architecture != "aarch64" {
		t.Errorf("show answered %+v, want the first repository and architecture", dt)
	}
}

func TestUnknownDeviceTypeIsRefusedNamingIt(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))

	tests := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"show", http.MethodGet, "/api/v1/device-types/nope", nil},
		{"change", http.MethodPatch, "/api/v1/device-types/nope", map[string]any{"default_release": "r1"}},
		{"delete", http.MethodDelete, "/api/v1/device-types/nope", nil},
		{"named by a release", http.MethodPost, "/api/v1/releases", releaseOf("r2", "nope")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, tc.method, tc.path, svc.AdminToken, tc.body)
			if status != http.StatusNotFound {
				t.Fatalf("status %d, want 404: %s", status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "unknown-device-type" {
				t.Errorf("error_type %q, want unknown-device-type", e.Error.ErrorType)
			}
			if !strings.Contains(e.Error.Message, "nope") {
				t.Errorf("message %q does not name nope", e.Error.Message)
			}
			if n := deviceTypeCount(t, svc); n != 1 {
				t.Errorf("%d device types after the refusal, want 1", n)
			}
		})
	}
}

func TestDeletedDeviceTypeIsGoneAndItsNameFree(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())

	status, raw := svc.Do(t, http.MethodDelete, "/api/v1/device-types/demo-a", svc.AdminToken, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete: status %d, want 204: %s", status, raw)
	}
	if len(raw) != 0 {
		t.Errorf("delete answered a body %q, want none", raw)
	}

	status, raw = svc.Do(t, http.MethodGet, "/api/v1/device-types/demo-a", svc.AdminToken, nil)
	if status != http.StatusNotFound {
		t.Fatalf("show after delete: status %d, want 404: %s", status, raw)
	}
	if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != "unknown-device-type" {
		t.Errorf("show after delete: error_type %q, want unknown-device-type", e.Error.ErrorType)
	}

	mustCreateDeviceType(t, svc, demoA())
}

// showDeviceType answers GET /device-types/name with the admin token, and
// fails the test unless it is 200.
func showDeviceType(t *testing.T, svc *fleetdtest.Service, name string) deviceType {
	t.Helper()
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/device-types/"+name, svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("show device type %s: status %d, want 200: %s", name, status, raw)
	}
	var dt deviceType
	fleetdtest.Decode(t, raw, &dt)
	return dt
}

// setDefaultRelease sends PATCH /device-types/name with body and the admin
// token, and returns the status and the answer.
func setDefaultRelease(t *testing.T, svc *fleetdtest.Service, name string, body any) (int, []byte) {
	t.Helper()
	return svc.Do(t, http.MethodPatch, "/api/v1/device-types/"+name, svc.AdminToken, body)
}

func TestDefaultReleaseIsSetAndCleared(t *testing.T) {
	svc := fleetdtest.Start(t)
	created := mustCreateDeviceType(t, svc, demoA())
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))

	status, raw := setDefaultRelease(t, svc, "demo-a", map[string]any{"default_release": "r1"})
	if status != http.StatusOK {
		t.Fatalf("set: status %d, want 200: %s", status, raw)
	}
	var answered deviceType
	fleetdtest.Decode(t, raw, &answered)
	if answered.DefaultRelease == nil || *answered.DefaultRelease != "r1" {
		t.Errorf("set answered default_release %v, want r1", answered.DefaultRelease)
	}
	shown := showDeviceType(t, svc, "demo-a")
	if shown.DefaultRelease == nil || *shown.DefaultRelease != "r1" {
		t.Errorf("show after set: default_release %v, want r1", shown.DefaultRelease)
	}
	r1 := "r1"
	want := created
	want.DefaultRelease = &r1
	if !reflect.DeepEqual(shown, want) || !reflect.DeepEqual(answered, want) {
		t.Errorf("set answered %+v and show %+v, want %+v", answered, shown, want)
	}

	status, raw = setDefaultRelease(t, svc, "demo-a", map[string]any{"default_release": nil})
	if status != http.StatusOK {
		t.Fatalf("clear: status %d, want 200: %s", status, raw)
	}
	var cleared map[string]any
	fleetdtest.Decode(t, raw, &cleared)
	if dr, ok := cleared["default_release"]; !ok || dr != nil {
		t.Errorf("clear answered default_release = %v (present %v), want null", dr, ok)
	}
	if shown := showDeviceType(t, svc, "demo-a"); !reflect.DeepEqual(shown, created) {
		t.Errorf("show after clear: %+v, want %+v", shown, created)
	}
}

func TestRefusedDefaultReleaseLeavesTheDeviceTypeAsItIs(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	demoB := demoA()
	demoB["name"] = "demo-b"
	mustCreateDeviceType(t, svc, demoB)
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))
	mustCreateRelease(t, svc, releaseOf("rb", "demo-b"))
	if status, raw := setDefaultRelease(t, svc, "demo-a", map[string]any{"default_release": "r1"}); status != http.StatusOK {
		t.Fatalf("set r1: status %d, want 200: %s", status, raw)
	}
	before := showDeviceType(t, svc, "demo-a")

	tests := []struct {
		name      string
		body      any
		status    int
		errorType string
		names     string
	}{
		{"a release no release has", map[string]any{"default_release": "nope"}, http.StatusNotFound, "unknown-release", "nope"},
		{"a release of another device type", map[string]any{"default_release": "rb"}, http.StatusConflict, "type-mismatch", "rb"},
		{"another field", map[string]any{"architecture": "x86_64"}, http.StatusBadRequest, "invalid-request", "architecture"},
		{"another field beside the default", map[string]any{"default_release": nil, "os_image_repository": "ghcr.io/x/os"}, http.StatusBadRequest, "invalid-request", "os_image_repository"},
		{"no field", map[string]any{}, http.StatusBadRequest, "invalid-request", "default_release"},
		{"a default that is not a name", map[string]any{"default_release": 7}, http.StatusBadRequest, "invalid-request", "default_release"},
		{"not JSON", []byte(`{"default_release":`), http.StatusBadRequest, "invalid-request", "body"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := setDefaultRelease(t, svc, "demo-a", tc.body)
			if status != tc.status {
				t.Fatalf("status %d, want %d: %s", status, tc.status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != tc.errorType {
				t.Errorf("error_type %q, want %s", e.Error.ErrorType, tc.errorType)
			}
			if !strings.Contains(e.Error.Message, tc.names) {
				t.Errorf("message %q does not name %s", e.Error.Message, tc.names)
			}
			if after := showDeviceType(t, svc, "demo-a"); !reflect.DeepEqual(after, before) {
				t.Errorf("show after the refusal: %+v, want %+v", after, before)
			}
		})
	}
}
