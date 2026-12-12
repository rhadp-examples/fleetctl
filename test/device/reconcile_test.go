package device_test

// How a device comes to hold its desired state: the QM agent asks the fleet
// service for it when it connects, when the fleet service nudges it and at
// its own interval, takes in what it is answered, and names it in its
// inventory, with the operator's changes made by the built fleetctl.

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/broker"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/pki"
	"github.com/txsvc/fleetctl/internal/uplink"
)

// reconcileLimit is how long a device has, from its connection or from a
// nudge, until the fleet service holds an inventory that names the desired
// state the device took in.
const reconcileLimit = 10 * time.Second

// fleetName is the fleet of the tests' devices: every device of deviceType.
const fleetName = "all"

// startCloudWith is startCloud with a fleet service started as cfg says.
func startCloudWith(t *testing.T, cfg fleetdtest.Config) *cloud {
	t.Helper()
	c := newCloudWith(t, cfg)
	c.Listen(t, c.Broker.CA)
	return c
}

// create has the operator create what object describes with `fleetctl <kind>
// create`, from a file.
func (c *cloud) create(t *testing.T, kind string, object map[string]any) {
	t.Helper()
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatalf("encode the %s: %v", kind, err)
	}
	file := filepath.Join(t.TempDir(), kind+".json")
	if err := os.WriteFile(file, raw, 0o644); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}
	c.Fleetctl(t, kind, "create", file)
}

// CreateRelease has the operator create a release of deviceType whose OS
// image has a digest of the character of, with one app.
func (c *cloud) CreateRelease(t *testing.T, name, of string) {
	t.Helper()
	c.create(t, "release", map[string]any{
		"name": name, "device_type": deviceType, "os_image_digest": "sha256:" + strings.Repeat(of, 64),
		"apps": []map[string]any{{
			"name": "gateway", "class": "independent", "activation": "restart",
			"image":        "quay.io/ns/gateway@sha256:" + strings.Repeat(of, 64),
			"config_files": []map[string]any{{"path": "/etc/gateway.conf", "content": "release=" + name + "\n"}},
		}},
	})
}

// CreateFleet has the operator create the fleet of every device of
// deviceType, with a release.
func (c *cloud) CreateFleet(t *testing.T, release string) {
	t.Helper()
	c.create(t, "fleet", map[string]any{"name": fleetName, "device_type": deviceType, "release": release})
}

// takenIn waits until the fleet service holds an inventory of the device
// that names the change number and the update mode of the device's desired
// state as it is now, and returns the device as stored then.
func takenIn(t *testing.T, c *cloud, did string, limit time.Duration) shownDevice {
	t.Helper()
	var stored shownDevice
	eventually(t, limit, func() string {
		stored = c.Stored(t, did)
		if stored.Desired.Change == 0 {
			return "the device has no desired state"
		}
		if stored.Actual["desired_change"] != float64(stored.Desired.Change) || stored.Actual["update_mode"] != stored.Desired.UpdateMode {
			return fmt.Sprintf("the device reports the desired change %v and the update mode %v, want %d and %s, its desired state's",
				stored.Actual["desired_change"], stored.Actual["update_mode"], stored.Desired.Change, stored.Desired.UpdateMode)
		}
		return ""
	})
	return stored
}

// noneDropped fails the test when the fleet service or the QM agent logged
// that it dropped a message.
func noneDropped(t *testing.T, c *cloud, qm *process) {
	t.Helper()
	if dropped := c.Log.With(map[string]any{"event": "message-dropped"}); len(dropped) != 0 {
		t.Errorf("the fleet service dropped messages: %v", dropped)
	}
	if dropped := qm.Events("message-dropped", nil); len(dropped) != 0 {
		t.Errorf("the QM agent dropped messages; its log:\n%s", qm.Log())
	}
}

