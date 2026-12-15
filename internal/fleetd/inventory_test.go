package fleetd_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// reportPatience is how long the fleet service has to work a publication in.
const reportPatience = 5 * time.Second

// neverEnrolled is a DID no test enrolls.
const neverEnrolled = "ffffffffffffffffffffffffffffffff"

// stepClock is a clock that a test moves: it stands at the time it was made
// at until then.
type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func newStepClock() *stepClock { return &stepClock{now: time.Now()} }

// Now is the time the clock stands at.
func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock d forward.
func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// reportedDevice is what GET /api/v1/devices/<did> answers of a device's
// state and its last report; raw is the whole answer.
type reportedDevice struct {
	DID      string          `json:"did"`
	State    string          `json:"state"`
	Actual   json.RawMessage `json:"actual"`
	LastSeen *string         `json:"last_seen"`
	Desired  json.RawMessage `json:"desired"`
	raw      []byte
}

// showDevice reads the device did with the admin token. It fails the test
// unless the answer holds the keys actual and last_seen, each null or not.
func showDevice(t *testing.T, svc *fleetdtest.Service, did string) reportedDevice {
	t.Helper()
	raw := mustDo(t, svc, http.MethodGet, "/api/v1/devices/"+did, nil, http.StatusOK)
	var keys map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &keys)
	for _, key := range []string{"actual", "last_seen", "desired", "state"} {
		if _, ok := keys[key]; !ok {
			t.Fatalf("the device %s is shown without %q: %s", did, key, raw)
		}
	}
	d := reportedDevice{raw: raw}
	fleetdtest.Decode(t, raw, &d)
	return d
}

// compact is the JSON text raw without insignificant white space, which is
// how an answer carries a report that is kept as it came.
func compact(t *testing.T, raw string) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(raw)); err != nil {
		t.Fatalf("compact %q: %v", raw, err)
	}
	return buf.String()
}

