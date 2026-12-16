package fleets_test

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
)

// The tests of this package start the real fleet service, which sets
// XDG_CONFIG_HOME, so they run one at a time.
func TestMain(m *testing.M) {
	// apikit logs every request as JSON on stderr; the tests read answers, not logs.
	logrus.SetOutput(io.Discard)
	m.Run()
}

// fleet is a fleet as the fleet service answers it.
type fleet struct {
	Name         string            `json:"name"`
	DeviceType   string            `json:"device_type"`
	Selector     map[string]string `json:"selector"`
	Release      *string           `json:"release"`
	UpdateMode   string            `json:"update_mode"`
	ConfigValues map[string]string `json:"config_values"`
	Change       int64             `json:"change"`
	CreatedAt    string            `json:"created_at"`
}

// mustCreateDeviceType creates the device type name with the admin token, and
// fails the test unless the fleet service answers 201.
func mustCreateDeviceType(t *testing.T, svc *fleetdtest.Service, name string) {
	t.Helper()
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/device-types", svc.AdminToken, map[string]any{
		"name":                name,
		"os_image_repository": "ghcr.io/ns/os",
		"architecture":        "aarch64",
	})
	if status != http.StatusCreated {
		t.Fatalf("create device type %s: status %d, want 201: %s", name, status, raw)
	}
}

// mustCreateRelease creates the release name of deviceType, without apps,
// with the admin token, and fails the test unless the fleet service answers
// 201.
func mustCreateRelease(t *testing.T, svc *fleetdtest.Service, name, deviceType string) {
	t.Helper()
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/releases", svc.AdminToken, map[string]any{
		"name":            name,
		"device_type":     deviceType,
		"os_image_digest": "sha256:" + strings.Repeat("a", 64),
		"apps":            []any{},
	})
	if status != http.StatusCreated {
		t.Fatalf("create release %s: status %d, want 201: %s", name, status, raw)
	}
}

// startWithCatalog starts the fleet service with the device types demo-a and
// demo-b, the releases r1 and r2 of demo-a and rb of demo-b.
func startWithCatalog(t *testing.T) *fleetdtest.Service {
	t.Helper()
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, "demo-a")
	mustCreateDeviceType(t, svc, "demo-b")
	mustCreateRelease(t, svc, "r1", "demo-a")
	mustCreateRelease(t, svc, "r2", "demo-a")
	mustCreateRelease(t, svc, "rb", "demo-b")
	return svc
}

// mustCreateFleet creates a fleet from body with the admin token, fails the
// test unless the fleet service answers 201, and returns the answer.
func mustCreateFleet(t *testing.T, svc *fleetdtest.Service, body any) fleet {
	t.Helper()
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/fleets", svc.AdminToken, body)
	if status != http.StatusCreated {
		t.Fatalf("create fleet: status %d, want 201: %s", status, raw)
	}
	var f fleet
	fleetdtest.Decode(t, raw, &f)
	return f
}

// showFleet returns the raw answer of GET /fleets/name, and fails the test
// unless the fleet service answers 200.
func showFleet(t *testing.T, svc *fleetdtest.Service, name string) []byte {
	t.Helper()
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/fleets/"+name, svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("show fleet %s: status %d, want 200: %s", name, status, raw)
	}
	return raw
}