func TestADeviceTakesItsDesiredStateInOnConnectingAndWithin10sOfEachChange(t *testing.T) {
	c := startCloud(t)
	c.CreateRelease(t, "r1", "a")
	c.CreateRelease(t, "r2", "b")
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c)
	connected := qm.Events("connected", nil)[0].At

	first := takenIn(t, c, d.DID, reconcileLimit)
	if first.Desired.Release == nil || *first.Desired.Release != "r1" {
		t.Fatalf("the device's desired release is %v, want r1", first.Desired.Release)
	}
	if took := first.LastSeen.Sub(connected); took > reconcileLimit {
		t.Errorf("the inventory with the desired state arrived %s after the connection, want within %s", took, reconcileLimit)
	}
	if nudged := qm.Events("nudged", nil); len(nudged) != 0 {
		t.Errorf("the device was nudged %d times before any change, want it to ask by itself on connecting", len(nudged))
	}
	// What it took in is what it keeps, for itself alone.
	var kept struct {
		Change  int64   `json:"change"`
		Release *string `json:"release"`
		OSImage *string `json:"os_image"`
		Apps    []struct {
			Name     string `json:"name"`
			Revision string `json:"revision"`
		} `json:"apps"`
	}
	fleetdtest.Decode(t, d.State(t, "desired.json"), &kept)
	if kept.Change != first.Desired.Change || kept.Release == nil || *kept.Release != "r1" ||
		kept.OSImage == nil || *kept.OSImage != "quay.io/ns/os@sha256:"+strings.Repeat("a", 64) ||
		len(kept.Apps) != 1 || kept.Apps[0].Name != "gateway" || !strings.HasPrefix(kept.Apps[0].Revision, "sha256:") {
		t.Errorf("the device keeps %s as its desired state, want the change %d of the release r1 with its OS image and its app", d.State(t, "desired.json"), first.Desired.Change)
	}

	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r2")
	set := time.Now()
	second := takenIn(t, c, d.DID, reconcileLimit)
	if second.Desired.Change <= first.Desired.Change || second.Desired.Release == nil || *second.Desired.Release != "r2" {
		t.Fatalf("after the fleet's release was set the desired state is the change %d of %v, want a later one than %d of r2",
			second.Desired.Change, second.Desired.Release, first.Desired.Change)
	}
	if took := second.LastSeen.Sub(set); took > reconcileLimit {
		t.Errorf("the inventory with the new change number arrived %s after the change, want within %s", took, reconcileLimit)
	}
	// The device was told: it did not wait for its interval of 15 min.
	nudged := qm.Events("nudged", nil)
	if len(nudged) != 1 {
		t.Fatalf("the device was nudged %d times for one change, want once; its log:\n%s", len(nudged), qm.Log())
	}
	if late := nudged[0].At.Sub(set); late > 2*time.Second {
		t.Errorf("the nudge arrived %s after the change, want within 2 s", late)
	}

	// The update mode is part of what it takes in.
	c.Fleetctl(t, "fleet", "set", fleetName, "--update-mode", "safe")
	third := takenIn(t, c, d.DID, reconcileLimit)
	if third.Desired.UpdateMode != "safe" || third.Actual["update_mode"] != "safe" || third.Desired.Change <= second.Desired.Change {
		t.Errorf("after the update mode was set the device reports %v for the change %v, want safe for a later change than %d",
			third.Actual["update_mode"], third.Actual["desired_change"], second.Desired.Change)
	}
	if got, _ := json.Marshal(third.Actual["changes"]); string(got) != "[]" {
		t.Errorf("the inventory's changes are %s, want none", got)
	}
	noneDropped(t, c, qm)
}

func TestADeviceFindsAChangeAtItsReconcileIntervalWhenNoNudgeArrives(t *testing.T) {
	c := startCloudWith(t, fleetdtest.Config{NoNudges: true})
	c.CreateRelease(t, "r1", "a")
	c.CreateRelease(t, "r2", "b")
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c, "--reconcile-interval-seconds", "3")
	first := takenIn(t, c, d.DID, reconcileLimit)

	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r2")
	set := time.Now()
	want := c.Stored(t, d.DID).Desired.Change
	if want <= first.Desired.Change {
		t.Fatalf("the change of the fleet's release left the desired change at %d", want)
	}
	second := takenIn(t, c, d.DID, 5*time.Second)
	if second.Desired.Change != want {
		t.Fatalf("the device took the change %d in, want %d", second.Desired.Change, want)
	}
	if took := second.LastSeen.Sub(set); took > 5*time.Second {
		t.Errorf("the inventory with the new change number arrived %s after the change, want within 5 s", took)
	}
	if nudged := qm.Events("nudged", nil); len(nudged) != 0 {
		t.Errorf("the device was nudged %d times by a fleet service that sends no nudge", len(nudged))
	}
	noneDropped(t, c, qm)
}

