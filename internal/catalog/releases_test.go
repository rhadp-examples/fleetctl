package catalog_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// release is a release as the fleet service answers it.
type release struct {
	Name          string `json:"name"`
	DeviceType    string `json:"device_type"`
	OSImageDigest string `json:"os_image_digest"`
	Apps          []struct {
		Name string `json:"name"`
	} `json:"apps"`
	CreatedAt string `json:"created_at"`
}

// digest returns a sha256 digest whose 64 hexadecimal characters are all c.
func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// releaseOf is the body of a valid release name of deviceType, with one app of
// each class: a platform-bound one without an image, an independent and a
// feature-on-demand one pinned by digest, the last with two config files and
// a minimum OS version.
func releaseOf(name, deviceType string) map[string]any {
	return map[string]any{
		"name":            name,
		"device_type":     deviceType,
		"os_image_digest": digest("a"),
		"apps": []any{
			map[string]any{
				"name":       "base",
				"class":      "platform-bound",
				"activation": "none",
			},
			map[string]any{
				"name":       "ticker",
				"class":      "independent",
				"image":      "ghcr.io/ns/ticker@" + digest("b"),
				"activation": "restart",
			},
			map[string]any{
				"name":  "radio",
				"class": "feature-on-demand",
				"image": "ghcr.io/ns/radio:2.1@" + digest("c"),
				"config_files": []any{
					map[string]any{"path": "/etc/radio/radio.conf", "content": "band=fm\n"},
					map[string]any{"path": "/etc/radio/stations.json", "content": "[]"},
				},
				"activation":     "reload",
				"min_os_version": "9.6",
			},
		},
	}
}

// mustCreateRelease creates a release from body with the admin token, fails the
// test unless the fleet service answers 201, and returns the answer.
func mustCreateRelease(t *testing.T, svc *fleetdtest.Service, body any) []byte {
	t.Helper()
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/releases", svc.AdminToken, body)
	if status != http.StatusCreated {
		t.Fatalf("create release: status %d, want 201: %s", status, raw)
	}
	return raw
}