// fleetCount returns how many fleets the fleet service's database holds.
func fleetCount(t *testing.T, svc *fleetdtest.Service) int {
	t.Helper()
	var n int
	if err := svc.Server.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM fleets`).Scan(&n); err != nil {
		t.Fatalf("count fleets: %v", err)
	}
	return n
}

func TestCreatedFleetTakesDefaultsAndIsShownTheSame(t *testing.T) {
	svc := startWithCatalog(t)
	before := time.Now().UTC().Add(-time.Second)

	status, raw := svc.Do(t, http.MethodPost, "/api/v1/fleets", svc.AdminToken, map[string]any{
		"name":        "f1",
		"device_type": "demo-a",
		"selector":    map[string]string{"region": "eu"},
		"release":     "r1",
	})
	if status != http.StatusCreated {
		t.Fatalf("create: status %d, want 201: %s", status, raw)
	}
	var created map[string]any
	fleetdtest.Decode(t, raw, &created)
	want := map[string]any{
		"name":          "f1",
		"device_type":   "demo-a",
		"selector":      map[string]any{"region": "eu"},
		"release":       "r1",
		"update_mode":   "automatic",
		"config_values": map[string]any{},
		"features":      []any{},
		"metrics":       map[string]any{"enabled": false, "interval_seconds": float64(10)},
	}
	for k, v := range want {
		if !reflect.DeepEqual(created[k], v) {
			t.Errorf("create answered %s = %#v, want %#v", k, created[k], v)
		}
	}
	if change, ok := created["change"].(float64); !ok || change < 1 || change != float64(int64(change)) {
		t.Errorf("create answered change = %#v, want a positive integer", created["change"])
	}
	if len(created) != 10 {
		t.Errorf("create answered %d fields, want 10: %s", len(created), raw)
	}
	createdAt, _ := created["created_at"].(string)
	at, err := time.Parse(time.RFC3339, createdAt)
	if err != nil || !strings.HasSuffix(createdAt, "Z") {
		t.Errorf("created_at %q is not an RFC 3339 time in UTC (%v)", createdAt, err)
	} else if at.Before(before) || at.After(time.Now().Add(time.Second)) {
		t.Errorf("created_at %s is not the time of the creation", createdAt)
	}

	var shown map[string]any
	fleetdtest.Decode(t, showFleet(t, svc, "f1"), &shown)
	if !reflect.DeepEqual(shown, created) {
		t.Errorf("show answered %v, want the created %v", shown, created)
	}

	// A fleet without a selector or a release has an empty selector and no
	// release; an update mode and config values given are kept.
	f2 := mustCreateFleet(t, svc, map[string]any{
		"name":          "f2",
		"device_type":   "demo-a",
		"update_mode":   "safe",
		"config_values": map[string]string{"server": "mqtt.example.invalid"},
	})
	if f2.Selector == nil || len(f2.Selector) != 0 || f2.Release != nil || f2.UpdateMode != "safe" ||
		!reflect.DeepEqual(f2.ConfigValues, map[string]string{"server": "mqtt.example.invalid"}) {
		t.Errorf("create answered %+v, want an empty selector, no release, safe and the config values", f2)
	}
}

// mustBeInvalidRequestNaming fails the test unless status and raw are a 400
// invalid-request whose message names field.
func mustBeInvalidRequestNaming(t *testing.T, status int, raw []byte, field string) {
	t.Helper()
	if status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", status, raw)
	}
	e := fleetdtest.DecodeError(t, raw)
	if e.Error.ErrorType != "invalid-request" {
		t.Errorf("error_type %q, want invalid-request", e.Error.ErrorType)
	}
	if !strings.Contains(e.Error.Message, field) {
		t.Errorf("message %q does not name %s", e.Error.Message, field)
	}
}

func TestInvalidFleetIsRefusedNamingTheFieldAndChangesNothing(t *testing.T) {
	svc := startWithCatalog(t)
	mustCreateFleet(t, svc, map[string]any{
		"name":          "f1",
		"device_type":   "demo-a",
		"selector":      map[string]string{"region": "eu"},
		"release":       "r1",
		"config_values": map[string]string{"server": "a"},
	})
	f1 := showFleet(t, svc, "f1")

	valid := func() map[string]any { return map[string]any{"name": "f2", "device_type": "demo-a"} }
	without := func(field string) map[string]any {
		b := valid()
		delete(b, field)
		return b
	}
	with := func(field string, value any) map[string]any {
		b := valid()
		b[field] = value
		return b
	}
	long := strings.Repeat("k", 64)

	creates := []struct {
		name  string
		body  any
		field string
	}{
		{"not JSON", []byte(`{"name": "f2",`), "body"},
		{"not an object", []byte(`["f2"]`), "body"},
		{"no name", without("name"), "name"},
		{"no device type", without("device_type"), "device_type"},
		{"name with capitals and a space", with("name", "Fleet A"), "name"},
		{"name of 64 characters", with("name", strings.Repeat("n", 64)), "name"},
		{"name starting with a dot", with("name", ".f2"), "name"},
		{"name that is not a string", with("name", 7), "name"},
		{"update mode fast", with("update_mode", "fast"), "update_mode"},
		{"selector with an empty key", with("selector", map[string]any{"": "eu"}), "selector"},
		{"selector with an empty value", with("selector", map[string]any{"region": ""}), "selector"},
		{"selector key of 64 characters", with("selector", map[string]any{long: "eu"}), "selector"},
		{"selector value of 64 characters", with("selector", map[string]any{"region": long}), "selector"},
		{"selector value that is a number", with("selector", map[string]any{"region": 7}), "selector"},
		{"selector that is a list", with("selector", []any{"region=eu"}), "selector"},
		{"config value with an empty key", with("config_values", map[string]any{"": "a"}), "config_values"},
		{"config value that is empty", with("config_values", map[string]any{"server": ""}), "config_values"},
		{"config key of 64 characters", with("config_values", map[string]any{long: "a"}), "config_values"},
		{"config value of 64 characters", with("config_values", map[string]any{"server": long}), "config_values"},
		{"unknown extra field", with("colour", "blue"), "colour"},
	}
	for _, tc := range creates {
		t.Run("create/"+tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodPost, "/api/v1/fleets", svc.AdminToken, tc.body)
			mustBeInvalidRequestNaming(t, status, raw, tc.field)
			if n := fleetCount(t, svc); n != 1 {
				t.Errorf("%d fleets after the refusal, want 1", n)
			}
		})
	}

	changes := []struct {
		name  string
		body  any
		field string
	}{
		{"not JSON", []byte(`{"release": "r2",`), "body"},
		{"not an object", []byte(`"r2"`), "body"},
		{"no part to change", map[string]any{}, "release"},
		{"update mode fast", map[string]any{"update_mode": "fast"}, "update_mode"},
		{"update mode null", map[string]any{"update_mode": nil}, "update_mode"},
		{"selector with an empty key", map[string]any{"selector": map[string]any{"": "eu"}}, "selector"},
		{"selector value of 64 characters", map[string]any{"selector": map[string]any{"region": long}}, "selector"},
		{"selector null", map[string]any{"selector": nil}, "selector"},
		{"config value that is empty", map[string]any{"config_values": map[string]any{"server": ""}}, "config_values"},
		{"config key of 64 characters", map[string]any{"config_values": map[string]any{long: "a"}}, "config_values"},
		{"a valid part with an invalid one", map[string]any{"release": "r2", "update_mode": "fast"}, "update_mode"},
		{"unknown extra field", map[string]any{"colour": "blue"}, "colour"},
	}
	for _, tc := range changes {
		t.Run("change/"+tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodPatch, "/api/v1/fleets/f1", svc.AdminToken, tc.body)
			mustBeInvalidRequestNaming(t, status, raw, tc.field)
			if after := showFleet(t, svc, "f1"); string(after) != string(f1) {
				t.Errorf("fleet after the refusal is %s, want it as it was: %s", after, f1)
			}
		})
	}
}

func TestAMetricsSettingRefusedForALongValueShowsTheValueCutBetweenWholeCharacters(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, "demo-a")
	mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a"})

	// Each é is two bytes, and the opening quote puts a cut after an even
	// number of bytes in the middle of one.
	long := `"` + strings.Repeat("é", 40) + `"`
	for _, tt := range []struct{ field, body string }{
		{"enabled", `{"enabled": ` + long + `}`},
		{"interval_seconds", `{"enabled": true, "interval_seconds": ` + long + `}`},
	} {
		status, raw := svc.Do(t, http.MethodPut, "/api/v1/fleets/f1/metrics", svc.AdminToken, []byte(tt.body))
		mustBeInvalidRequestNaming(t, status, raw, tt.field)
		message := fleetdtest.DecodeError(t, raw).Error.Message
		if !utf8.ValidString(message) || strings.ContainsRune(message, utf8.RuneError) {
			t.Errorf("the refusal of a long %s is %q, want it valid UTF-8 without a replacement character", tt.field, message)
		}
		if !strings.Contains(message, `"`+strings.Repeat("é", 19)+"…") {
			t.Errorf("the refusal of a long %s is %q, want the value cut after its 19th é", tt.field, message)
		}
	}
}