func TestAChangeMadeWhileTheBrokerIsAwayIsStoredAndTakenInOnceTheDeviceConnectsAgain(t *testing.T) {
	c := startCloud(t)
	c.CreateRelease(t, "r1", "a")
	c.CreateRelease(t, "r2", "b")
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")
	first := takenIn(t, c, d.DID, reconcileLimit)

	c.Broker.Stop(t)
	qm.Wait(t, 10*time.Second, "broker-unreachable", nil)
	eventually(t, 10*time.Second, func() string {
		status, raw := c.Service.Do(t, http.MethodGet, "/api/v1/status", c.Service.AdminToken, nil)
		var answer struct {
			Broker string `json:"broker"`
		}
		fleetdtest.Decode(t, raw, &answer)
		if status != http.StatusOK || answer.Broker != "unreachable" {
			return fmt.Sprintf("the fleet service's status is %d %s, want the broker unreachable", status, raw)
		}
		return ""
	})

	// Fleetctl fails the test unless the command exits 0.
	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r2")
	changed := c.Stored(t, d.DID)
	if changed.Desired.Change <= first.Desired.Change || changed.Desired.Release == nil || *changed.Desired.Release != "r2" {
		t.Fatalf("with the broker away the desired state is the change %d of %v, want a later one than %d of r2",
			changed.Desired.Change, changed.Desired.Release, first.Desired.Change)
	}
	if changed.Actual["desired_change"] != float64(first.Desired.Change) {
		t.Fatalf("the device reports the desired change %v with the broker away, want the one before, %d", changed.Actual["desired_change"], first.Desired.Change)
	}

	c.Broker.Start(t)
	again := qm.WaitCount(t, 30*time.Second, 2, "connected", map[string]any{"did": d.DID})[1]
	const limit = 15 * time.Second
	second := takenIn(t, c, d.DID, limit)
	if second.Desired.Change != changed.Desired.Change {
		t.Fatalf("the device took the change %d in, want %d", second.Desired.Change, changed.Desired.Change)
	}
	if took := second.LastSeen.Sub(again.At); took > limit {
		t.Errorf("the inventory with the new change number arrived %s after the device connected again, want within %s", took, limit)
	}
	// The change is not told again: the device asked when it connected.
	time.Sleep(time.Second)
	if nudged := qm.Events("nudged", nil); len(nudged) != 0 {
		t.Errorf("the device was nudged %d times for a change made with the broker away, want none; its log:\n%s", len(nudged), qm.Log())
	}
	if dropped := c.Log.With(map[string]any{"event": "message-dropped"}); len(dropped) != 0 {
		t.Errorf("the fleet service dropped messages: %v", dropped)
	}
}

// fleetStandIn plays the fleet service's side of a device's messages: a
// client of the test's broker under the fleet service's name, which reads
// what the device sends the fleet service and answers as the test says.
type fleetStandIn struct {
	did    string
	client *fleetdtest.Client
	// waiting are the requests and responses of the device that no step of
	// the test has taken yet.
	waiting []uplink.Message
}

// playFleetService connects a stand-in for the fleet service that takes what
// the device did sends from now on. The cloud's own fleet service must not
// answer the device as well: the test stops it.
func playFleetService(t *testing.T, c *cloud, did string) *fleetStandIn {
	t.Helper()
	s := &fleetStandIn{did: did, client: c.Broker.Connect(t, broker.FleetService)}
	s.client.Subscribe(t, did+"/fleet")
	return s
}