// releaseCount returns how many releases the fleet service's database holds.
func releaseCount(t *testing.T, svc *fleetdtest.Service) int {
	t.Helper()
	var n int
	if err := svc.Server.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM releases`).Scan(&n); err != nil {
		t.Fatalf("count releases: %v", err)
	}
	return n
}

// showRelease answers GET /releases/name with the admin token, and fails the
// test unless it is 200.
func showRelease(t *testing.T, svc *fleetdtest.Service, name string) []byte {
	t.Helper()
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/releases/"+name, svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("show release %s: status %d, want 200: %s", name, status, raw)
	}
	return raw
}

func TestCreatedReleaseIsAnsweredAndShownTheSame(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	before := time.Now().UTC().Add(-time.Second)

	raw := mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))
	var created map[string]any
	fleetdtest.Decode(t, raw, &created)

	want := map[string]any{
		"name":            "r1",
		"device_type":     "demo-a",
		"os_image_digest": digest("a"),
		"apps": []any{
			map[string]any{
				"name":           "base",
				"class":          "platform-bound",
				"image":          nil,
				"config_files":   []any{},
				"activation":     "none",
				"min_os_version": nil,
			},
			map[string]any{
				"name":           "ticker",
				"class":          "independent",
				"image":          "ghcr.io/ns/ticker@" + digest("b"),
				"config_files":   []any{},
				"activation":     "restart",
				"min_os_version": nil,
			},
			map[string]any{
				"name":  "radio",
				"class": "feature-on-demand",
				"image": "ghcr.io/ns/radio:2.1@" + digest("c"),
				"config_files": []any{
					map[string]any{"path": "/etc/radio/radio.conf", "content": "band=fm\n"},
					map[string]any{"path": "/etc/radio/stations.json", "content": "[]"},
				},
				"activation":     "reload",
				"min_os_version": "9.6",
				"signal":         nil,
			},
		},
	}
	createdAt, _ := created["created_at"].(string)
	at, err := time.Parse(time.RFC3339, createdAt)
	if err != nil || !strings.HasSuffix(createdAt, "Z") {
		t.Errorf("created_at %q is not an RFC 3339 time in UTC (%v)", createdAt, err)
	} else if at.Before(before) || at.After(time.Now().Add(time.Second)) {
		t.Errorf("created_at %s is not the time of the creation", createdAt)
	}
	withoutTime := map[string]any{}
	for k, v := range created {
		if k != "created_at" {
			withoutTime[k] = v
		}
	}
	if !reflect.DeepEqual(withoutTime, want) {
		t.Errorf("create answered\n%v\nwant\n%v", withoutTime, want)
	}

	shownRaw := showRelease(t, svc, "r1")
	var shown map[string]any
	fleetdtest.Decode(t, shownRaw, &shown)
	if !reflect.DeepEqual(shown, created) {
		t.Errorf("show answered\n%v\nwant the created\n%v", shown, created)
	}
}

func TestReleaseWithoutAppsIsCreated(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())

	body := releaseOf("r1", "demo-a")
	body["apps"] = []any{}
	var created map[string]any
	fleetdtest.Decode(t, mustCreateRelease(t, svc, body), &created)
	if apps, ok := created["apps"].([]any); !ok || len(apps) != 0 {
		t.Errorf("create answered apps = %v, want []", created["apps"])
	}
	var shown map[string]any
	fleetdtest.Decode(t, showRelease(t, svc, "r1"), &shown)
	if !reflect.DeepEqual(shown, created) {
		t.Errorf("show answered %v, want the created %v", shown, created)
	}
}

// feature is the body of a feature-on-demand app name; a signal that is not
// nil is its signal.
func feature(name string, signal any) map[string]any {
	f := map[string]any{
		"name":       name,
		"class":      "feature-on-demand",
		"image":      "ghcr.io/ns/" + name + "@" + digest("e"),
		"activation": "restart",
	}
	if signal != nil {
		f["signal"] = signal
	}
	return f
}

// signalsOf returns, for each app of the release answered as raw that has
// the key signal, its value, nil for null.
func signalsOf(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var r struct {
		Apps []map[string]any `json:"apps"`
	}
	fleetdtest.Decode(t, raw, &r)
	signals := map[string]any{}
	for _, a := range r.Apps {
		if signal, ok := a["signal"]; ok {
			signals[a["name"].(string)] = signal
		}
	}
	return signals
}

func TestFeatureSignalIsAcceptedAndShownWhereverTheReleaseIs(t *testing.T) {
	t.Parallel()
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())

	body := releaseOf("r1", "demo-a")
	longName, longValue := "a"+strings.Repeat("-", 63), strings.Repeat("ü", 256)
	body["apps"] = append(body["apps"].([]any),
		feature("ticker-ondemand", "accessory=connected"),
		feature("silent", nil),
		feature("widest", longName+"="+longValue),
		feature("equation", "mode=a=b ="),
	)
	// The apps of the other classes have no signal, and radio, a feature,
	// names none.
	want := map[string]any{
		"radio":           nil,
		"ticker-ondemand": "accessory=connected",
		"silent":          nil,
		"widest":          longName + "=" + longValue,
		"equation":        "mode=a=b =",
	}

	if got := signalsOf(t, mustCreateRelease(t, svc, body)); !reflect.DeepEqual(got, want) {
		t.Errorf("create answered the signals %v, want %v", got, want)
	}
	if got := signalsOf(t, showRelease(t, svc, "r1")); !reflect.DeepEqual(got, want) {
		t.Errorf("show answered the signals %v, want %v", got, want)
	}
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/releases", svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list releases: status %d, want 200: %s", status, raw)
	}
	var page struct {
		Items []json.RawMessage `json:"items"`
	}
	fleetdtest.Decode(t, raw, &page)
	if len(page.Items) != 1 {
		t.Fatalf("the list holds %d releases, want 1: %s", len(page.Items), raw)
	}
	if got := signalsOf(t, page.Items[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("the list answered the signals %v, want %v", got, want)
	}
}

func TestReleaseStoredBeforeFeaturesHadSignalsIsShownWithNone(t *testing.T) {
	t.Parallel()
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	// The apps as a release held them before a feature could name a signal.
	apps := `[{"name":"ticker","class":"independent","image":"ghcr.io/ns/ticker@` + digest("b") + `","config_files":[],"activation":"restart","min_os_version":null},` +
		`{"name":"radio","class":"feature-on-demand","image":"ghcr.io/ns/radio@` + digest("c") + `","config_files":[],"activation":"reload","min_os_version":"9.6"}]`
	if _, err := svc.Server.DB().SqlDB.Exec(
		`INSERT INTO releases (name, device_type, os_image_digest, apps, created_ns) VALUES ('old', 'demo-a', ?, ?, 1)`,
		digest("a"), apps); err != nil {
		t.Fatalf("store the old release: %v", err)
	}

	if got, want := signalsOf(t, showRelease(t, svc, "old")), (map[string]any{"radio": nil}); !reflect.DeepEqual(got, want) {
		t.Errorf("the old release is shown with the signals %v, want %v", got, want)
	}
	var shown release
	fleetdtest.Decode(t, showRelease(t, svc, "old"), &shown)
	if len(shown.Apps) != 2 || shown.Apps[0].Name != "ticker" || shown.Apps[1].Name != "radio" {
		t.Errorf("the old release is shown with the apps %v, want ticker and radio", shown.Apps)
	}
}

func TestSignalThatIsNoPairOrOfAnAppThatIsNoFeatureIsRefusedNamingIt(t *testing.T) {
	t.Parallel()
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())

	// The app at index 2 of a release is radio, a feature; ticker, at 1, is
	// independent and base, at 0, platform-bound.
	tests := []struct {
		name   string
		index  int
		app    string
		signal string
	}{
		{"on an independent app", 1, "ticker", "accessory=connected"},
		{"on a platform-bound app", 0, "base", "accessory=connected"},
		{"without an equals sign", 2, "radio", "accessory"},
		{"without a name", 2, "radio", "=x"},
		{"empty", 2, "radio", ""},
		{"name with a capital", 2, "radio", "Accessory=x"},
		{"name that begins with a digit", 2, "radio", "1accessory=x"},
		{"name that begins with a hyphen", 2, "radio", "-accessory=x"},
		{"name with an underscore", 2, "radio", "accessory_port=x"},
		{"name with a space", 2, "radio", "accessory port=x"},
		{"name of 65 characters", 2, "radio", "a" + strings.Repeat("b", 64) + "=x"},
		{"without a value", 2, "radio", "a="},
		{"value of 257 characters", 2, "radio", "a=" + strings.Repeat("x", 257)},
		{"value with a line feed", 2, "radio", "a=on\noff"},
		{"value with a control character", 2, "radio", "a=on\x7f"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := changedRelease(func(_ map[string]any, a []any) { app(a, tc.index)["signal"] = tc.signal })
			status, raw := svc.Do(t, http.MethodPost, "/api/v1/releases", svc.AdminToken, body)
			if status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "invalid-request" {
				t.Errorf("error_type %q, want invalid-request", e.Error.ErrorType)
			}
			if field := fmt.Sprintf("apps[%d].signal", tc.index); !strings.Contains(e.Error.Message, field) || !strings.Contains(e.Error.Message, fmt.Sprintf("%q", tc.app)) {
				t.Errorf("message %q does not name %s and the app %q", e.Error.Message, field, tc.app)
			}
			if status, raw := svc.Do(t, http.MethodGet, "/api/v1/releases/r2", svc.AdminToken, nil); status != http.StatusNotFound {
				t.Errorf("the refused release is shown with the status %d, want 404: %s", status, raw)
			}
			if n := releaseCount(t, svc); n != 0 {
				t.Errorf("%d releases after the refusal, want 0", n)
			}
		})
	}
}

// changedRelease returns a valid release r2 of demo-a with change applied.
func changedRelease(change func(b map[string]any, apps []any)) map[string]any {
	b := releaseOf("r2", "demo-a")
	change(b, b["apps"].([]any))
	return b
}

// app returns the i-th app of apps as a map to change.
func app(apps []any, i int) map[string]any { return apps[i].(map[string]any) }

func TestInvalidReleaseIsRefusedNamingTheFieldAndCreatesNothing(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))

	tests := []struct {
		name  string
		body  any
		field string
	}{
		{"not JSON", []byte(`{"name": "r2",`), "body"},
		{"not an object", []byte(`["r2"]`), "body"},
		{"unknown field", changedRelease(func(b map[string]any, _ []any) { b["colour"] = "blue" }), "colour"},
		{"no name", changedRelease(func(b map[string]any, _ []any) { delete(b, "name") }), "name"},
		{"name with capitals and a space", changedRelease(func(b map[string]any, _ []any) { b["name"] = "Release 2" }), "name"},
		{"name of 64 characters", changedRelease(func(b map[string]any, _ []any) { b["name"] = strings.Repeat("r", 64) }), "name"},
		{"no device type", changedRelease(func(b map[string]any, _ []any) { delete(b, "device_type") }), "device_type"},
		{"no OS image digest", changedRelease(func(b map[string]any, _ []any) { delete(b, "os_image_digest") }), "os_image_digest"},
		{"empty OS image digest", changedRelease(func(b map[string]any, _ []any) { b["os_image_digest"] = "" }), "os_image_digest"},
		{"OS image digest too short", changedRelease(func(b map[string]any, _ []any) { b["os_image_digest"] = "sha256:abc" }), "os_image_digest"},
		{"OS image digest in capitals", changedRelease(func(b map[string]any, _ []any) { b["os_image_digest"] = "sha256:" + strings.Repeat("A", 64) }), "os_image_digest"},
		{"OS image digest of another algorithm", changedRelease(func(b map[string]any, _ []any) { b["os_image_digest"] = "sha512:" + strings.Repeat("a", 64) }), "os_image_digest"},
		{"no apps", changedRelease(func(b map[string]any, _ []any) { delete(b, "apps") }), "apps"},
		{"apps not a list", changedRelease(func(b map[string]any, _ []any) { b["apps"] = "ticker" }), "apps"},
		{"app without a name", changedRelease(func(_ map[string]any, a []any) { delete(app(a, 1), "name") }), "apps[1].name"},
		{"app with an empty name", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["name"] = "" }), "apps[1].name"},
		{"app without a class", changedRelease(func(_ map[string]any, a []any) { delete(app(a, 1), "class") }), "apps[1].class"},
		{"app class outside its values", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["class"] = "core" }), "apps[1].class"},
		{"app without an activation mode", changedRelease(func(_ map[string]any, a []any) { delete(app(a, 2), "activation") }), "apps[2].activation"},
		{"app activation mode outside its values", changedRelease(func(_ map[string]any, a []any) { app(a, 2)["activation"] = "reboot" }), "apps[2].activation"},
		{"two apps with one name", changedRelease(func(_ map[string]any, a []any) { app(a, 2)["name"] = "ticker" }), "apps[2].name"},
		{"independent app without an image", changedRelease(func(_ map[string]any, a []any) { delete(app(a, 1), "image") }), "apps[1].image"},
		{"feature-on-demand app without an image", changedRelease(func(_ map[string]any, a []any) { delete(app(a, 2), "image") }), "apps[2].image"},
		{"platform-bound app with an image", changedRelease(func(_ map[string]any, a []any) { app(a, 0)["image"] = "ghcr.io/ns/base@" + digest("d") }), "apps[0].image"},
		{"app image that is not a reference", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["image"] = "not a reference!" }), "apps[1].image"},
		{"app image with a malformed digest", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["image"] = "ghcr.io/ns/ticker@sha256:xyz" }), "apps[1].image"},
		{"config file without a path", changedRelease(func(_ map[string]any, a []any) {
			delete(app(a, 2)["config_files"].([]any)[1].(map[string]any), "path")
		}), "apps[2].config_files[1].path"},
		{"config file with an empty path", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = ""
		}), "apps[2].config_files[0].path"},
		{"app name that begins with a hyphen", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["name"] = "-rf" }), "apps[1].name"},
		{"app name that begins with a dot", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["name"] = ".hidden" }), "apps[1].name"},
		{"app name with a slash", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["name"] = "a/b" }), "apps[1].name"},
		{"app name with a space", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["name"] = "a b" }), "apps[1].name"},
		{"app name with a line feed", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["name"] = "a\nb" }), "apps[1].name"},
		{"app name with a letter outside ASCII", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["name"] = "tïcker" }), "apps[1].name"},
		{"config file path that is not absolute", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "etc/radio.conf"
		}), "apps[2].config_files[0].path"},
		{"config file path that names nothing", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/"
		}), "apps[2].config_files[0].path"},
		{"config file path through the directory above", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/etc/../passwd"
		}), "apps[2].config_files[0].path"},
		{"config file path through the directory itself", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/etc/./radio.conf"
		}), "apps[2].config_files[0].path"},
		{"config file path with a space", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/etc/radio b.conf"
		}), "apps[2].config_files[0].path"},
		{"config file path with a line feed", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/etc/radio.conf\nVolume=/:/host"
		}), "apps[2].config_files[0].path"},
		{"config file path with a colon", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/etc/radio.conf:ro"
		}), "apps[2].config_files[0].path"},
		{"config file path with a percent sign", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/etc/%n.conf"
		}), "apps[2].config_files[0].path"},
		{"config file path with a dollar sign", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/etc/$HOME.conf"
		}), "apps[2].config_files[0].path"},
		{"config file path with a double quote", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/etc/ra\"dio.conf"
		}), "apps[2].config_files[0].path"},
		{"config file path with a single quote", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/etc/ra'dio.conf"
		}), "apps[2].config_files[0].path"},
		{"config file path with a backslash", changedRelease(func(_ map[string]any, a []any) {
			app(a, 2)["config_files"].([]any)[0].(map[string]any)["path"] = "/etc/ra\\dio.conf"
		}), "apps[2].config_files[0].path"},
		{"empty minimum OS version", changedRelease(func(_ map[string]any, a []any) { app(a, 2)["min_os_version"] = "" }), "apps[2].min_os_version"},
		{"unknown field of an app", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["priority"] = 1 }), "priority"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodPost, "/api/v1/releases", svc.AdminToken, tc.body)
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
			if n := releaseCount(t, svc); n != 1 {
				t.Errorf("%d releases after the refusal, want 1", n)
			}
		})
	}
}

func TestReleaseWithNamesAndPathsADeviceCanUseIsCreated(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())

	body := changedRelease(func(_ map[string]any, a []any) {
		app(a, 0)["name"] = "9lives"
		app(a, 1)["name"] = "Ticker_extra-2.x"
		files := app(a, 2)["config_files"].([]any)
		files[0].(map[string]any)["path"] = "/etc//radio.d/"
		files[1].(map[string]any)["path"] = "/etc/radio/..stations,v2@a=b+c~.json"
	})
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/releases", svc.AdminToken, body)
	if status != http.StatusCreated {
		t.Fatalf("status %d, want 201: %s", status, raw)
	}
}

func TestUnpinnedImageIsRefusedAsNotPinned(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())

	tests := []struct {
		name  string
		body  map[string]any
		names string
	}{
		{"app image with a tag", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["image"] = "ghcr.io/ns/ticker:1.0" }), "ticker"},
		{"app image without a tag", changedRelease(func(_ map[string]any, a []any) { app(a, 1)["image"] = "ghcr.io/ns/ticker" }), "ticker"},
		{"feature-on-demand image with a tag", changedRelease(func(_ map[string]any, a []any) { app(a, 2)["image"] = "localhost:5000/radio:2.1" }), "radio"},
		{"OS image as the tag latest", changedRelease(func(b map[string]any, _ []any) { b["os_image_digest"] = "latest" }), "os_image_digest"},
		{"OS image as the tag 9.0", changedRelease(func(b map[string]any, _ []any) { b["os_image_digest"] = "9.0" }), "os_image_digest"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodPost, "/api/v1/releases", svc.AdminToken, tc.body)
			if status != http.StatusConflict {
				t.Fatalf("status %d, want 409: %s", status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "not-pinned" {
				t.Errorf("error_type %q, want not-pinned", e.Error.ErrorType)
			}
			if !strings.Contains(e.Error.Message, tc.names) {
				t.Errorf("message %q does not name %s", e.Error.Message, tc.names)
			}
			if n := releaseCount(t, svc); n != 0 {
				t.Errorf("%d releases after the refusal, want 0", n)
			}
		})
	}
}

func TestReleaseOfAnUnknownDeviceTypeIsRefused(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())

	status, raw := svc.Do(t, http.MethodPost, "/api/v1/releases", svc.AdminToken, releaseOf("r1", "nope"))
	if status != http.StatusNotFound {
		t.Fatalf("status %d, want 404: %s", status, raw)
	}
	e := fleetdtest.DecodeError(t, raw)
	if e.Error.ErrorType != "unknown-device-type" || !strings.Contains(e.Error.Message, "nope") {
		t.Errorf("error %+v, want unknown-device-type naming nope", e.Error)
	}
	if n := releaseCount(t, svc); n != 0 {
		t.Errorf("%d releases after the refusal, want 0", n)
	}
}

func TestDuplicateReleaseIsRefusedAndTheExistingOneKept(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	demoB := demoA()
	demoB["name"] = "demo-b"
	mustCreateDeviceType(t, svc, demoB)
	first := mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))

	status, raw := svc.Do(t, http.MethodPost, "/api/v1/releases", svc.AdminToken, releaseOf("r1", "demo-b"))
	if status != http.StatusConflict {
		t.Fatalf("second create: status %d, want 409: %s", status, raw)
	}
	if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != "already-exists" || !strings.Contains(e.Error.Message, "r1") {
		t.Errorf("error %+v, want already-exists naming r1", e.Error)
	}

	var shown release
	fleetdtest.Decode(t, showRelease(t, svc, "r1"), &shown)
	if shown.DeviceType != "demo-a" {
		t.Errorf("show names device type %q, want demo-a", shown.DeviceType)
	}
	if n := releaseCount(t, svc); n != 1 {
		t.Errorf("%d releases, want 1", n)
	}
	if shownRaw := showRelease(t, svc, "r1"); !bytes.Equal(shownRaw, first) {
		t.Errorf("show answered %s, want the first %s", shownRaw, first)
	}
}

func TestReleaseCannotBeChanged(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	created := mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))

	changed := releaseOf("r1", "demo-a")
	changed["os_image_digest"] = digest("f")
	changed["apps"] = []any{}
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			status, raw := svc.Do(t, method, "/api/v1/releases/r1", svc.AdminToken, changed)
			if status >= 200 && status < 300 {
				t.Errorf("status %d, want a refusal: %s", status, raw)
			}
		})
	}

	if shown := showRelease(t, svc, "r1"); !bytes.Equal(shown, created) {
		t.Errorf("show answered\n%s\nwant the created\n%s", shown, created)
	}
}

func TestUnknownReleaseIsRefusedNamingIt(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))

	tests := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"show", http.MethodGet, "/api/v1/releases/nope", nil},
		{"delete", http.MethodDelete, "/api/v1/releases/nope", nil},
		{"named as a default release", http.MethodPatch, "/api/v1/device-types/demo-a", map[string]any{"default_release": "nope"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, tc.method, tc.path, svc.AdminToken, tc.body)
			if status != http.StatusNotFound {
				t.Fatalf("status %d, want 404: %s", status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "unknown-release" {
				t.Errorf("error_type %q, want unknown-release", e.Error.ErrorType)
			}
			if !strings.Contains(e.Error.Message, "nope") {
				t.Errorf("message %q does not name nope", e.Error.Message)
			}
			if n := releaseCount(t, svc); n != 1 {
				t.Errorf("%d releases after the refusal, want 1", n)
			}
		})
	}
}

func TestDeletedReleaseIsGoneAndItsNameFree(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))

	status, raw := svc.Do(t, http.MethodDelete, "/api/v1/releases/r1", svc.AdminToken, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete: status %d, want 204: %s", status, raw)
	}
	if len(raw) != 0 {
		t.Errorf("delete answered a body %q, want none", raw)
	}

	status, raw = svc.Do(t, http.MethodGet, "/api/v1/releases/r1", svc.AdminToken, nil)
	if status != http.StatusNotFound {
		t.Fatalf("show after delete: status %d, want 404: %s", status, raw)
	}
	if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != "unknown-release" {
		t.Errorf("show after delete: error_type %q, want unknown-release", e.Error.ErrorType)
	}

	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))
}