func TestFleetNamingATakenNameOrAMissingOrMismatchedReferenceIsRefused(t *testing.T) {
	svc := startWithCatalog(t)
	mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "release": "r1"})
	f1 := showFleet(t, svc, "f1")

	tests := []struct {
		name      string
		method    string
		path      string
		body      map[string]any
		status    int
		errorType string
		mentions  string
	}{
		{"create with a taken name", http.MethodPost, "/api/v1/fleets",
			map[string]any{"name": "f1", "device_type": "demo-b"}, http.StatusConflict, "already-exists", "f1"},
		{"create of an unknown device type", http.MethodPost, "/api/v1/fleets",
			map[string]any{"name": "f2", "device_type": "nope"}, http.StatusNotFound, "unknown-device-type", "nope"},
		{"create with an unknown release", http.MethodPost, "/api/v1/fleets",
			map[string]any{"name": "f2", "device_type": "demo-a", "release": "nope"}, http.StatusNotFound, "unknown-release", "nope"},
		{"create with a release of another type", http.MethodPost, "/api/v1/fleets",
			map[string]any{"name": "f2", "device_type": "demo-a", "release": "rb"}, http.StatusConflict, "type-mismatch", "rb"},
		{"change to an unknown release", http.MethodPatch, "/api/v1/fleets/f1",
			map[string]any{"release": "nope"}, http.StatusNotFound, "unknown-release", "nope"},
		{"change to a release of another type", http.MethodPatch, "/api/v1/fleets/f1",
			map[string]any{"release": "rb", "update_mode": "safe"}, http.StatusConflict, "type-mismatch", "rb"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, tc.method, tc.path, svc.AdminToken, tc.body)
			if status != tc.status {
				t.Fatalf("status %d, want %d: %s", status, tc.status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != tc.errorType || !strings.Contains(e.Error.Message, tc.mentions) {
				t.Errorf("error %+v, want %s naming %s", e.Error, tc.errorType, tc.mentions)
			}
			if n := fleetCount(t, svc); n != 1 {
				t.Errorf("%d fleets after the refusal, want 1", n)
			}
			if after := showFleet(t, svc, "f1"); string(after) != string(f1) {
				t.Errorf("fleet after the refusal is %s, want it as it was: %s", after, f1)
			}
		})
	}
}