// receive reads the device's next message within limit, as the fleet
// service's own mapping reads it, or returns false.
func (s *fleetStandIn) receive(t *testing.T, limit time.Duration) (uplink.Message, bool) {
	t.Helper()
	p := s.client.Within(limit)
	if p == nil {
		return uplink.Message{}, false
	}
	m, err := uplink.Parse(p)
	if err != nil {
		t.Fatalf("the device sent what is no message on %s: %v", p.Topic, err)
	}
	return m, true
}

// await returns the first request or response of the device that want takes,
// among those that wait and those that arrive within limit, and fails the
// test when there is none. Inventories that arrive meanwhile are passed over.
func (s *fleetStandIn) await(t *testing.T, limit time.Duration, what string, want func(uplink.Message) bool) uplink.Message {
	t.Helper()
	for i, m := range s.waiting {
		if want(m) {
			s.waiting = append(s.waiting[:i], s.waiting[i+1:]...)
			return m
		}
	}
	deadline := time.Now().Add(limit)
	for {
		m, ok := s.receive(t, time.Until(deadline))
		if !ok {
			t.Fatalf("the device sent no %s within %s", what, limit)
		}
		switch {
		case m.Type == uplink.Notification:
		case want(m):
			return m
		default:
			s.waiting = append(s.waiting, m)
		}
	}
}

// Inventory returns the first inventory that arrives within limit and that
// want takes, and fails the test when there is none. Requests and responses
// that arrive meanwhile wait for await.
func (s *fleetStandIn) Inventory(t *testing.T, limit time.Duration, what string, want func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(limit)
	var last map[string]any
	for {
		m, ok := s.receive(t, time.Until(deadline))
		if !ok {
			t.Fatalf("the device sent no inventory %s within %s; its last one: %v", what, limit, last)
		}
		if m.Type != uplink.Notification {
			s.waiting = append(s.waiting, m)
			continue
		}
		if m.Source != uplink.Device(s.did, uplink.ResourceInventory) || m.Sink != uplink.Fleet(uplink.ResourceResponse) {
			t.Fatalf("the device sent a notification from %s to %s, want its inventory", m.Source, m.Sink)
		}
		last = nil
		fleetdtest.Decode(t, m.Payload, &last)
		if want(last) {
			return last
		}
	}
}

// send publishes m as the fleet service's own mapping writes it.
func (s *fleetStandIn) send(t *testing.T, m uplink.Message) {
	t.Helper()
	p, err := m.Publication()
	if err != nil {
		t.Fatalf("the message from %s to %s cannot be sent: %v", m.Source, m.Sink, err)
	}
	s.client.Publish(t, p)
}

// Nudge sends the device a nudge and returns the device's request for its
// desired state that follows. The device has to acknowledge the nudge within
// a second, and to ask with a limit of 5 s.
func (s *fleetStandIn) Nudge(t *testing.T) uplink.Message {
	t.Helper()
	nudge := uplink.NewRequest(uplink.Fleet(uplink.ResourceResponse), uplink.Device(s.did, 1), 300*time.Second, nil)
	s.send(t, nudge)
	sent := time.Now()
	ack := s.await(t, 2*time.Second, "response to the nudge", func(m uplink.Message) bool {
		return m.Type == uplink.Response && m.RequestID == nudge.ID
	})
	if took := time.Since(sent); took > time.Second {
		t.Errorf("the device acknowledged the nudge after %s, want within 1 s", took)
	}
	if ack.Source != uplink.Device(s.did, 1) || ack.Sink != nudge.Source || ack.Status != 0 {
		t.Errorf("the nudge's response is from %s to %s with the status %d, want from the device's method 1 to the fleet service with none", ack.Source, ack.Sink, ack.Status)
	}
	request := s.await(t, 5*time.Second, "request for its desired state", func(m uplink.Message) bool {
		return m.Type == uplink.Request && m.Sink == uplink.Fleet(1)
	})
	if request.Source != uplink.Device(s.did, uplink.ResourceResponse) || request.TTL != 5*time.Second {
		t.Errorf("the request is from %s and lives %s, want from the device's resource 0 with 5 s", request.Source, request.TTL)
	}
	return request
}

