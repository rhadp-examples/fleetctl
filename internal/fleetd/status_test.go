package fleetd_test

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// thirdApproved is the DID of a third device of the tests.
const thirdApproved = "89abcdef0123456789abcdef01234567"

// serviceStatus is the answer of GET /api/v1/status.
type serviceStatus struct {
	Broker  string `json:"broker"`
	Devices struct {
		Online   int `json:"online"`
		Offline  int `json:"offline"`
		Enrolled int `json:"enrolled"`
	} `json:"devices"`
}

// readStatus reads the status with the admin token and fails the test unless
// the answer is 200 and an object of broker and devices alone, devices an
// object of the three counts alone.
func readStatus(t *testing.T, svc *fleetdtest.Service) serviceStatus {
	t.Helper()
	raw := mustDo(t, svc, http.MethodGet, "/api/v1/status", nil, http.StatusOK)
	var keys map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &keys)
	var counts map[string]int
	fleetdtest.Decode(t, keys["devices"], &counts)
	if len(keys) != 2 || keys["broker"] == nil || len(counts) != 3 {
		t.Fatalf("the status is %s, want broker and devices alone, devices with online, offline and enrolled", raw)
	}
	for _, key := range []string{"online", "offline", "enrolled"} {
		if _, ok := counts[key]; !ok {
			t.Fatalf("the status %s does not count the %s devices", raw, key)
		}
	}
	var s serviceStatus
	fleetdtest.Decode(t, raw, &s)
	return s
}