func TestUnknownFleetIsRefusedNamingIt(t *testing.T) {
	svc := startWithCatalog(t)
	for _, tc := range []struct {
		method string
		body   any
	}{
		{http.MethodGet, nil},
		{http.MethodPatch, map[string]any{"update_mode": "safe"}},
		{http.MethodDelete, nil},
	} {
		t.Run(tc.method, func(t *testing.T) {
			status, raw := svc.Do(t, tc.method, "/api/v1/fleets/nope", svc.AdminToken, tc.body)
			if status != http.StatusNotFound {
				t.Fatalf("status %d, want 404: %s", status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "unknown-fleet" || !strings.Contains(e.Error.Message, `"nope"`) {
				t.Errorf("error %+v, want unknown-fleet naming \"nope\"", e.Error)
			}
		})
	}
}

func TestFleetChangeReplacesOnlyTheGivenPartsUnderANewChangeNumber(t *testing.T) {
	svc := startWithCatalog(t)
	created := mustCreateFleet(t, svc, map[string]any{
		"name":          "f1",
		"device_type":   "demo-a",
		"selector":      map[string]string{"region": "eu", "line": "a"},
		"release":       "r1",
		"update_mode":   "safe",
		"config_values": map[string]string{"server": "a", "port": "1883"},
	})

	patch := func(body any) fleet {
		t.Helper()
		status, raw := svc.Do(t, http.MethodPatch, "/api/v1/fleets/f1", svc.AdminToken, body)
		if status != http.StatusOK {
			t.Fatalf("change %v: status %d, want 200: %s", body, status, raw)
		}
		var changed fleet
		fleetdtest.Decode(t, raw, &changed)
		var shown fleet
		fleetdtest.Decode(t, showFleet(t, svc, "f1"), &shown)
		if !reflect.DeepEqual(shown, changed) {
			t.Errorf("show answered %+v, want the changed %+v", shown, changed)
		}
		return changed
	}

	f := patch(map[string]any{"release": "r2"})
	if f.Release == nil || *f.Release != "r2" {
		t.Errorf("release %v, want r2", f.Release)
	}
	if !reflect.DeepEqual(f.Selector, created.Selector) || f.UpdateMode != "safe" ||
		!reflect.DeepEqual(f.ConfigValues, created.ConfigValues) {
		t.Errorf("after changing the release the fleet is %+v, want the other parts of %+v", f, created)
	}
	if f.Change <= created.Change {
		t.Errorf("change %d, want more than the creation's %d", f.Change, created.Change)
	}
	if f.Name != "f1" || f.DeviceType != "demo-a" || f.CreatedAt != created.CreatedAt {
		t.Errorf("name, device type or creation time changed: %+v", f)
	}
	last := f.Change

	f = patch(map[string]any{"selector": map[string]string{}})
	if f.Selector == nil || len(f.Selector) != 0 || f.Release == nil || *f.Release != "r2" {
		t.Errorf("after clearing the selector the fleet is %+v, want an empty selector and release r2", f)
	}
	if f.Change <= last {
		t.Errorf("change %d, want more than the last %d", f.Change, last)
	}
	last = f.Change

	f = patch(map[string]any{"config_values": map[string]string{"server": "b"}, "update_mode": "automatic"})
	if !reflect.DeepEqual(f.ConfigValues, map[string]string{"server": "b"}) || f.UpdateMode != "automatic" {
		t.Errorf("after replacing the config values and the update mode the fleet is %+v", f)
	}
	if f.Change <= last {
		t.Errorf("change %d, want more than the last %d", f.Change, last)
	}

	f = patch(map[string]any{"release": nil})
	if f.Release != nil || f.UpdateMode != "automatic" {
		t.Errorf("after clearing the release the fleet is %+v, want no release", f)
	}

	before := showFleet(t, svc, "f1")
	for _, body := range []map[string]any{
		{"device_type": "demo-b"},
		{"name": "f2"},
		{"name": "f2", "update_mode": "safe"},
	} {
		status, raw := svc.Do(t, http.MethodPatch, "/api/v1/fleets/f1", svc.AdminToken, body)
		if status != http.StatusBadRequest {
			t.Fatalf("change %v: status %d, want 400: %s", body, status, raw)
		}
		e := fleetdtest.DecodeError(t, raw)
		if e.Error.ErrorType != "invalid-request" {
			t.Errorf("change %v: error_type %q, want invalid-request", body, e.Error.ErrorType)
		}
	}
	if after := showFleet(t, svc, "f1"); string(after) != string(before) {
		t.Errorf("fleet after the refused changes is %s, want %s", after, before)
	}
}

func TestDeletedFleetIsGoneAndItsNameFreeAgain(t *testing.T) {
	svc := startWithCatalog(t)
	setDefaultRelease(t, svc, "demo-a", "r2")
	mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "release": "r1"})
	members := []string{didOf(1), didOf(2)}
	for _, did := range members {
		mustAddDevice(t, svc, did, "demo-a", nil)
		waitForDevice(t, svc, did, "a member of f1 on r1", func(d fleets.Device) bool {
			return fleetOf(d) == "f1" && releaseOf(d) == "r1"
		})
	}

	status, raw := svc.Do(t, http.MethodDelete, "/api/v1/fleets/f1", svc.AdminToken, nil)
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("delete: status %d with %q, want 204 and no body", status, raw)
	}
	status, raw = svc.Do(t, http.MethodGet, "/api/v1/fleets/f1", svc.AdminToken, nil)
	if status != http.StatusNotFound {
		t.Fatalf("show after the delete: status %d, want 404: %s", status, raw)
	}
	if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != "unknown-fleet" {
		t.Errorf("show after the delete: error_type %q, want unknown-fleet", e.Error.ErrorType)
	}
	if n := fleetCount(t, svc); n != 0 {
		t.Errorf("%d fleets after the delete, want 0", n)
	}

	// Its members remain, in no fleet, on their type's default release.
	for _, did := range members {
		waitForDevice(t, svc, did, "in no fleet on the default release r2", func(d fleets.Device) bool {
			return d.Fleet == nil && releaseOf(d) == "r2"
		})
	}

	again := mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-b"})
	if again.DeviceType != "demo-b" || again.Release != nil {
		t.Errorf("created again as %+v, want a new fleet of demo-b without a release", again)
	}
}