// desiredStatePayload is a desired state as the fleet service answers one,
// under the change number change.
func desiredStatePayload(change int64, mode string) map[string]any {
	return map[string]any{
		"change": change, "release": "r7", "update_mode": mode,
		"os_image": "quay.io/ns/os@sha256:" + strings.Repeat("7", 64),
		"apps": []any{map[string]any{
			"name": "gateway", "class": "independent", "activation": "restart", "min_os_version": nil,
			"image":         "quay.io/ns/gateway@sha256:" + strings.Repeat("7", 64),
			"config_files":  []any{map[string]any{"path": "/etc/gateway.conf", "content": "level=7\n"}},
			"revision":      "sha256:" + strings.Repeat("8", 64),
			"config_digest": "sha256:" + strings.Repeat("9", 64),
		}},
	}
}

// without is the desired state payload without one of its keys.
func without(payload map[string]any, key string) map[string]any {
	less := map[string]any{}
	for k, v := range payload {
		if k != key {
			less[k] = v
		}
	}
	return less
}

// encoded is v as JSON.
func encoded(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("encode %v: %v", v, err)
	}
	return raw
}

func TestADeviceKeepsItsDesiredStateAndSaysSoWhenTheAnswerIsNoneItCanTakeIn(t *testing.T) {
	c := startCloud(t)
	c.CreateRelease(t, "r1", "a")
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c)
	held := takenIn(t, c, d.DID, reconcileLimit).Desired.Change
	keptBefore := string(d.State(t, "desired.json"))

	// From here on the test answers the device in the fleet service's place.
	fleet := playFleetService(t, c, d.DID)
	c.Service.Stop(t)
	failedEntry := []any{map[string]any{"kind": "desired-state", "state": "Failed", "reason": "invalid-desired-state"}}

	fleet.send(t, fleet.Nudge(t).Respond([]byte(`{"change": "x"}`)))
	failed := fleet.Inventory(t, reconcileLimit, "that says the desired state failed", func(inventory map[string]any) bool {
		return !reflect.DeepEqual(inventory["changes"], []any{})
	})
	if !reflect.DeepEqual(failed["changes"], failedEntry) {
		t.Errorf("the inventory's changes are %v, want %v", failed["changes"], failedEntry)
	}
	if failed["desired_change"] != float64(held) || failed["update_mode"] != "automatic" || failed["did"] != d.DID {
		t.Errorf("the inventory names the desired change %v and the update mode %v, want what the device held, %d and automatic", failed["desired_change"], failed["update_mode"], held)
	}

	// Whatever is not the whole shape is none: each is said in the log, and
	// nothing of it is taken in.
	good := desiredStatePayload(held+7, "safe")
	refused := 1
	for _, tt := range answersThatAreNoDesiredState(t, held+7) {
		t.Run(tt.name, func(t *testing.T) {
			fleet.send(t, fleet.Nudge(t).Respond(tt.payload))
			refused++
			qm.WaitCount(t, 5*time.Second, refused, "invalid-desired-state", nil)
		})
	}
	if kept := string(d.State(t, "desired.json")); kept != keptBefore {
		t.Errorf("the device keeps %s after answers it cannot take in, want what it kept before, %s", kept, keptBefore)
	}
	if said := qm.Events("desired-state-unavailable", nil); len(said) != 0 {
		t.Errorf("the device called an answer it cannot read unavailable: %v", said)
	}

	// A desired state it can read is taken in, and the failure is over.
	fleet.send(t, fleet.Nudge(t).Respond(encoded(t, good)))
	taken := fleet.Inventory(t, reconcileLimit, "that names the new desired state", func(inventory map[string]any) bool {
		return inventory["desired_change"] == float64(held+7)
	})
	if !reflect.DeepEqual(taken["changes"], []any{}) || taken["update_mode"] != "safe" {
		t.Errorf("the inventory after a good answer has the changes %v and the update mode %v, want none and safe", taken["changes"], taken["update_mode"])
	}
	var kept map[string]any
	fleetdtest.Decode(t, d.State(t, "desired.json"), &kept)
	var want map[string]any
	fleetdtest.Decode(t, encoded(t, good), &want)
	if !reflect.DeepEqual(kept, want) {
		t.Errorf("the device keeps %v as its desired state, want the one it was answered, %v", kept, want)
	}

	// An answer that says the request failed, and no answer within 5 s, are
	// each said in the log and change nothing.
	fleet.send(t, fleet.Nudge(t).Fail(13))
	qm.Wait(t, 5*time.Second, "desired-state-unavailable", nil)

	unanswered := fleet.Nudge(t)
	asked := time.Now()
	second := qm.WaitCount(t, 8*time.Second, 2, "desired-state-unavailable", nil)[1]
	if waited := second.At.Sub(asked); waited < 4*time.Second || waited > 7*time.Second {
		t.Errorf("the device gave the request up after %s, want after its limit of 5 s", waited)
	}
	for _, line := range qm.Events("desired-state-unavailable", nil) {
		if line.Fields["level"] != "warn" || line.Fields["reason"] == nil {
			t.Errorf("the line %s, want the level warn and a reason", line.Text)
		}
	}
	// An answer that comes after the limit is none: the device sees it and
	// drops it.
	fleet.send(t, unanswered.Respond(encoded(t, desiredStatePayload(held+8, "automatic"))))
	qm.Wait(t, 5*time.Second, "message-dropped", nil)
	fleetdtest.Decode(t, d.State(t, "desired.json"), &kept)
	if !reflect.DeepEqual(kept, want) {
		t.Errorf("the device keeps %v after an answer that failed, one that did not come and one that came late, want %v", kept, want)
	}

	// The next nudge is the next try.
	fleet.send(t, fleet.Nudge(t).Respond(encoded(t, desiredStatePayload(held+9, "automatic"))))
	last := fleet.Inventory(t, reconcileLimit, "that names the desired state of the next try", func(inventory map[string]any) bool {
		return inventory["desired_change"] == float64(held+9)
	})
	if !reflect.DeepEqual(last["changes"], []any{}) || last["update_mode"] != "automatic" {
		t.Errorf("the inventory after the next try has the changes %v and the update mode %v, want none and automatic", last["changes"], last["update_mode"])
	}
}