// waitForReport waits until the device did is shown with the report want as
// its actual state, and returns the device as shown then.
func waitForReport(t *testing.T, svc *fleetdtest.Service, did, want string) reportedDevice {
	t.Helper()
	want = compact(t, want)
	deadline := time.Now().Add(reportPatience)
	for {
		d := showDevice(t, svc, did)
		if string(d.Actual) == want {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatalf("the device %s is shown with the report %s after %s, want %s", did, d.Actual, reportPatience, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForDrops waits until the fleet service has logged n dropped messages,
// and returns their lines. It fails the test when there are more.
func waitForDrops(t *testing.T, log *fleetdtest.Log, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(reportPatience)
	for {
		lines := log.With(map[string]any{"event": "message-dropped"})
		if len(lines) == n {
			return lines
		}
		if len(lines) > n || time.Now().After(deadline) {
			t.Fatalf("the log holds %d lines message-dropped, want %d: %v", len(lines), n, lines)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// report is an inventory of the device did with the extra keys of more, each
// already JSON.
func report(did string, more ...string) string {
	return `{"did":"` + did + `"` + strings.Join(append([]string{""}, more...), ",") + `}`
}

// startWithDevice starts a broker and a fleet service with cfg beside it,
// enrolls the device firstApproved, and connects a client that holds the
// device's certificate.
func startWithDevice(t *testing.T, cfg fleetdtest.Config) (*fleetdtest.Broker, *fleetdtest.Service, *fleetdtest.Client) {
	t.Helper()
	b := fleetdtest.StartBroker(t)
	cfg.Broker = b
	svc := fleetdtest.StartWith(t, cfg)
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	return b, svc, b.Connect(t, firstApproved)
}

func TestKeepsADevicesLastInventoryAsItCameWithTheTimeItArrived(t *testing.T) {
	_, svc, device := startWithDevice(t, fleetdtest.Config{})

	if d := showDevice(t, svc, firstApproved); string(d.Actual) != "null" || d.LastSeen != nil {
		t.Fatalf("a device that never reported is shown with the report %s seen at %v, want null for both", d.Actual, d.LastSeen)
	}

	first := report(firstApproved, `"qm":"Running"`)
	device.Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(first)))
	waitForReport(t, svc, firstApproved, first)

	// Keys the fleet service does not know, white space and a number no
	// float holds are all the device's: the report is kept as it came.
	second := `{ "did": "` + firstApproved + `", "qm": "Stopped",
		"x": {"kept": [1, 2.50, "as it came", null]}, "serial": 12345678901234567890 }`
	sent := time.Now()
	device.Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(second)))
	d := waitForReport(t, svc, firstApproved, second)

	var actual map[string]json.RawMessage
	fleetdtest.Decode(t, d.Actual, &actual)
	if string(actual["x"]) != `{"kept":[1,2.50,"as it came",null]}` || string(actual["serial"]) != "12345678901234567890" {
		t.Errorf("the report is shown as %s, want x and serial as the device sent them", d.Actual)
	}
	if d.LastSeen == nil {
		t.Fatalf("the device is shown without last_seen after a report: %s", d.raw)
	}
	seen, err := time.Parse(time.RFC3339, *d.LastSeen)
	if err != nil {
		t.Fatalf("last_seen %q is not RFC 3339: %v", *d.LastSeen, err)
	}
	if early, late := sent.Add(-2*time.Second), time.Now().Add(2*time.Second); seen.Before(early) || seen.After(late) {
		t.Errorf("last_seen is %s, want within 2 s of the report's arrival at about %s", seen, sent)
	}
	if string(d.Desired) == "null" || d.State != "online" {
		t.Errorf("the device is shown %s with desired %s, want Online with its desired state beside the report", d.State, d.Desired)
	}
}

func TestDoesNotKeepAnInventoryThatIsNotTheDevicesOwnJSONObjectOfAtMost256KiB(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	b, svc, device := startWithDevice(t, fleetdtest.Config{})
	// Only the fleet service's name may publish for a DID that is no
	// device's: the broker admits no such device.
	stranger := b.Connect(t, broker.FleetService)

	good := report(firstApproved, `"qm":"Running"`)
	device.Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(good)))
	before := waitForReport(t, svc, firstApproved, good)

	// The largest inventory is 256 KiB; this one is a byte longer.
	const limit = 256 << 10
	tooLarge := report(firstApproved, `"pad":"`+strings.Repeat("a", limit+1-len(report(firstApproved, `"pad":""`)))+`"`)
	if len(tooLarge) != limit+1 {
		t.Fatalf("the large inventory is %d bytes, want %d", len(tooLarge), limit+1)
	}

	tests := []struct {
		name    string
		from    *fleetdtest.Client
		did     string
		payload string
		reason  string
	}{
		{"the DID of another device", device, firstApproved, report(secondApproved), "did-mismatch"},
		{"no DID", device, firstApproved, `{"qm":"Running"}`, "did-mismatch"},
		{"a DID that is no string", device, firstApproved, `{"did":7}`, "did-mismatch"},
		{"an array", device, firstApproved, `["` + firstApproved + `"]`, "not-an-object"},
		{"a string", device, firstApproved, `"` + firstApproved + `"`, "not-an-object"},
		{"no JSON", device, firstApproved, `{"did":"` + firstApproved + `"`, "not-an-object"},
		{"an empty payload", device, firstApproved, ``, "not-an-object"},
		{"a text that is no UTF-8", device, firstApproved, `{"did":"` + firstApproved + `","x":"` + "\xff" + `"}`, "not-an-object"},
		{"more than 256 KiB", device, firstApproved, tooLarge, "too-large"},
		{"a DID of no device", stranger, neverEnrolled, report(neverEnrolled), "unknown-device"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.from.Publish(t, fleetdtest.InventoryPublication(tt.did, []byte(tt.payload)))
			line := waitForDrops(t, log, i+1)[i]
			if line["reason"] != tt.reason || line["topic"] != tt.did+"/fleet" || line["broker"] != b.URL {
				t.Errorf("the line %v, want the reason %s, the topic %s/fleet and the broker %s", line, tt.reason, tt.did, b.URL)
			}
			if after := showDevice(t, svc, firstApproved); !bytes.Equal(after.raw, before.raw) {
				t.Errorf("the device is shown as\n%s\nwant it unchanged,\n%s", after.raw, before.raw)
			}
		})
	}
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/devices/"+neverEnrolled, svc.AdminToken, nil)
	if status != http.StatusNotFound {
		t.Errorf("the device %s exists after its inventory: status %d: %s", neverEnrolled, status, raw)
	}

	// An inventory of exactly 256 KiB is kept, and so is the next good one
	// after every refusal.
	atLimit := tooLarge[:len(tooLarge)-3] + `"}`
	if len(atLimit) != limit {
		t.Fatalf("the inventory at the limit is %d bytes, want %d", len(atLimit), limit)
	}
	device.Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(atLimit)))
	waitForReport(t, svc, firstApproved, atLimit)
	waitForDrops(t, log, len(tests))
}