func TestChangeNumbersKeepGrowingAcrossARestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleetd.db")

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
		s, err := fleets.NewStore(db, cat, nil)
		if err != nil {
			t.Fatalf("fleets.NewStore: %v", err)
		}
		return db, cat, s
	}

	db, cat, s := open()
	if _, err := cat.CreateDeviceType(ctx, catalog.DeviceType{Name: "demo-a", OSImageRepository: "ghcr.io/ns/os", Architecture: "aarch64"}); err != nil {
		t.Fatalf("create device type: %v", err)
	}
	first, err := s.CreateFleet(ctx, fleets.Fleet{Name: "f1", DeviceType: "demo-a"})
	if err != nil {
		t.Fatalf("create f1: %v", err)
	}
	second, err := s.CreateFleet(ctx, fleets.Fleet{Name: "f2", DeviceType: "demo-a"})
	if err != nil {
		t.Fatalf("create f2: %v", err)
	}
	if first.Change < 1 || second.Change <= first.Change {
		t.Errorf("change numbers %d then %d, want positive and growing", first.Change, second.Change)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	db, _, s = open()
	defer db.Close()
	third, err := s.CreateFleet(ctx, fleets.Fleet{Name: "f3", DeviceType: "demo-a"})
	if err != nil {
		t.Fatalf("create f3 after the restart: %v", err)
	}
	if third.Change <= second.Change {
		t.Errorf("change number %d after the restart, want more than %d", third.Change, second.Change)
	}
}

