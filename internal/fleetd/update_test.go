package fleetd_test

// An update on demand: an operator has the fleet service nudge one device,
// or every member of a fleet, and is answered what became of each nudge. The
// devices' side is played by clients of the test's broker.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
)

// promptly is how long an update on demand may take beyond the time it has
// to wait for: the nudges' way to the broker and the responses' way back.
const promptly = 1500 * time.Millisecond

// nudgeOutcome is one device of the answer of an update on demand.
type nudgeOutcome struct {
	DID   string `json:"did"`
	State string `json:"state"`
}

// updateNow posts an update on demand to path with token and body, nil for
// none, and returns the nudges of the answer, which must be 200 and an
// object of nudges alone, and how long the answer took.
func updateNow(t *testing.T, svc *fleetdtest.Service, path, token string, body any) ([]nudgeOutcome, time.Duration) {
	t.Helper()
	began := time.Now()
	status, raw := svc.Do(t, http.MethodPost, path, token, body)
	took := time.Since(began)
	if status != http.StatusOK {
		t.Fatalf("POST %s with %v: status %d, want 200: %s", path, body, status, raw)
	}
	var keys map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &keys)
	var answer struct {
		Nudges []nudgeOutcome `json:"nudges"`
	}
	fleetdtest.Decode(t, raw, &answer)
	if len(keys) != 1 || answer.Nudges == nil {
		t.Fatalf("POST %s answered %s, want an object of nudges alone, an array", path, raw)
	}
	return answer.Nudges, took
}

// devicePath and fleetPath are the paths of an update on demand of a device
// and of a fleet.
func devicePath(did string) string           { return "/api/v1/devices/" + did + "/update" }
func fleetPath(name string) string           { return "/api/v1/fleets/" + name + "/update" }
func outcome(did, state string) nudgeOutcome { return nudgeOutcome{DID: did, State: state} }

// audited returns the resources of the audit log's entries of action, newest
// first.
func audited(t *testing.T, svc *fleetdtest.Service, action string) []string {
	t.Helper()
	var page struct {
		Items []struct {
			Action   string `json:"action"`
			Resource string `json:"resource"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/audit?limit=1000", nil, http.StatusOK), &page)
	resources := []string{}
	for _, e := range page.Items {
		if e.Action == action {
			resources = append(resources, e.Resource)
		}
	}
	return resources
}

// auditCount is how many entries the audit log holds.
func auditCount(t *testing.T, svc *fleetdtest.Service) int {
	t.Helper()
	var page struct {
		Items []json.RawMessage `json:"items"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/audit?limit=1000", nil, http.StatusOK), &page)
	return len(page.Items)
}

// nextNudge returns the next nudge the broker sends the client, a device's,
// within limit, and fails the test when there is none.
func nextNudge(t *testing.T, client *fleetdtest.Client, limit time.Duration) *paho.Publish {
	t.Helper()
	p := client.Next(t, limit)
	if !fleetdtest.IsNudge(p, client.CommonName) {
		t.Fatalf("%s was sent a message of the type %s on %s, want a nudge", client.CommonName, fleetdtest.UserProperty(p, "2"), p.Topic)
	}
	return p
}

// expiry is the seconds the publication p lives, 0 for one that does not
// say.
func expiry(p *paho.Publish) uint32 {
	if p.Properties == nil || p.Properties.MessageExpiry == nil {
		return 0
	}
	return *p.Properties.MessageExpiry
}

// watchFleetSide connects a client with the fleet service's name that is
// sent everything the fleet service sends any device.
func watchFleetSide(t *testing.T, b *fleetdtest.Broker) *fleetdtest.Client {
	t.Helper()
	watch := b.Connect(t, broker.FleetService)
	watch.Subscribe(t, "fleet/+")
	return watch
}

// expectNoneSent fails the test when the fleet service sent a device
// anything in the half second after what the test did.
func expectNoneSent(t *testing.T, watch *fleetdtest.Client, after string) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		p := watch.Within(time.Until(deadline))
		if p == nil {
			return
		}
		// The list of the devices, which the broker keeps on a topic the
		// watch's filter takes in, is for the broker.
		if p.Topic != broker.ListTopic {
			t.Errorf("%s the fleet service sent a message of the type %s on %s, want nothing", after, fleetdtest.UserProperty(p, "2"), p.Topic)
		}
	}
}