// listedStates returns the state of every device the device list answers
// for query, by DID.
func listedStates(t *testing.T, svc *fleetdtest.Service, query string) map[string]string {
	t.Helper()
	var page struct {
		Items []struct {
			DID   string `json:"did"`
			State string `json:"state"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices"+query, nil, http.StatusOK), &page)
	states := map[string]string{}
	for _, d := range page.Items {
		states[d.DID] = d.State
	}
	return states
}

// assertState fails the test unless the device firstApproved is shown and
// listed in the state want, and is in the list of that state alone.
func assertState(t *testing.T, svc *fleetdtest.Service, when, want string) {
	t.Helper()
	if d := showDevice(t, svc, firstApproved); d.State != want {
		t.Errorf("%s the device is shown %s, want %s", when, d.State, want)
	}
	if got := listedStates(t, svc, "")[firstApproved]; got != want {
		t.Errorf("%s the device is listed %s, want %s", when, got, want)
	}
	for _, state := range []string{"enrolled", "online", "offline"} {
		listed := listedStates(t, svc, "?state="+state)
		got, in := listed[firstApproved]
		if in != (state == want) || (in && got != want) {
			t.Errorf("%s the list of the %s devices holds %v, want the device in the list of %s alone", when, state, listed, want)
		}
	}
}

func TestShowsADeviceEnrolledUntilItReportsThenOnlineAndOfflineOnceItsLastReportIs180SecondsOld(t *testing.T) {
	clock := newStepClock()
	_, svc, device := startWithDevice(t, fleetdtest.Config{Now: clock.Now})

	assertState(t, svc, "without a report", "enrolled")

	first := report(firstApproved, `"n":1`)
	device.Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(first)))
	seen := waitForReport(t, svc, firstApproved, first)
	assertState(t, svc, "after a report", "online")
	if at, err := time.Parse(time.RFC3339Nano, *seen.LastSeen); err != nil || !at.Equal(clock.Now()) {
		t.Errorf("last_seen is %s (%v), want the fleet service's clock at the report's arrival, %s", *seen.LastSeen, err, clock.Now())
	}

	clock.Advance(179 * time.Second)
	assertState(t, svc, "179 s after the report", "online")
	clock.Advance(time.Second - time.Nanosecond)
	assertState(t, svc, "a nanosecond short of 180 s after the report", "online")

	clock.Advance(time.Nanosecond)
	assertState(t, svc, "180 s after the report", "offline")
	clock.Advance(time.Hour)
	assertState(t, svc, "an hour later", "offline")

	second := report(firstApproved, `"n":2`)
	device.Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(second)))
	waitForReport(t, svc, firstApproved, second)
	assertState(t, svc, "after a new report", "online")

	// A state that is none is refused as before, and names the three.
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/devices?state=Sleeping", svc.AdminToken, nil)
	e := fleetdtest.DecodeError(t, raw)
	if status != http.StatusBadRequest || e.Error.ErrorType != "invalid-request" {
		t.Errorf("state=Sleeping: status %d, error type %s; want 400 invalid-request", status, e.Error.ErrorType)
	}
	for _, state := range []string{"enrolled", "online", "offline"} {
		if !strings.Contains(e.Error.Message, state) {
			t.Errorf("the refusal %q does not name the state %s", e.Error.Message, state)
		}
	}
}

func TestListsTheDevicesOfAStateByPagesThatHoldOnlyThatState(t *testing.T) {
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, Now: clock.Now})
	createDeviceType(t, svc)

	// Six devices, in the order of their DIDs: Offline, Enrolled, Online,
	// and the same again.
	states := []string{"offline", "enrolled", "online", "offline", "enrolled", "online"}
	dids := make([]string, len(states))
	clients := make([]*fleetdtest.Client, len(states))
	for i := range states {
		dids[i] = fmt.Sprintf("%032x", i+1)
		approve(t, svc, dids[i])
	}
	send := func(state string) {
		for i, s := range states {
			if s != state {
				continue
			}
			if clients[i] == nil {
				clients[i] = b.Connect(t, dids[i])
			}
			clients[i].Publish(t, fleetdtest.InventoryPublication(dids[i], []byte(report(dids[i]))))
			waitForReport(t, svc, dids[i], report(dids[i]))
		}
	}
	send("offline")
	clock.Advance(180 * time.Second)
	send("online")

	for _, state := range []string{"enrolled", "online", "offline"} {
		var want []string
		for i, s := range states {
			if s == state {
				want = append(want, dids[i])
			}
		}
		// A page of one: the filter must choose before the page is cut.
		var got []string
		for query := "?state=" + state + "&limit=1"; ; {
			var page struct {
				Items []struct {
					DID   string `json:"did"`
					State string `json:"state"`
				} `json:"items"`
				NextCursor *string `json:"next_cursor"`
			}
			fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices"+query, nil, http.StatusOK), &page)
			for _, d := range page.Items {
				if d.State != state {
					t.Errorf("the list of the %s devices holds %s in the state %s", state, d.DID, d.State)
				}
				got = append(got, d.DID)
			}
			if page.NextCursor == nil || *page.NextCursor == "" {
				break
			}
			query = "?state=" + state + "&limit=1&cursor=" + *page.NextCursor
		}
		if !slices.Equal(got, want) {
			t.Errorf("the pages of the %s devices hold %v, want %v", state, got, want)
		}
	}
}