func TestFleetsAndDevicesStoredBeforeMetricsReadAsOffAtTenWithoutAnOverrideAndKeepTheirChange(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleetd.db")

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
		s, err := fleets.NewStore(db, cat, nil)
		if err != nil {
			t.Fatalf("fleets.NewStore: %v", err)
		}
		return db, cat, s
	}

	db, cat, s := open()
	if _, err := cat.CreateDeviceType(ctx, catalog.DeviceType{Name: "demo-a", OSImageRepository: "ghcr.io/ns/os", Architecture: "aarch64"}); err != nil {
		t.Fatalf("create device type: %v", err)
	}
	if _, err := s.CreateFleet(ctx, fleets.Fleet{Name: "all", DeviceType: "demo-a"}); err != nil {
		t.Fatalf("create the fleet: %v", err)
	}
	added, err := s.AddDevice(ctx, fleets.Device{DID: didOf(1), DeviceType: "demo-a"})
	if err != nil {
		t.Fatalf("add device: %v", err)
	}
	// The tables and the desired state as they were before a metrics setting
	// had a place in them.
	for _, stmt := range []string{
		`ALTER TABLE fleets DROP COLUMN metrics_enabled`,
		`ALTER TABLE fleets DROP COLUMN metrics_interval`,
		`ALTER TABLE devices DROP COLUMN metrics_enabled`,
		`ALTER TABLE devices DROP COLUMN metrics_interval`,
		`UPDATE devices SET desired = json_remove(desired, '$.metrics')`,
	} {
		if _, err := db.SqlDB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	db, _, s = open()
	defer db.Close()
	off := fleets.Metrics{Enabled: false, IntervalSeconds: 10}
	f, err := s.Fleet(ctx, "all")
	if err != nil || f.Metrics != off {
		t.Errorf("the fleet of the older table has the metrics %+v (%v), want %+v", f.Metrics, err, off)
	}
	d, err := s.Device(ctx, didOf(1))
	if err != nil {
		t.Fatalf("read the device: %v", err)
	}
	if d.MetricsOverride != nil || d.Desired.Metrics != off {
		t.Errorf("the device of the older table has the metrics override %+v and the desired metrics %+v, want none and %+v", d.MetricsOverride, d.Desired.Metrics, off)
	}
	// The start found nothing to work in: the device keeps its change
	// numbers.
	if d.Fleet == nil || *d.Fleet != "all" || d.Change != added.Change || d.Desired.Change != added.Desired.Change {
		t.Errorf("after the start the device is in %v with the change %d and the desired change %d, want in all with %d and %d as added",
			d.Fleet, d.Change, d.Desired.Change, added.Change, added.Desired.Change)
	}
}