// startForUpdates starts a broker and a fleet service that sends no nudge of
// its own, enrolls firstApproved, gives it a desired state and a report, and
// connects a client with the device's certificate, subscribed to what the
// fleet service sends the device.
func startForUpdates(t *testing.T) (*fleetdtest.Broker, *fleetdtest.Service, *fleetdtest.Client) {
	t.Helper()
	b, svc, device := startWithDevice(t, fleetdtest.Config{NoNudges: true})
	createRelease(t, svc, "r1", osDigest("a"))
	mustDo(t, svc, http.MethodPut, "/api/v1/devices/"+firstApproved+"/override", map[string]any{"release": "r1"}, http.StatusOK)
	device.Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(report(firstApproved))))
	waitForReport(t, svc, firstApproved, report(firstApproved))
	device.Subscribe(t, "fleet/"+firstApproved)
	return b, svc, device
}

func TestUpdatingADeviceOnDemandNudgesItWithTheTimeToLiveGivenAndSaysWhatBecameOfTheNudge(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	_, svc, device := startForUpdates(t)
	before := showDevice(t, svc, firstApproved)
	unchanged := func(after string) {
		t.Helper()
		if now := showDevice(t, svc, firstApproved); string(now.raw) != string(before.raw) {
			t.Errorf("%s the device is shown as\n%s\nwant it unchanged,\n%s", after, now.raw, before.raw)
		}
	}
	// update posts an update of the device in the background, and returns
	// where its answer arrives; nothing arrives of a request that failed the
	// test.
	type answered struct {
		nudges []nudgeOutcome
		took   time.Duration
	}
	update := func(body any) <-chan answered {
		done := make(chan answered, 1)
		go func() {
			defer close(done)
			nudges, took := updateNow(t, svc, devicePath(firstApproved), svc.AdminToken, body)
			done <- answered{nudges, took}
		}()
		return done
	}
	expect := func(got answered, state string, least, most time.Duration, when string) {
		t.Helper()
		if want := []nudgeOutcome{outcome(firstApproved, state)}; !reflect.DeepEqual(got.nudges, want) {
			t.Errorf("%s: the nudges are %v, want %v", when, got.nudges, want)
		}
		if got.took < least || got.took > most {
			t.Errorf("%s: the answer took %s, want between %s and %s", when, got.took, least, most)
		}
	}

	// Without a body the nudge lives 300 s, and a device that answers at
	// once is acknowledged at once.
	done := update(nil)
	nudge := nextNudge(t, device, nudgePatience)
	if got := expiry(nudge); got < 299 || got > 300 {
		t.Errorf("a nudge without a time-to-live given expires after %d s, want 300", got)
	}
	for key, want := range map[string]string{"uP": "1", "3": "//fleet/1/1/0", "5": "CS4"} {
		if got := fleetdtest.UserProperty(nudge, key); got != want {
			t.Errorf("the nudge's property %s is %q, want %q", key, got, want)
		}
	}
	device.Publish(t, fleetdtest.NudgeResponse(nudge))
	expect(<-done, "Acknowledged", 0, promptly, "answered at once")
	if got, want := audited(t, svc, "device.update"), []string{"devices/" + firstApproved}; !reflect.DeepEqual(got, want) {
		t.Errorf("the audit log holds device.update for %v, want %v", got, want)
	}
	unchanged("after an acknowledged nudge")

	// A response within the time-to-live is the acknowledgement, and ends
	// the wait.
	done = update(map[string]any{"ttl_seconds": 5, "wait_seconds": 10})
	nudge = nextNudge(t, device, nudgePatience)
	if got := expiry(nudge); got < 4 || got > 5 {
		t.Errorf("a nudge of 5 s expires after %d s, want 5", got)
	}
	time.Sleep(time.Second)
	device.Publish(t, fleetdtest.NudgeResponse(nudge))
	expect(<-done, "Acknowledged", time.Second, time.Second+promptly, "answered after 1 s of 5 s")
	unchanged("after a nudge acknowledged late in its time")

	// Without a response the nudge expires when its time-to-live ends, which
	// ends the wait too.
	done = update(map[string]any{"ttl_seconds": 1, "wait_seconds": 3})
	silent := nextNudge(t, device, nudgePatience)
	expect(<-done, "Expired", time.Second, time.Second+promptly, "not answered in 1 s")
	unchanged("after an expired nudge")

	// A response after that changes nothing: nothing waits for it.
	if dropped := log.With(map[string]any{"event": "message-dropped"}); len(dropped) != 0 {
		t.Fatalf("the fleet service dropped %v before any late response", dropped)
	}
	device.Publish(t, fleetdtest.NudgeResponse(silent))
	if line := waitForDrops(t, log, 1)[0]; line["reason"] != "unexpected-type" || line["topic"] != firstApproved+"/fleet" {
		t.Errorf("the late response was dropped as %v, want for unexpected-type on %s/fleet", line, firstApproved)
	}
	unchanged("after a response to an expired nudge")

	// A nudge that is neither acknowledged nor expired when the wait ends is
	// on its way still.
	done = update(map[string]any{"ttl_seconds": 60, "wait_seconds": 1})
	pending := nextNudge(t, device, nudgePatience)
	expect(<-done, "Sent", time.Second, time.Second+promptly, "not answered in a wait of 1 s of 60 s")
	unchanged("after a nudge that is on its way")
	// Its response may still come, and is taken without a word.
	device.Publish(t, fleetdtest.NudgeResponse(pending))
	time.Sleep(300 * time.Millisecond)
	if dropped := log.With(map[string]any{"event": "message-dropped"}); len(dropped) != 1 {
		t.Errorf("the fleet service dropped %v, want the response to the nudge that had expired alone", dropped)
	}
	if got := audited(t, svc, "device.update"); len(got) != 4 {
		t.Errorf("the audit log holds %d entries device.update, want one for each of the 4 updates", len(got))
	}
}

