package fleetd_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"
	"github.com/google/uuid"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// answerPatience is how long the fleet service has to answer a request.
const answerPatience = 5 * time.Second

// nudgePatience is how long the fleet service has to nudge a device after a
// change of its desired state.
const nudgePatience = 2 * time.Second

// osDigest is the digest of a release's OS image.
func osDigest(of string) string { return "sha256:" + strings.Repeat(of, 64) }

// createRelease adds a release of demo-a with the OS image of digest and two
// apps: gateway, whose config file takes the fleet's config value level, and
// logger, whose config file takes nothing.
func createRelease(t *testing.T, svc *fleetdtest.Service, name, digest string) {
	t.Helper()
	gateway, logger := "ghcr.io/ns/gateway@"+osDigest("1"), "ghcr.io/ns/logger@"+osDigest("2")
	_, err := svc.Server.Catalog().CreateRelease(context.Background(), catalog.Release{
		Name: name, DeviceType: "demo-a", OSImageDigest: digest,
		Apps: []catalog.App{
			{
				Name: "gateway", Class: catalog.ClassIndependent, Image: &gateway, Activation: catalog.ActivationRestart,
				ConfigFiles: []catalog.ConfigFile{{Path: "/etc/gateway.conf", Content: "level={{.values.level}}\n"}},
			},
			{
				Name: "logger", Class: catalog.ClassIndependent, Image: &logger, Activation: catalog.ActivationNone,
				ConfigFiles: []catalog.ConfigFile{{Path: "/etc/logger.conf", Content: "keep=7\n"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("create the release %s: %v", name, err)
	}
}

// createFleet creates the fleet of every device of demo-a, with the release
// and the config value level.
func createFleet(t *testing.T, svc *fleetdtest.Service, release, level string) {
	t.Helper()
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "all", "device_type": "demo-a", "release": release, "config_values": map[string]string{"level": level},
	}, http.StatusCreated)
}

// deliveredApp is an app of the desired state a device is answered.
type deliveredApp struct {
	Name         string               `json:"name"`
	Class        string               `json:"class"`
	Image        *string              `json:"image"`
	ConfigFiles  []catalog.ConfigFile `json:"config_files"`
	Activation   string               `json:"activation"`
	MinOSVersion *string              `json:"min_os_version"`
	Revision     string               `json:"revision"`
	ConfigDigest string               `json:"config_digest"`
}

// deliveredState is the desired state a device is answered.
type deliveredState struct {
	Change     int64          `json:"change"`
	Release    *string        `json:"release"`
	UpdateMode string         `json:"update_mode"`
	OSImage    *string        `json:"os_image"`
	Apps       []deliveredApp `json:"apps"`
	Metrics    *struct {
		Enabled         bool  `json:"enabled"`
		IntervalSeconds int64 `json:"interval_seconds"`
	} `json:"metrics"`
}

// keysOf returns the keys of the JSON object raw, sorted.
func keysOf(t *testing.T, raw []byte) []string {
	t.Helper()
	var object map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &object)
	keys := []string{}
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// askDesired has the client ask for the desired state of did, as the
// device's app agent does, and returns the fleet service's response to that
// request. The client is subscribed to fleet/<did>.
func askDesired(t *testing.T, client *fleetdtest.Client, did string) *paho.Publish {
	t.Helper()
	request, id := fleetdtest.DesiredStateRequest(did)
	return answerTo(t, client, did, request, id, "//fleet/1/1/1")
}

// answerTo has the client send the request with the id id as the device did,
// and returns the fleet service's response to it, which comes from method.
// The client is subscribed to fleet/<did>.
func answerTo(t *testing.T, client *fleetdtest.Client, did string, request *paho.Publish, id uuid.UUID, method string) *paho.Publish {
	t.Helper()
	client.Publish(t, request)
	deadline := time.Now().Add(answerPatience)
	for {
		p := client.Next(t, time.Until(deadline))
		// Whatever else the fleet service sends the device meanwhile, a nudge
		// for one, is no response.
		if fleetdtest.UserProperty(p, "2") != "up-res.v1" {
			continue
		}
		if p.Topic != "fleet/"+did || !bytes.Equal(p.Properties.CorrelationData, id[:]) {
			t.Fatalf("the response is on %s for the request %x, want on fleet/%s for %x", p.Topic, p.Properties.CorrelationData, did, id[:])
		}
		for key, want := range map[string]string{
			"uP": "1", "3": method, "4": "//" + did + "/2/1/0", "5": "CS4",
		} {
			if got := fleetdtest.UserProperty(p, key); got != want {
				t.Errorf("the response's property %s is %q, want %q", key, got, want)
			}
		}
		if own, err := uuid.Parse(fleetdtest.UserProperty(p, "1")); err != nil || own.Version() != 7 || own == id {
			t.Errorf("the response's id is %q, want a UUID of version 7 of its own", fleetdtest.UserProperty(p, "1"))
		}
		return p
	}
}

// desiredOf asks as askDesired does and reads the desired state of a
// response that did not fail.
func desiredOf(t *testing.T, client *fleetdtest.Client, did string) (deliveredState, []byte) {
	t.Helper()
	p := askDesired(t, client, did)
	if status := fleetdtest.UserProperty(p, "8"); status != "" && status != "0" {
		t.Fatalf("the response failed with the status %s: %s", status, p.Payload)
	}
	if p.Properties.ContentType != "3" {
		t.Errorf("the response's content type is %q, want 3, JSON", p.Properties.ContentType)
	}
	var state deliveredState
	fleetdtest.Decode(t, p.Payload, &state)
	return state, p.Payload
}

func TestAnswersADevicesRequestWithItsDesiredStateTheOSImageAndEachAppsRevision(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	_, svc, device := startWithDevice(t, fleetdtest.Config{})
	createRelease(t, svc, "r1", osDigest("a"))
	createFleet(t, svc, "r1", "1")
	mustDo(t, svc, http.MethodPut, "/api/v1/fleets/all/metrics", map[string]any{"enabled": true, "interval_seconds": 5}, http.StatusOK)
	device.Subscribe(t, "fleet/"+firstApproved)
	before := showDevice(t, svc, firstApproved)

	state, raw := desiredOf(t, device, firstApproved)

	if got, want := keysOf(t, raw), []string{"approvals", "apps", "available_features", "change", "features", "metrics", "os_image", "release", "update_mode"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the desired state has the keys %v, want %v: %s", got, want, raw)
	}
	if m := state.Metrics; m == nil || !m.Enabled || m.IntervalSeconds != 5 {
		t.Errorf("the desired state's metrics are %+v, want the fleet's, on at 5 s: %s", m, raw)
	}
	var stored struct {
		Change     int64           `json:"change"`
		Release    *string         `json:"release"`
		UpdateMode string          `json:"update_mode"`
		Apps       json.RawMessage `json:"apps"`
	}
	fleetdtest.Decode(t, before.Desired, &stored)
	if state.Change != stored.Change || state.Change == 0 || state.Release == nil || *state.Release != "r1" || state.UpdateMode != "automatic" {
		t.Errorf("the desired state is %s, want the change %d, the release r1 and the update mode automatic", raw, stored.Change)
	}
	if want := "ghcr.io/ns/os@" + osDigest("a"); state.OSImage == nil || *state.OSImage != want {
		t.Errorf("the OS image is %v, want the device type's repository at the release's digest, %s", state.OSImage, want)
	}

	// The apps are the stored ones, each with its two digests after its own
	// fields.
	var answered struct {
		Apps []json.RawMessage `json:"apps"`
	}
	fleetdtest.Decode(t, raw, &answered)
	var storedApps []map[string]any
	fleetdtest.Decode(t, stored.Apps, &storedApps)
	if len(state.Apps) != 2 || len(storedApps) != 2 || state.Apps[0].Name != "gateway" || state.Apps[1].Name != "logger" {
		t.Fatalf("the apps are %s, want gateway and logger as stored, %s", raw, stored.Apps)
	}
	for i, app := range state.Apps {
		want := []string{"activation", "class", "config_digest", "config_files", "image", "min_os_version", "name", "revision"}
		if got := keysOf(t, answered.Apps[i]); !reflect.DeepEqual(got, want) {
			t.Errorf("the app %s has the keys %v, want %v", app.Name, got, want)
		}
		var withoutDigests map[string]any
		fleetdtest.Decode(t, answered.Apps[i], &withoutDigests)
		delete(withoutDigests, "revision")
		delete(withoutDigests, "config_digest")
		if !reflect.DeepEqual(withoutDigests, storedApps[i]) {
			t.Errorf("the app %s is answered as %v, want it as stored, %v", app.Name, withoutDigests, storedApps[i])
		}
		// The digests are of the image and the config files as the device
		// gets them: the SHA-256 of their compact JSON.
		files, err := json.Marshal(app.ConfigFiles)
		if err != nil {
			t.Fatalf("encode the config files: %v", err)
		}
		wantConfig := fmt.Sprintf("sha256:%x", sha256.Sum256(files))
		wantRevision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{"image":"`+*app.Image+`","config_files":`+string(files)+`}`)))
		if app.ConfigDigest != wantConfig || app.Revision != wantRevision {
			t.Errorf("the app %s has the revision %q and the config digest %q, want %s and %s", app.Name, app.Revision, app.ConfigDigest, wantRevision, wantConfig)
		}
	}
	if got := state.Apps[0].ConfigFiles; len(got) != 1 || got[0].Content != "level=1\n" {
		t.Errorf("gateway's config files are %v, want the fleet's value filled in", got)
	}

	// Asked again, the answer is the same, and asking stored nothing.
	again, rawAgain := desiredOf(t, device, firstApproved)
	if !bytes.Equal(rawAgain, raw) {
		t.Errorf("the second answer is %s, want the first, %s", rawAgain, raw)
	}
	if after := showDevice(t, svc, firstApproved); !bytes.Equal(after.raw, before.raw) {
		t.Errorf("the device is shown as\n%s\nafter two requests, want it unchanged,\n%s", after.raw, before.raw)
	}

	// A config value changes the app whose file takes it, and no other.
	mustDo(t, svc, http.MethodPatch, "/api/v1/fleets/all", map[string]any{"config_values": map[string]string{"level": "2"}}, http.StatusOK)
	changed, rawChanged := desiredOf(t, device, firstApproved)
	if changed.Change <= again.Change || len(changed.Apps) != 2 {
		t.Fatalf("after the change the desired state is %s, want a later change than %d with both apps", rawChanged, again.Change)
	}
	if g := changed.Apps[0]; g.Revision == again.Apps[0].Revision || g.ConfigDigest == again.Apps[0].ConfigDigest || g.Revision == "" || g.ConfigDigest == "" {
		t.Errorf("gateway has the revision %q and the config digest %q after its config changed, want both new", g.Revision, g.ConfigDigest)
	}
	if l := changed.Apps[1]; l.Revision != again.Apps[1].Revision || l.ConfigDigest != again.Apps[1].ConfigDigest {
		t.Errorf("logger has the revision %q and the config digest %q, want them unchanged, %q and %q",
			l.Revision, l.ConfigDigest, again.Apps[1].Revision, again.Apps[1].ConfigDigest)
	}
	if dropped := log.With(map[string]any{"event": "message-dropped"}); len(dropped) != 0 {
		t.Errorf("the fleet service dropped %v, want every request answered", dropped)
	}
}

func TestAnswersADeviceWithoutAReleaseNoOSImageAndNoAppsAndADIDNoDeviceHasThatThereIsNone(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	b, svc, _ := startWithDevice(t, fleetdtest.Config{})
	createRelease(t, svc, "r1", osDigest("a"))
	createFleet(t, svc, "r1", "1")

	// A device without a release has no OS image and no apps.
	approve(t, svc, secondApproved)
	mustDo(t, svc, http.MethodPatch, "/api/v1/fleets/all", map[string]any{"selector": map[string]string{"role": "lead"}}, http.StatusOK)
	second := b.Connect(t, secondApproved)
	second.Subscribe(t, "fleet/"+secondApproved)
	bare, rawBare := desiredOf(t, second, secondApproved)
	var shown struct {
		Change int64 `json:"change"`
	}
	fleetdtest.Decode(t, showDevice(t, svc, secondApproved).Desired, &shown)
	if want := fmt.Sprintf(`{"change":%d,"release":null,"update_mode":"automatic","os_image":null,"apps":[],"features":[],"available_features":[],"approvals":[],"metrics":{"enabled":false,"interval_seconds":10}}`, shown.Change); string(rawBare) != want || bare.Change == 0 {
		t.Errorf("a device without a release is answered %s, want %s", rawBare, want)
	}

	// A DID no device has is answered that there is none. Only the fleet
	// service's name may publish for such a DID.
	stranger := b.Connect(t, broker.FleetService)
	stranger.Subscribe(t, "fleet/"+neverEnrolled)
	refusal := askDesired(t, stranger, neverEnrolled)
	if status := fleetdtest.UserProperty(refusal, "8"); status != "5" || len(refusal.Payload) != 0 {
		t.Errorf("a request of no device is answered with the status %q and the payload %q, want 5, NOT_FOUND, and none", status, refusal.Payload)
	}
	if dropped := log.With(map[string]any{"event": "message-dropped"}); len(dropped) != 0 {
		t.Errorf("the fleet service dropped %v, want every request answered", dropped)
	}
}

// loseTable takes the table away from the fleet service's database, so that
// every read of it fails, and returns what puts it back.
func loseTable(t *testing.T, svc *fleetdtest.Service, table string) (restore func()) {
	t.Helper()
	db := svc.Server.DB().SqlDB
	if _, err := db.Exec(`ALTER TABLE ` + table + ` RENAME TO ` + table + `_away`); err != nil {
		t.Fatalf("take the table %s away: %v", table, err)
	}
	return func() {
		t.Helper()
		if _, err := db.Exec(`ALTER TABLE ` + table + `_away RENAME TO ` + table); err != nil {
			t.Fatalf("put the table %s back: %v", table, err)
		}
	}
}

func TestAnswersThatTheRequestFailedAndLogsWhyWhenTheDatabaseDoesNotGiveTheDesiredState(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	_, svc, device := startWithDevice(t, fleetdtest.Config{})
	device.Subscribe(t, "fleet/"+firstApproved)
	restore := loseTable(t, svc, "devices")

	failed := askDesired(t, device, firstApproved)
	if status := fleetdtest.UserProperty(failed, "8"); status != "13" || len(failed.Payload) != 0 {
		t.Errorf("the request is answered with the status %q and the payload %q, want 13, INTERNAL, and none", status, failed.Payload)
	}
	line := waitForDrops(t, log, 1)[0]
	if line["reason"] != "not-read" || line["topic"] != firstApproved+"/fleet" || line["error"] == nil {
		t.Errorf("the request was dropped as %v, want for not-read on %s/fleet with the error of the read", line, firstApproved)
	}

	// The next request finds the database again.
	restore()
	if state, _ := desiredOf(t, device, firstApproved); state.Change == 0 {
		t.Errorf("the desired state read after the failure has no change number: %+v", state)
	}
	waitForDrops(t, log, 1)
}

// expectNudge fails the test unless the next thing the broker sends the
// client within nudgePatience is a nudge for the device did: a request from
// the fleet service to the device's method 1 that lives 300 s.
func expectNudge(t *testing.T, client *fleetdtest.Client, did, after string) {
	t.Helper()
	p := client.Within(nudgePatience)
	if p == nil {
		t.Fatalf("no nudge within %s %s", nudgePatience, after)
	}
	for key, want := range map[string]string{
		"uP": "1", "2": "up-req.v1", "3": "//fleet/1/1/0", "4": "//" + did + "/2/1/1", "5": "CS4", "6": "",
	} {
		if got := fleetdtest.UserProperty(p, key); got != want {
			t.Errorf("%s: the nudge's property %s is %q, want %q", after, key, got, want)
		}
	}
	if id, err := uuid.Parse(fleetdtest.UserProperty(p, "1")); err != nil || id.Version() != 7 {
		t.Errorf("%s: the nudge's id is %q, want a UUID of version 7", after, fleetdtest.UserProperty(p, "1"))
	}
	if p.Topic != "fleet/"+did || p.QoS != 1 {
		t.Errorf("%s: the nudge is on %s with QoS %d, want on fleet/%s with QoS 1", after, p.Topic, p.QoS, did)
	}
	// The broker counts the time a message waited off its expiry: one that
	// was sent on at once still has all of it, or a second less.
	if expiry := p.Properties.MessageExpiry; expiry == nil || *expiry < 299 || *expiry > 300 {
		t.Errorf("%s: the nudge expires after %v s, want 300", after, expiry)
	}
}

// expectNothing fails the test when the broker sends the client anything
// within a second.
func expectNothing(t *testing.T, client *fleetdtest.Client, after string) {
	t.Helper()
	if p := client.Within(time.Second); p != nil {
		t.Errorf("%s the device was sent a message of the type %s on %s, want nothing", after, fleetdtest.UserProperty(p, "2"), p.Topic)
	}
}

func TestNudgesADeviceOnceWhenItsDesiredStateChangesAndNoOtherDevice(t *testing.T) {
	b, svc, device := startWithDevice(t, fleetdtest.Config{})
	approve(t, svc, secondApproved)
	createRelease(t, svc, "r1", osDigest("a"))
	createRelease(t, svc, "r2", osDigest("b"))
	device.Subscribe(t, "fleet/"+firstApproved)
	other := b.Connect(t, secondApproved)
	other.Subscribe(t, "fleet/"+secondApproved)
	expectNothing(t, device, "before any change")

	// The fleet takes both devices in, which changes what each should run.
	createFleet(t, svc, "r1", "1")
	expectNudge(t, device, firstApproved, "after the fleet was created")
	expectNudge(t, other, secondApproved, "after the fleet was created")

	mustDo(t, svc, http.MethodPatch, "/api/v1/fleets/all", map[string]any{"release": "r2"}, http.StatusOK)
	expectNudge(t, device, firstApproved, "after the fleet's release was set")
	expectNothing(t, device, "after the one nudge for the fleet's release")
	expectNudge(t, other, secondApproved, "after the fleet's release was set")

	// A change of another device is no change of this one.
	mustDo(t, svc, http.MethodPatch, "/api/v1/devices/"+secondApproved+"/labels", map[string]string{"zone": "north"}, http.StatusOK)
	expectNudge(t, other, secondApproved, "after the device was labelled")
	expectNothing(t, device, "after another device was labelled")

	// A change of the device alone, and one of its device type's default
	// release, which the catalog makes, are changes of its desired state.
	mustDo(t, svc, http.MethodPut, "/api/v1/devices/"+firstApproved+"/override", map[string]any{"release": "r1"}, http.StatusOK)
	expectNudge(t, device, firstApproved, "after the device's override was set")
	expectNothing(t, other, "after another device's override was set")
	mustDo(t, svc, http.MethodPatch, "/api/v1/device-types/demo-a", map[string]any{"default_release": "r1"}, http.StatusOK)
	expectNudge(t, device, firstApproved, "after the default release was set")
	expectNudge(t, other, secondApproved, "after the default release was set")

	// A change that is refused changes nothing, and a device that is added
	// is not connected yet: neither is a nudge.
	if status, raw := svc.Do(t, http.MethodPatch, "/api/v1/fleets/all", svc.AdminToken, map[string]any{"release": "r9"}); status == http.StatusOK {
		t.Fatalf("a release that does not exist was set: %s", raw)
	}
	approve(t, svc, fmt.Sprintf("%032x", 7))
	expectNothing(t, device, "after a refused change and a new device")
	expectNothing(t, other, "after a refused change and a new device")
}

func TestSendsNoNudgeWhenItIsToldNotTo(t *testing.T) {
	_, svc, device := startWithDevice(t, fleetdtest.Config{NoNudges: true})
	createRelease(t, svc, "r1", osDigest("a"))
	device.Subscribe(t, "fleet/"+firstApproved)

	createFleet(t, svc, "r1", "1")
	expectNothing(t, device, "after a change, with the nudges switched off,")
	// The desired state is answered all the same.
	if state, raw := desiredOf(t, device, firstApproved); state.Release == nil || *state.Release != "r1" {
		t.Errorf("the desired state is %s, want the release r1", raw)
	}
}

// The registry front the tests' fleet service is told of.
const (
	frontPublicURL     = "https://reg.example.com"
	frontCredentialURL = "https://cred.example.com:443"
)

// frontOf is what a desired state says of the registry front.
type frontOf struct {
	Change                int64   `json:"change"`
	OSImage               *string `json:"os_image"`
	RegistryHost          string  `json:"registry_host"`
	RegistryCredentialURL string  `json:"registry_credential_url"`
	Apps                  []struct {
		Image    *string `json:"image"`
		Revision string  `json:"revision"`
	} `json:"apps"`
}

func TestNamesTheRegistryFrontToTheDeviceAndTheUpstreamToEveryoneElse(t *testing.T) {
	b, svc, device := startWithDevice(t, fleetdtest.Config{RegistryPublicURL: frontPublicURL, RegistryCredentialURL: frontCredentialURL})
	createRelease(t, svc, "r1", osDigest("a"))
	createFleet(t, svc, "r1", "1")
	device.Subscribe(t, "fleet/"+firstApproved)
	gateway, logger, osImage := "ghcr.io/ns/gateway@"+osDigest("1"), "ghcr.io/ns/logger@"+osDigest("2"), "ghcr.io/ns/os@"+osDigest("a")

	// What an operator reads names the images where they are.
	for _, path := range []string{"/api/v1/devices/" + firstApproved, "/api/v1/releases/r1"} {
		raw := mustDo(t, svc, http.MethodGet, path, nil, http.StatusOK)
		if strings.Contains(string(raw), "reg.example.com") {
			t.Errorf("GET %s names the front: %s", path, raw)
		}
		if !strings.Contains(string(raw), gateway) {
			t.Errorf("GET %s does not name the release's own reference %s: %s", path, gateway, raw)
		}
	}
	// So does what the front is told the device may pull.
	watchImages(t, b).expect(t, firstApproved, gateway, logger, osImage)

	// The device is sent to the front.
	_, raw := desiredOf(t, device, firstApproved)
	var state frontOf
	fleetdtest.Decode(t, raw, &state)
	if state.RegistryHost != "reg.example.com" || state.RegistryCredentialURL != frontCredentialURL {
		t.Errorf("registry_host is %q and registry_credential_url %q, want reg.example.com and %s: %s", state.RegistryHost, state.RegistryCredentialURL, frontCredentialURL, raw)
	}
	// It names each image by the front and its path, without the registry.
	viaFront := func(reference string) string { return "reg.example.com/" + strings.TrimPrefix(reference, "ghcr.io/") }
	if state.OSImage == nil || *state.OSImage != viaFront(osImage) {
		t.Errorf("the OS image is %v, want %s", state.OSImage, viaFront(osImage))
	}
	if len(state.Apps) != 2 || state.Apps[0].Image == nil || *state.Apps[0].Image != viaFront(gateway) || *state.Apps[1].Image != viaFront(logger) {
		t.Errorf("the apps' images are not the front's: %s", raw)
	}
}

func TestAStartWithOtherRegistrySettingsNudgesEveryDeviceToFetchItsDesiredStateAnew(t *testing.T) {
	b, svc, device := startWithDevice(t, fleetdtest.Config{})
	createRelease(t, svc, "r1", osDigest("a"))
	createFleet(t, svc, "r1", "1")
	device.Subscribe(t, "fleet/"+firstApproved)
	for device.Within(time.Second) != nil {
		// The nudges of the fleet's creation.
	}
	_, raw := desiredOf(t, device, firstApproved)
	var before frontOf
	fleetdtest.Decode(t, raw, &before)
	if before.RegistryHost != "" {
		t.Fatalf("a desired state without a front names registry_host %q", before.RegistryHost)
	}
	restart := func(public, credential string) {
		t.Helper()
		svc.Stop(t)
		svc = fleetdtest.StartWith(t, fleetdtest.Config{Dir: svc.Dir, AdminToken: svc.AdminToken, Broker: b, RegistryPublicURL: public, RegistryCredentialURL: credential})
	}

	restart(frontPublicURL, frontCredentialURL)
	if p := device.Within(5 * time.Second); p == nil || fleetdtest.UserProperty(p, "2") != "up-req.v1" {
		t.Fatalf("no nudge within 5 s of a start with registry settings: %v", p)
	}
	_, raw = desiredOf(t, device, firstApproved)
	var after frontOf
	fleetdtest.Decode(t, raw, &after)
	if after.Change <= before.Change || after.RegistryHost != "reg.example.com" {
		t.Errorf("after the start the desired state has the change %d and registry_host %q, want a number greater than %d and reg.example.com", after.Change, after.RegistryHost, before.Change)
	}
	// The same revisions, under other references: nothing a device runs is new.
	if len(after.Apps) != len(before.Apps) || len(after.Apps) == 0 || after.Apps[0].Revision != before.Apps[0].Revision {
		t.Errorf("the apps' revisions changed with the settings: %+v, before %+v", after.Apps, before.Apps)
	}

	restart(frontPublicURL, frontCredentialURL)
	if p := device.Within(nudgePatience); p != nil {
		t.Errorf("a start with the same settings sent the device a message of the type %s", fleetdtest.UserProperty(p, "2"))
	}
	_, raw = desiredOf(t, device, firstApproved)
	var same frontOf
	fleetdtest.Decode(t, raw, &same)
	if same.Change != after.Change {
		t.Errorf("a start with the same settings gave the change %d, want it to stay %d", same.Change, after.Change)
	}
}