func TestADeviceKeepsItsDesiredStateWhenAChangeNamesAnOSImageOfARegistryWithAPortBehindAFront(t *testing.T) {
	svc := fleetdtest.StartWith(t, fleetdtest.Config{RegistryPublicURL: front.PublicURL, RegistryCredentialURL: front.CredentialURL})
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/device-types", svc.AdminToken, map[string]any{
		"name": "ported", "os_image_repository": "registry.example:5000/os", "architecture": "aarch64",
	})
	if status != http.StatusCreated {
		t.Fatalf("create the device type: status %d: %s", status, raw)
	}
	mustCreateDeviceType(t, svc, "demo-a")
	mustCreateRelease(t, svc, "rp", "ported")
	mustCreateRelease(t, svc, "r1", "demo-a")
	before := mustAddDevice(t, svc, didOf(1), "ported", nil)
	mustAddDevice(t, svc, didOf(2), "demo-a", nil)

	mustCreateFleet(t, svc, map[string]any{"name": "ported", "device_type": "ported", "release": "rp"})
	mustCreateFleet(t, svc, map[string]any{"name": "plain", "device_type": "demo-a", "release": "r1"})

	d := waitForDevice(t, svc, didOf(1), "shown with the condition upstream-port", func(d fleets.Device) bool {
		return len(conditionsOf(d, fleets.ConditionUpstreamPort)) > 0
	})
	if message := conditionsOf(d, fleets.ConditionUpstreamPort)[0].Message; !strings.Contains(message, "registry.example:5000/os@sha256:") {
		t.Errorf("the condition's message %q does not name the image", message)
	}
	if releaseOf(d) != "" || d.Desired.Change != before.Desired.Change {
		t.Errorf("the desired state is %+v, want the one from before the change, %+v", d.Desired, before.Desired)
	}
	// A device the change gives no such image takes it.
	waitForDevice(t, svc, didOf(2), "on r1", func(d fleets.Device) bool { return releaseOf(d) == "r1" })
}