func TestUpdatingAFleetOnDemandNudgesEveryMemberAndListsEachInTheOrderOfTheDIDs(t *testing.T) {
	b, svc, first := startWithDevice(t, fleetdtest.Config{NoNudges: true})
	approve(t, svc, secondApproved)
	approve(t, svc, thirdApproved)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "empty", "device_type": "demo-a", "selector": map[string]string{"role": "none"},
	}, http.StatusCreated)
	// Two members answer their nudges; the third is not connected.
	firstNudged := first.AnswerNudges(t, 0)
	secondNudged := b.Connect(t, secondApproved).AnswerNudges(t, 0)

	nudges, took := updateNow(t, svc, fleetPath("f"), svc.AdminToken, map[string]any{"ttl_seconds": 2, "wait_seconds": 5})
	want := []nudgeOutcome{
		outcome(secondApproved, "Acknowledged"), outcome(thirdApproved, "Expired"), outcome(firstApproved, "Acknowledged"),
	}
	if !reflect.DeepEqual(nudges, want) {
		t.Errorf("the nudges are %v, want %v", nudges, want)
	}
	if took < 2*time.Second || took > 2*time.Second+promptly {
		t.Errorf("the answer took %s, want about 2 s: until the nudge nobody answers expired", took)
	}
	if firstNudged() != 1 || secondNudged() != 1 {
		t.Errorf("the members were nudged %d and %d times, want once each", firstNudged(), secondNudged())
	}
	if got, want := audited(t, svc, "fleet.update"), []string{"fleets/f"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the audit log holds fleet.update for %v, want %v", got, want)
	}

	// A fleet without members has nobody to nudge.
	if nudges, took := updateNow(t, svc, fleetPath("empty"), svc.AdminToken, nil); len(nudges) != 0 || took > promptly {
		t.Errorf("a fleet without members answered %v after %s, want no nudges at once", nudges, took)
	}
	if firstNudged() != 1 || secondNudged() != 1 {
		t.Errorf("the devices of another fleet were nudged: %d and %d nudges, want 1 each", firstNudged(), secondNudged())
	}
}