// noDesiredState is an answer a device cannot take in, and what is wrong
// with it.
type noDesiredState struct {
	name    string
	payload []byte
}

// answersThatAreNoDesiredState are answers that are not the whole shape of
// a desired state, each but for one thing the desired state of the change
// numbered change.
func answersThatAreNoDesiredState(t *testing.T, change int64) []noDesiredState {
	t.Helper()
	good := desiredStatePayload(change, "safe")
	wrongApp := desiredStatePayload(change, "safe")
	wrongApp["apps"].([]any)[0].(map[string]any)["revision"] = 7
	extraInApp := desiredStatePayload(change, "safe")
	extraInApp["apps"].([]any)[0].(map[string]any)["priority"] = "high"
	unknownKey := desiredStatePayload(change, "safe")
	unknownKey["force"] = true
	return []noDesiredState{
		{"no JSON", []byte(`{"change": 1`)},
		{"no payload", nil},
		{"an array", []byte(`[]`)},
		{"a key it does not know", encoded(t, unknownKey)},
		{"no apps", encoded(t, without(good, "apps"))},
		{"no OS image, where null says none", encoded(t, without(good, "os_image"))},
		{"an update mode that is none", encoded(t, desiredStatePayload(change, "manual"))},
		{"a negative change number", encoded(t, desiredStatePayload(-1, "safe"))},
		{"an app whose revision is no string", encoded(t, wrongApp)},
		{"an app with a key it does not know", encoded(t, extraInApp)},
	}
}