func TestAStartWithOtherRegistrySettingsGivesEveryDeviceOneNewChangeNumber(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleetd.db")
	// open opens the store on the database with the settings, tells it to
	// apply them, and returns the two devices and the DIDs the desired-change
	// hook named.
	open := func(what string, settings fleets.Registry, held bool) ([]fleets.Device, []string) {
		t.Helper()
		db, err := apikit.OpenDatabase(path)
		if err != nil {
			t.Fatalf("%s: open database: %v", what, err)
		}
		defer db.Close()
		cat, err := catalog.NewStore(db, nil)
		if err != nil {
			t.Fatalf("%s: catalog.NewStore: %v", what, err)
		}
		if _, err := cat.DeviceType(ctx, "demo-a"); err != nil {
			if _, err := cat.CreateDeviceType(ctx, catalog.DeviceType{Name: "demo-a", OSImageRepository: "ghcr.io/ns/os", Architecture: "aarch64"}); err != nil {
				t.Fatalf("create device type: %v", err)
			}
		}
		s, err := fleets.NewStore(db, cat, nil, fleets.WithRegistry(settings))
		if err != nil {
			t.Fatalf("%s: fleets.NewStore: %v", what, err)
		}
		for n := 1; n <= 2; n++ {
			if _, err := s.Device(ctx, didOf(n)); err != nil {
				if _, err := s.AddDevice(ctx, fleets.Device{DID: didOf(n), DeviceType: "demo-a"}); err != nil {
					t.Fatalf("add device: %v", err)
				}
			}
		}
		var named []string
		s.OnDesiredChange(func(dids []string) { named = append(named, dids...) })
		if held {
			s.HoldWorkingOut()
		}
		changed, err := s.ApplyRegistry(ctx)
		if err != nil {
			t.Fatalf("%s: ApplyRegistry: %v", what, err)
		}
		if changed != (len(named) > 0) {
			t.Errorf("%s: ApplyRegistry says changed = %v and the hook named %v", what, changed, named)
		}
		var devices []fleets.Device
		for n := 1; n <= 2; n++ {
			d, err := s.Device(ctx, didOf(n))
			if err != nil {
				t.Fatalf("%s: read the device: %v", what, err)
			}
			devices = append(devices, d)
		}
		return devices, named
	}
	// expectNew fails the test unless both devices are under one change
	// number greater than last, and returns it.
	expectNew := func(what string, devices []fleets.Device, named []string, last int64) int64 {
		t.Helper()
		if devices[0].Desired.Change != devices[1].Desired.Change || devices[0].Desired.Change <= last {
			t.Fatalf("%s: the devices are under the changes %d and %d, want one new number greater than %d", what, devices[0].Desired.Change, devices[1].Desired.Change, last)
		}
		if !reflect.DeepEqual(named, []string{didOf(1), didOf(2)}) {
			t.Errorf("%s: the hook named %v, want both devices", what, named)
		}
		return devices[0].Desired.Change
	}

	first, named := open("a first start without settings", fleets.Registry{}, false)
	if len(named) != 0 {
		t.Errorf("a database that remembers no settings, started without any, named %v", named)
	}
	last := max(first[0].Desired.Change, first[1].Desired.Change)

	devices, named := open("a start with settings", front, false)
	last = expectNew("a start with settings", devices, named, last)

	devices, named = open("a second start with the same settings", front, false)
	if len(named) != 0 || devices[0].Desired.Change != last || devices[1].Desired.Change != last {
		t.Errorf("a second start with the same settings named %v and left the changes %d and %d, want nothing and %d", named, devices[0].Desired.Change, devices[1].Desired.Change, last)
	}

	// Also while working out is held.
	devices, named = open("a start with another credential address", fleets.Registry{PublicURL: front.PublicURL, CredentialURL: "https://other.example.com"}, true)
	last = expectNew("a start with another credential address", devices, named, last)

	devices, named = open("a start without settings again", fleets.Registry{}, false)
	expectNew("a start without settings again", devices, named, last)
}