func TestAnUpdateOnDemandWhileTheBrokerIsAwayListsEveryDeviceAsExpiredWithoutWaiting(t *testing.T) {
	b, svc, _ := startWithDevice(t, fleetdtest.Config{NoNudges: true, BrokerRetryCap: 2 * time.Second})
	approve(t, svc, secondApproved)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)

	b.Stop(t)
	deadline := time.Now().Add(5 * time.Second)
	for readStatus(t, svc).Broker != "unreachable" {
		if time.Now().After(deadline) {
			t.Fatal("the status still says the broker is connected 5 s after it was stopped")
		}
		time.Sleep(10 * time.Millisecond)
	}

	nudges, took := updateNow(t, svc, fleetPath("f"), svc.AdminToken, nil)
	if want := []nudgeOutcome{outcome(secondApproved, "Expired"), outcome(firstApproved, "Expired")}; !reflect.DeepEqual(nudges, want) {
		t.Errorf("the fleet's nudges are %v, want %v", nudges, want)
	}
	if took > time.Second {
		t.Errorf("the fleet's answer took %s, want within 1 s", took)
	}
	nudges, took = updateNow(t, svc, devicePath(firstApproved), svc.AdminToken, map[string]any{"ttl_seconds": 60, "wait_seconds": 60})
	if want := []nudgeOutcome{outcome(firstApproved, "Expired")}; !reflect.DeepEqual(nudges, want) {
		t.Errorf("the device's nudges are %v, want %v", nudges, want)
	}
	if took > time.Second {
		t.Errorf("the device's answer took %s, want within 1 s", took)
	}
}

func TestAnUpdateOnDemandOfAFleetServiceWithoutABrokerListsEveryDeviceAsExpired(t *testing.T) {
	// Not set at all, whatever the environment of the test run holds.
	t.Setenv(fleetd.BrokerURLEnv, "")
	if err := os.Unsetenv(fleetd.BrokerURLEnv); err != nil {
		t.Fatalf("unset %s: %v", fleetd.BrokerURLEnv, err)
	}
	svc := fleetdtest.Start(t)
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)

	for _, path := range []string{devicePath(firstApproved), fleetPath("f")} {
		nudges, took := updateNow(t, svc, path, svc.AdminToken, nil)
		if want := []nudgeOutcome{outcome(firstApproved, "Expired")}; !reflect.DeepEqual(nudges, want) || took > time.Second {
			t.Errorf("POST %s answered %v after %s, want %v within 1 s", path, nudges, took, want)
		}
	}
}

func TestAnUpdateOnDemandListsADeviceWhoseNudgeTheBrokerRefusedAsExpiredWithoutWaiting(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	b := startRefusingBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b.Broker, NoNudges: true})
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	approve(t, svc, secondApproved)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)
	deadline := time.Now().Add(listPatience)
	for readStatus(t, svc).Broker != "connected" {
		if time.Now().After(deadline) {
			t.Fatalf("the status does not say connected %s after the fleet service was started", listPatience)
		}
		time.Sleep(10 * time.Millisecond)
	}
	firstNudged := b.Connect(t, firstApproved).AnswerNudges(t, 0)
	second := b.Connect(t, secondApproved)
	second.Subscribe(t, "fleet/"+secondApproved)
	b.refusePublications("fleet/" + secondApproved)

	// Neither the time-to-live nor the wait is waited for: one nudge is
	// acknowledged, and the other never left.
	nudges, took := updateNow(t, svc, fleetPath("f"), svc.AdminToken, map[string]any{"ttl_seconds": 60, "wait_seconds": 30})
	if want := []nudgeOutcome{outcome(secondApproved, "Expired"), outcome(firstApproved, "Acknowledged")}; !reflect.DeepEqual(nudges, want) {
		t.Errorf("the nudges are %v, want %v", nudges, want)
	}
	if took > promptly {
		t.Errorf("the answer took %s, want it at once: no nudge is on its way", took)
	}
	if firstNudged() != 1 {
		t.Errorf("the device whose nudge the broker took was nudged %d times, want once", firstNudged())
	}
	if p := second.Within(300 * time.Millisecond); p != nil {
		t.Errorf("the device whose nudge the broker refused was sent a message on %s", p.Topic)
	}
	notSent := log.With(map[string]any{"event": "message-not-sent"})
	if len(notSent) != 1 || notSent[0]["topic"] != "fleet/"+secondApproved || notSent[0]["error"] == nil || notSent[0]["broker"] != b.URL {
		t.Errorf("the log holds the lines message-not-sent %v, want one for fleet/%s with the broker's refusal", notSent, secondApproved)
	}
	// The refusal is of the one message, not of the connection.
	if lost := log.With(map[string]any{"event": "broker-unreachable"}); len(lost) != 0 || readStatus(t, svc).Broker != "connected" {
		t.Errorf("the connection did not stay up over the refused nudge: %v", lost)
	}
}