// shownTakenIn waits, at most limit, until `fleetctl device show` prints the
// device with an inventory that names the change number of its desired state,
// and returns what it printed then: what the operator sees, where takenIn
// reads the fleet service itself.
func shownTakenIn(t *testing.T, c *cloud, did string, limit time.Duration) shownDevice {
	t.Helper()
	var shown shownDevice
	eventually(t, limit, func() string {
		shown = c.Show(t, did)
		if shown.Desired.Change == 0 || shown.Actual["desired_change"] != float64(shown.Desired.Change) {
			return fmt.Sprintf("fleetctl device show prints the desired change %d and the reported one %v, want them equal",
				shown.Desired.Change, shown.Actual["desired_change"])
		}
		return ""
	})
	return shown
}

// The whole way of a change, with nothing of it played: the operator sets a
// fleet up with the built fleetctl, the device's three programs enroll,
// connect and report through the broker, the operator gives the fleet another
// release, and the device has taken it in when the operator looks, and
// answers when the operator tells it to update now.
func TestAnOperatorChangesAFleetsReleaseAndSeesTheDeviceTakeTheChangeIn(t *testing.T) {
	c := startCloud(t)
	c.CreateRelease(t, "r1", "a")
	c.CreateRelease(t, "r2", "b")
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c)

	first := shownTakenIn(t, c, d.DID, reconcileLimit)
	osPart, _ := first.Actual["os"].(map[string]any)
	booted, _ := osPart["booted"].(map[string]any)
	if first.State != "Online" || booted["digest"] != bootedDigest || first.Actual["qm"] != "Running" {
		t.Errorf("fleetctl device show prints the state %s, the booted digest %v and qm %v, want Online, %s and Running",
			first.State, booted["digest"], first.Actual["qm"], bootedDigest)
	}
	if first.Desired.Release == nil || *first.Desired.Release != "r1" {
		t.Fatalf("the device's desired release is %v, want r1", first.Desired.Release)
	}

	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r2")
	second := shownTakenIn(t, c, d.DID, reconcileLimit)
	if second.Desired.Change <= first.Desired.Change || second.Desired.Release == nil || *second.Desired.Release != "r2" {
		t.Errorf("after fleet set, fleetctl device show prints the change %d of %v, want a later one than %d of r2",
			second.Desired.Change, second.Desired.Release, first.Desired.Change)
	}

	nudges, _ := c.UpdateNow(t, "device", d.DID)
	if len(nudges) != 1 || nudges[0] != (nudgeOutcome{d.DID, "Acknowledged"}) {
		t.Errorf("fleetctl device update --now printed the nudges %v, want %s Acknowledged alone", nudges, d.DID)
	}
	if status := c.Status(t); status.Broker != "connected" || status.Devices.Online != 1 || status.Devices.Offline != 0 || status.Devices.Enrolled != 0 {
		t.Errorf("fleetctl status prints %+v, want the broker connected and one device, online", status)
	}
	noneDropped(t, c, qm)
}

// deafBroker stands between a device and the cloud's broker and keeps the
// first SUBSCRIBE the device sends to itself: the broker never has it, and
// the device never has an acknowledgement. Everything else passes, in both
// directions, as it was sent.
type deafBroker struct {
	// Addr is where it listens, 127.0.0.1:<port>.
	Addr string

	mu         sync.Mutex
	kept       bool
	subscribes int
}

// Subscribes is how many SUBSCRIBE packets the device has sent, the one that
// was kept included.
func (b *deafBroker) Subscribes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.subscribes
}

// keep counts a SUBSCRIBE of the device and says whether it is the one to
// keep: the first.
func (b *deafBroker) keep() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subscribes++
	if b.kept {
		return false
	}
	b.kept = true
	return true
}