func TestStatusSaysWhetherTheBrokerIsConnectedAndCountsTheDevicesOfEachState(t *testing.T) {
	clock := newStepClock()
	b, svc, first := startWithDevice(t, fleetdtest.Config{Now: clock.Now, BrokerRetryCap: 2 * time.Second})
	approve(t, svc, secondApproved)
	approve(t, svc, thirdApproved)

	// The first device reported 180 s ago, the second just now, and the
	// third never.
	first.Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(report(firstApproved))))
	waitForReport(t, svc, firstApproved, report(firstApproved))
	clock.Advance(180 * time.Second)
	b.Connect(t, secondApproved).Publish(t, fleetdtest.InventoryPublication(secondApproved, []byte(report(secondApproved))))
	waitForReport(t, svc, secondApproved, report(secondApproved))

	got := readStatus(t, svc)
	if got.Broker != "connected" || got.Devices.Online != 1 || got.Devices.Offline != 1 || got.Devices.Enrolled != 1 {
		t.Errorf("the status is %+v, want the broker connected and one device online, one offline and one enrolled", got)
	}

	b.Stop(t)
	deadline := time.Now().Add(5 * time.Second)
	for readStatus(t, svc).Broker != "unreachable" {
		if time.Now().After(deadline) {
			t.Fatalf("the status still says the broker is %s 5 s after it was stopped", readStatus(t, svc).Broker)
		}
		if status, raw := svc.Do(t, http.MethodGet, "/readyz", "", nil); status != http.StatusOK {
			t.Fatalf("/readyz while the broker goes away: status %d, want 200: %s", status, raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status, raw := svc.Do(t, http.MethodGet, "/readyz", "", nil); status != http.StatusOK {
		t.Errorf("/readyz without the broker: status %d, want 200: %s", status, raw)
	}
	// The devices are counted from the database, with or without the broker.
	if got := readStatus(t, svc); got.Devices.Online != 1 || got.Devices.Offline != 1 || got.Devices.Enrolled != 1 {
		t.Errorf("the status without the broker is %+v, want the devices counted as before", got)
	}

	b.Start(t)
	deadline = time.Now().Add(listPatience)
	for readStatus(t, svc).Broker != "connected" {
		if time.Now().After(deadline) {
			t.Fatalf("the status does not say connected %s after the broker was started again", listPatience)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStatusSaysUnreachableUntilTheBrokerGrantsTheSubscriptionToWhatTheDevicesSend(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	b := startRefusingBroker(t)
	b.refuseSubscriptions(true)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b.Broker, BrokerRetryCap: time.Second, NoNudges: true})
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)

	// The connection is up, and stays up: the list is published over it.
	log.Wait(t, listPatience, map[string]any{"event": "broker-connected"})
	refused := log.Wait(t, listPatience, map[string]any{"event": "broker-not-subscribed"})
	if refused["broker"] != b.URL || refused["error"] == nil {
		t.Errorf("the line %v does not name the broker %s and why it was not subscribed", refused, b.URL)
	}
	log.Wait(t, listPatience, map[string]any{"event": "broker-list-published"})
	if got := readStatus(t, svc); got.Broker != "unreachable" {
		t.Errorf("the status says the broker is %s while the fleet service hears no device, want unreachable", got.Broker)
	}
	if lost := log.With(map[string]any{"event": "broker-unreachable"}); len(lost) != 0 {
		t.Errorf("the connection the subscription was refused on did not stay up: %v", lost)
	}

	// A nudge's acknowledgement would not be heard: none is sent.
	device := b.Connect(t, firstApproved)
	device.Subscribe(t, "fleet/"+firstApproved)
	nudges, took := updateNow(t, svc, devicePath(firstApproved), svc.AdminToken, map[string]any{"ttl_seconds": 60, "wait_seconds": 60})
	if want := []nudgeOutcome{outcome(firstApproved, "Expired")}; !reflect.DeepEqual(nudges, want) || took > time.Second {
		t.Errorf("an update answered %v after %s, want %v within 1 s", nudges, took, want)
	}
	if p := device.Within(300 * time.Millisecond); p != nil {
		t.Errorf("the device was sent a message on %s, want nothing while the fleet service hears no device", p.Topic)
	}

	// The subscription is tried again, and counts once it is granted.
	b.refuseSubscriptions(false)
	deadline := time.Now().Add(listPatience)
	for readStatus(t, svc).Broker != "connected" {
		if time.Now().After(deadline) {
			t.Fatalf("the status does not say connected %s after the broker grants the subscription", listPatience)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if connected := log.With(map[string]any{"event": "broker-connected"}); len(connected) != 1 {
		t.Errorf("the log holds %d lines broker-connected, want the one connection alone: %v", len(connected), connected)
	}
	done := make(chan []nudgeOutcome, 1)
	go func() {
		nudges, _ := updateNow(t, svc, devicePath(firstApproved), svc.AdminToken, nil)
		done <- nudges
	}()
	device.Publish(t, fleetdtest.NudgeResponse(nextNudge(t, device, nudgePatience)))
	if nudges, want := <-done, []nudgeOutcome{outcome(firstApproved, "Acknowledged")}; !reflect.DeepEqual(nudges, want) {
		t.Errorf("an update of the subscribed fleet service answered %v, want %v", nudges, want)
	}
}

func TestStatusOfAFleetServiceWithoutABrokerSaysUnreachable(t *testing.T) {
	// Not set at all, whatever the environment of the test run holds.
	t.Setenv(fleetd.BrokerURLEnv, "")
	if err := os.Unsetenv(fleetd.BrokerURLEnv); err != nil {
		t.Fatalf("unset %s: %v", fleetd.BrokerURLEnv, err)
	}
	svc := fleetdtest.Start(t)
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)

	got := readStatus(t, svc)
	if got.Broker != "unreachable" || got.Devices.Online != 0 || got.Devices.Offline != 0 || got.Devices.Enrolled != 1 {
		t.Errorf("the status is %+v, want the broker unreachable and one device, enrolled", got)
	}
}

func TestStatusIsRefusedWithoutThePermissionToReadDevices(t *testing.T) {
	svc := fleetdtest.Start(t)
	user := svc.CreateLocalUser(t, "agent")

	status, raw := svc.Do(t, http.MethodGet, "/api/v1/status", svc.CreateToken(t, user, "fleets:read"), nil)
	e := fleetdtest.DecodeError(t, raw)
	if status != http.StatusForbidden || e.Error.ErrorType != "forbidden" {
		t.Errorf("status %d with the error type %q, want 403 forbidden: %s", status, e.Error.ErrorType, raw)
	}
	var keys map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &keys)
	if len(keys) != 1 || keys["broker"] != nil || keys["devices"] != nil {
		t.Errorf("the refusal %s says something beyond its error", raw)
	}

	// The permission is what opens it: the same user's token with it reads.
	if status, raw := svc.Do(t, http.MethodGet, "/api/v1/status", svc.CreateToken(t, user, "devices:read"), nil); status != http.StatusOK {
		t.Errorf("with devices:read: status %d, want 200: %s", status, raw)
	}
}