func TestAnUpdateOnDemandWhoseDeviceOrFleetTheDatabaseDoesNotGiveAnswersInternalAndNudgesNobody(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	b, svc, _ := startForUpdates(t)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)
	watch := watchFleetSide(t, b)

	tests := []struct {
		name, lost, path string
	}{
		{"the device", "devices", devicePath(firstApproved)},
		{"the fleet", "fleets", fleetPath("f")},
		{"the members of the fleet", "devices", fleetPath("f")},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restore := loseTable(t, svc, tt.lost)
			status, raw := svc.Do(t, http.MethodPost, tt.path, svc.AdminToken, map[string]any{"ttl_seconds": 5, "wait_seconds": 1})
			restore()
			e := fleetdtest.DecodeError(t, raw)
			if status != http.StatusInternalServerError || e.Error.ErrorType != "internal" || e.Error.Message != "internal server error" {
				t.Errorf("POST %s: status %d, error type %q, message %q; want 500 internal and nothing of the database",
					tt.path, status, e.Error.ErrorType, e.Error.Message)
			}
			if failed := log.With(map[string]any{"msg": "update read failed"}); len(failed) != i+1 || failed[i]["error"] == nil {
				t.Errorf("the log holds the lines of failed reads %v, want one more, with the error of the read", failed)
			}
		})
	}
	expectNoneSent(t, watch, "after the updates that failed")
}

func TestUpdatingAFleetOfMoreMembersThanOneReadTakesNudgesEachMemberOnce(t *testing.T) {
	// Not set at all, whatever the environment of the test run holds.
	t.Setenv(fleetd.BrokerURLEnv, "")
	if err := os.Unsetenv(fleetd.BrokerURLEnv); err != nil {
		t.Fatalf("unset %s: %v", fleetd.BrokerURLEnv, err)
	}
	svc := fleetdtest.Start(t)
	createDeviceType(t, svc)
	// Two reads of members and a device beyond them.
	const members = 2001
	want := make([]nudgeOutcome, members)
	for i := range want {
		did := fmt.Sprintf("%032x", i)
		if _, err := svc.Server.Fleets().AddDevice(context.Background(), fleets.Device{DID: did, DeviceType: "demo-a"}); err != nil {
			t.Fatalf("add the device %s: %v", did, err)
		}
		want[i] = outcome(did, "Expired")
	}
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)

	nudges, _ := updateNow(t, svc, fleetPath("f"), svc.AdminToken, nil)
	if len(nudges) != members {
		t.Fatalf("the answer lists %d nudges, want one for each of the %d members", len(nudges), members)
	}
	for i := range want {
		if nudges[i] != want[i] {
			t.Fatalf("the nudge %d of the answer is %v, want %v: each member once, in the order of the DIDs", i, nudges[i], want[i])
		}
	}
}