// startDeafBroker starts a deafBroker for the device did before the cloud's
// broker. It ends a device's TLS session with a server certificate under the
// cloud's CA and begins one of its own with the broker, as the device: with
// a client certificate for did that the test issues under the same CA.
func startDeafBroker(t *testing.T, c *cloud, did string) *deafBroker {
	t.Helper()
	server, err := pki.NewServerCert(c.Broker.CA, time.Now(), nil, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make the server certificate of the broker in between: %v", err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{server.Cert.Raw}, PrivateKey: server.Key}},
	})
	if err != nil {
		t.Fatalf("listen as the broker in between: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	asDevice := c.Broker.ClientTLS(c.Broker.ClientCert(t, did))
	b := &deafBroker{Addr: ln.Addr().String()}
	go func() {
		for {
			device, err := ln.Accept()
			if err != nil {
				return
			}
			go b.pass(device, c.Broker.Addr, asDevice)
		}
	}()
	return b
}

// pass carries one connection of the device to the broker at addr and back
// until either side ends it.
func (b *deafBroker) pass(device net.Conn, addr string, asDevice *tls.Config) {
	defer device.Close()
	upstream, err := tls.Dial("tcp", addr, asDevice)
	if err != nil {
		return
	}
	defer upstream.Close()
	go func() {
		_, _ = io.Copy(device, upstream)
		_ = device.Close()
	}()
	const subscribe = 8
	from := bufio.NewReader(device)
	for {
		// An MQTT packet: its type in the upper half of the first byte, the
		// length of the rest in up to four bytes of seven bits each, then
		// the rest.
		first, err := from.ReadByte()
		if err != nil {
			return
		}
		packet := []byte{first}
		length := 0
		for shift := 0; ; shift += 7 {
			digit, err := from.ReadByte()
			if err != nil || shift > 21 {
				return
			}
			packet = append(packet, digit)
			length |= int(digit&0x7f) << shift
			if digit&0x80 == 0 {
				break
			}
		}
		rest := make([]byte, length)
		if _, err := io.ReadFull(from, rest); err != nil {
			return
		}
		if first>>4 == subscribe && b.keep() {
			continue
		}
		if _, err := upstream.Write(append(packet, rest...)); err != nil {
			return
		}
	}
}

// A subscription the broker never acknowledges must not leave the device
// deaf on a connection it counts as good: every answer to its requests and
// every nudge would be lost there until something else ended the connection.
func TestADeviceWhoseSubscriptionWasNeverAcknowledgedSubscribesAgainAndTakesItsDesiredStateIn(t *testing.T) {
	c := startCloud(t)
	c.CreateRelease(t, "r1", "a")
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c)
	takenIn(t, c, d.DID, reconcileLimit)
	if code := qm.Stop(t); code != 0 {
		t.Fatalf("the QM agent ended on SIGTERM with the exit code %d, want 0", code)
	}

	deaf := startDeafBroker(t, c, d.DID)
	if err := os.WriteFile(filepath.Join(d.StateDir, "broker"), []byte("tls://"+deaf.Addr+"\n"), 0o600); err != nil {
		t.Fatalf("replace the stored address of the broker: %v", err)
	}
	again := d.StartQM(t)
	connected := again.Wait(t, restartLimit, "connected", map[string]any{"did": d.DID})
	// The 5 s the broker has to take the subscription.
	unheard := again.Wait(t, 10*time.Second, "desired-state-unavailable", map[string]any{"did": d.DID})
	if deaf.Subscribes() != 1 {
		t.Fatalf("the device sent %d SUBSCRIBE packets before it gave the first up, want 1", deaf.Subscribes())
	}

	// With the next try the broker has the subscription, and the device its
	// answer: 5 s for the try and 5 s for the answer are the most it takes.
	taken := again.Wait(t, 15*time.Second, "desired-state-taken", map[string]any{"did": d.DID})
	if took := taken.At.Sub(unheard.At); took > 15*time.Second {
		t.Errorf("the device took its desired state in %s after it gave the subscription up, want within 15 s", took)
	}
	if n := deaf.Subscribes(); n < 2 {
		t.Errorf("the device sent %d SUBSCRIBE packets, want a second one after the first was not acknowledged; connected at %s, its log:\n%s",
			n, connected.At.Format(time.RFC3339), again.Log())
	}
	// And it hears what the fleet service sends it from then on.
	c.CreateRelease(t, "r2", "b")
	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r2")
	again.Wait(t, reconcileLimit, "nudged", map[string]any{"did": d.DID})
	// One connection replaced the one it could not listen on, and holds.
	if n := len(again.Events("connected", nil)); n != 2 {
		t.Errorf("the device logged connected %d times, want 2: the connection it gave up and the one after it; its log:\n%s", n, again.Log())
	}
}