func TestAnUpdateOnDemandWhoseCallerHangsUpStopsWaitingAndLeavesTheNudgeOnItsWay(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	_, svc, device := startForUpdates(t)

	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, svc.URL+devicePath(firstApproved),
		strings.NewReader(`{"ttl_seconds": 60, "wait_seconds": 60}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+svc.AdminToken)
	hungUp := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		hungUp <- err
	}()
	nudge := nextNudge(t, device, nudgePatience)
	hangUp()
	if err := <-hungUp; err == nil {
		t.Fatal("the update was answered before the caller hung up")
	}

	// The update ends with its caller, long before its wait of 60 s does.
	deadline := time.Now().Add(promptly)
	for len(audited(t, svc, "device.update")) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the update has not ended %s after its caller hung up", promptly)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The nudge is with the device still, and its response is taken without
	// a word, as that of any nudge that is on its way.
	device.Publish(t, fleetdtest.NudgeResponse(nudge))
	time.Sleep(300 * time.Millisecond)
	if dropped := log.With(map[string]any{"event": "message-dropped"}); len(dropped) != 0 {
		t.Errorf("the fleet service dropped %v, want the response to the nudge taken", dropped)
	}
}

func TestAnUpdateOnDemandOfADeviceOrAFleetThatIsNotKnownIsRefusedAndNudgesNobody(t *testing.T) {
	b, svc, _ := startForUpdates(t)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)
	watch := watchFleetSide(t, b)
	before := auditCount(t, svc)

	tests := []struct {
		name, path, errorType, named string
	}{
		{"a DID no device has", devicePath(neverEnrolled), "unknown-device", neverEnrolled},
		{"a value that is no DID", devicePath("nope"), "unknown-device", "nope"},
		{"a name no fleet has", fleetPath("nope"), "unknown-fleet", "nope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, body := range []any{nil, map[string]any{"ttl_seconds": 5, "wait_seconds": 1}} {
				status, raw := svc.Do(t, http.MethodPost, tt.path, svc.AdminToken, body)
				e := fleetdtest.DecodeError(t, raw)
				if status != http.StatusNotFound || e.Error.ErrorType != tt.errorType || !strings.Contains(e.Error.Message, tt.named) {
					t.Errorf("POST %s with %v: status %d, error type %q, message %q; want 404 %s naming %s",
						tt.path, body, status, e.Error.ErrorType, e.Error.Message, tt.errorType, tt.named)
				}
			}
		})
	}
	expectNoneSent(t, watch, "after the refused updates")
	if after := auditCount(t, svc); after != before {
		t.Errorf("the audit log holds %d entries, %d before the refused updates; want no new one", after, before)
	}
}

func TestAnUpdateOnDemandWithTimesOutOfRangeOrAnotherKeyIsRefusedAndNudgesNobody(t *testing.T) {
	_, svc, device := startForUpdates(t)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)
	nudged := device.AnswerNudges(t, 0)
	before := auditCount(t, svc)
	paths := []string{devicePath(firstApproved), fleetPath("f")}

	refused := []struct {
		name, body, field string
	}{
		{"a time-to-live of 0", `{"ttl_seconds": 0}`, "ttl_seconds"},
		{"a negative time-to-live", `{"ttl_seconds": -1}`, "ttl_seconds"},
		{"a time-to-live above a day", `{"ttl_seconds": 86401}`, "ttl_seconds"},
		{"a time-to-live with a fraction", `{"ttl_seconds": 1.5}`, "ttl_seconds"},
		{"a time-to-live that is a string", `{"ttl_seconds": "x"}`, "ttl_seconds"},
		{"a time-to-live that is null", `{"ttl_seconds": null}`, "ttl_seconds"},
		{"a wait of 0", `{"wait_seconds": 0}`, "wait_seconds"},
		{"a wait above 300", `{"wait_seconds": 301}`, "wait_seconds"},
		{"a wait with a fraction", `{"wait_seconds": 2.5}`, "wait_seconds"},
		{"a wait that is a string", `{"wait_seconds": "10"}`, "wait_seconds"},
		{"a wait out of range beside a time-to-live in it", `{"ttl_seconds": 5, "wait_seconds": 301}`, "wait_seconds"},
		{"another key", `{"forced": true}`, "forced"},
		{"another key beside the two", `{"ttl_seconds": 5, "wait_seconds": 1, "now": true}`, "now"},
		{"a body that is no object", `[1]`, "body"},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			for _, path := range paths {
				status, raw := svc.Do(t, http.MethodPost, path, svc.AdminToken, []byte(tt.body))
				e := fleetdtest.DecodeError(t, raw)
				if status != http.StatusBadRequest || e.Error.ErrorType != "invalid-request" || !strings.Contains(e.Error.Message, tt.field) {
					t.Errorf("POST %s with %s: status %d, error type %q, message %q; want 400 invalid-request naming %s",
						path, tt.body, status, e.Error.ErrorType, e.Error.Message, tt.field)
				}
			}
		})
	}
	time.Sleep(300 * time.Millisecond)
	if n := nudged(); n != 0 {
		t.Errorf("the device was nudged %d times by updates that were refused, want never", n)
	}
	if after := auditCount(t, svc); after != before {
		t.Errorf("the audit log holds %d entries, %d before the refused updates; want no new one", after, before)
	}

	// The ends of both ranges are taken.
	accepted := []string{
		`{"ttl_seconds": 1}`, `{"ttl_seconds": 86400}`, `{"wait_seconds": 1}`, `{"wait_seconds": 300}`,
		`{"ttl_seconds": 86400, "wait_seconds": 300}`, `{}`,
	}
	for i, body := range accepted {
		for j, path := range paths {
			nudges, took := updateNow(t, svc, path, svc.AdminToken, []byte(body))
			if want := []nudgeOutcome{outcome(firstApproved, "Acknowledged")}; !reflect.DeepEqual(nudges, want) || took > promptly {
				t.Errorf("POST %s with %s answered %v after %s, want %v at once", path, body, nudges, took, want)
			}
			if want := i*len(paths) + j + 1; nudged() != want {
				t.Errorf("after POST %s with %s the device was nudged %d times, want %d", path, body, nudged(), want)
			}
		}
	}
}

func TestAnUpdateOnDemandIsRefusedWithoutThePermissionToWriteTheDeviceOrTheFleet(t *testing.T) {
	b, svc, device := startForUpdates(t)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)
	watch := watchFleetSide(t, b)
	user := svc.CreateLocalUser(t, "agent")
	token := func(permissions ...string) string { return svc.CreateToken(t, user, permissions...) }

	refused := []struct {
		path, permissions, token string
	}{
		{devicePath(firstApproved), "devices:read", token("devices:read")},
		{devicePath(firstApproved), "every permission of the fleets", token("devices:read", "fleets:read", "fleets:write")},
		{fleetPath("f"), "fleets:read", token("fleets:read")},
		{fleetPath("f"), "every permission of the devices", token("fleets:read", "devices:read", "devices:write")},
		// The permission is asked for before the name.
		{devicePath(neverEnrolled), "devices:read", token("devices:read")},
		{fleetPath("nope"), "fleets:read", token("fleets:read")},
	}
	before := auditCount(t, svc)
	for _, tt := range refused {
		t.Run(fmt.Sprintf("%s with %s", strings.TrimPrefix(tt.path, "/api/v1/"), tt.permissions), func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodPost, tt.path, tt.token, nil)
			e := fleetdtest.DecodeError(t, raw)
			if status != http.StatusForbidden || e.Error.ErrorType != "forbidden" {
				t.Errorf("status %d with the error type %q, want 403 forbidden: %s", status, e.Error.ErrorType, raw)
			}
		})
	}
	expectNoneSent(t, watch, "after the refused updates")
	if after := auditCount(t, svc); after != before {
		t.Errorf("the audit log holds %d entries, %d before the refused updates; want no new one", after, before)
	}

	// The permission is what opens each: the same user's token with it
	// nudges.
	device.AnswerNudges(t, 0)
	for path, permission := range map[string]string{devicePath(firstApproved): "devices:write", fleetPath("f"): "fleets:write"} {
		nudges, _ := updateNow(t, svc, path, svc.CreateToken(t, user, permission), nil)
		if want := []nudgeOutcome{outcome(firstApproved, "Acknowledged")}; !reflect.DeepEqual(nudges, want) {
			t.Errorf("POST %s with %s answered %v, want %v", path, permission, nudges, want)
		}
	}
}
