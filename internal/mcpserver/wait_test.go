package mcpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/rhadp/fleetctl/internal/testutil"
)

// waitedDevice is one device of a wait's result: its DID, its state, the
// release of its desired state and whether that has taken the change in.
type waitedDevice struct {
	DID            string         `json:"did"`
	State          string         `json:"state"`
	DesiredRelease *string        `json:"desired_release"`
	Done           bool           `json:"done"`
	Updates        []waitedUpdate `json:"updates"`
}

// waitedUpdate is one app's update in a device of a wait's result.
type waitedUpdate struct {
	Target string  `json:"target"`
	State  string  `json:"state"`
	Reason *string `json:"reason"`
}

// startFleetOfTwo starts the fleet service with the device type demo-a, its
// releases r1 and r2, the fleet prod of every device of demo-a with release
// r1, and two enrolled devices, did(1) and did(2), its members.
func startFleetOfTwo(t *testing.T) *fleetdtest.Service {
	t.Helper()
	return fleetOfTwo(t, fleetdtest.Start(t))
}

// fleetOfTwo gives the fleet service svc what startFleetOfTwo starts one
// with.
func fleetOfTwo(t *testing.T, svc *fleetdtest.Service) *fleetdtest.Service {
	t.Helper()
	createDeviceType(t, svc, "demo-a")
	createRelease(t, svc, "r1", "demo-a")
	createRelease(t, svc, "r2", "demo-a")
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "prod", "device_type": "demo-a", "selector": map[string]any{}, "release": "r1",
	}, http.StatusCreated)
	enrollDevice(t, svc, did(1), "demo-a")
	enrollDevice(t, svc, did(2), "demo-a")
	return svc
}

// members returns the members of the fleet prod as GET /devices lists them,
// with the release and the change of each one's desired state.
func members(t *testing.T, svc *fleetdtest.Service) []struct {
	DID     string `json:"did"`
	Desired struct {
		Release *string `json:"release"`
		Change  int64   `json:"change"`
	} `json:"desired"`
} {
	t.Helper()
	var page struct {
		Items []struct {
			DID     string `json:"did"`
			Desired struct {
				Release *string `json:"release"`
				Change  int64   `json:"change"`
			} `json:"desired"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices?fleet=prod&limit=1000", nil, http.StatusOK), &page)
	return page.Items
}

// nameOf returns the release a fleet or a device's desired state names, or
// "<none>".
func nameOf(r *string) string {
	if r == nil {
		return "<none>"
	}
	return *r
}

func TestFleetSetWithWaitSecondsReturnsOnceEveryMemberHasTakenTheNewReleaseIn(t *testing.T) {
	svc := startFleetOfTwo(t)
	session := connect(t, svc, svc.AdminToken)

	start := time.Now()
	res := callTool(t, session, "fleet_set", map[string]any{"name": "prod", "release": "r2", "wait_seconds": 30})
	if elapsed := time.Since(start); elapsed >= 30*time.Second {
		t.Errorf("fleet_set with release and wait_seconds 30 returned after %s, want under 30 s", elapsed)
	}
	var waited struct {
		Fleet   map[string]any `json:"fleet"`
		Devices []waitedDevice `json:"devices"`
	}
	fleetdtest.Decode(t, resultJSON(t, res), &waited)
	if waited.Fleet["name"] != "prod" || waited.Fleet["release"] != "r2" {
		t.Errorf("fleet = %v, want prod with release r2", waited.Fleet)
	}
	var dids []string
	for _, d := range waited.Devices {
		dids = append(dids, d.DID)
		if !d.Done || nameOf(d.DesiredRelease) != "r2" || d.State == "" {
			t.Errorf("device %s: done %v, desired_release %s, state %q; want done with r2 and a state",
				d.DID, d.Done, nameOf(d.DesiredRelease), d.State)
		}
	}
	sort.Strings(dids)
	if strings.Join(dids, ",") != did(1)+","+did(2) {
		t.Errorf("devices %v, want %s and %s", dids, did(1), did(2))
	}

	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "spare", "device_type": "demo-a", "selector": map[string]any{"env": "none"},
	}, http.StatusCreated)
	tests := []struct {
		name      string
		arguments map[string]any
	}{
		{"the release the fleet already has", map[string]any{"name": "prod", "release": "r2", "wait_seconds": 30}},
		{"no release for a fleet that has none", map[string]any{"name": "spare", "release": nil, "wait_seconds": 30}},
		{"a change that leaves the release", map[string]any{"name": "prod", "update_mode": "safe", "wait_seconds": 30}},
		{"no wait_seconds", map[string]any{"name": "prod", "release": "r1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now()
			got := resultJSON(t, callTool(t, session, "fleet_set", tt.arguments))
			if elapsed := time.Since(start); elapsed >= 5*time.Second {
				t.Errorf("fleet_set returned after %s, want under 5 s", elapsed)
			}
			var result map[string]any
			fleetdtest.Decode(t, got, &result)
			if _, ok := result["devices"]; ok {
				t.Errorf("result %s has devices, want the fleet object alone", got)
			}
			path := fmt.Sprintf("/api/v1/fleets/%s", tt.arguments["name"])
			if want := mustDo(t, svc, http.MethodGet, path, nil, http.StatusOK); !jsonEqual(t, got, want) {
				t.Errorf("result %s, want the fleet object alone, %s", got, want)
			}
		})
	}
}

func TestFleetSetWhoseWaitRunsOutReturnsTheTimeoutWithTheDevicesReachedSoFar(t *testing.T) {
	svc := startFleetOfTwo(t)
	session := connect(t, svc, svc.AdminToken)

	release := svc.Server.Fleets().HoldWorkingOut()
	start := time.Now()
	res := callTool(t, session, "fleet_set", map[string]any{"name": "prod", "release": "r2", "wait_seconds": 2})
	elapsed := time.Since(start)
	if elapsed < 2*time.Second || elapsed > 4*time.Second {
		t.Errorf("fleet_set with wait_seconds 2 returned after %s, want 2 to 4 s", elapsed)
	}
	envelope := toolError(t, res)
	if envelope.Error.ErrorType != "timeout" || envelope.Error.Message == "" || envelope.Error.Code == 0 {
		t.Errorf("error = %+v, want a code, a message and error_type timeout", envelope.Error)
	}
	var reached struct {
		Devices []waitedDevice `json:"devices"`
	}
	fleetdtest.Decode(t, []byte(resultText(t, res)), &reached)
	if len(reached.Devices) != 2 {
		t.Fatalf("devices %+v, want the two members", reached.Devices)
	}
	for _, d := range reached.Devices {
		if d.Done || nameOf(d.DesiredRelease) != "r1" {
			t.Errorf("device %s: done %v, desired_release %s; want not done, still r1", d.DID, d.Done, nameOf(d.DesiredRelease))
		}
	}

	if err := release(context.Background()); err != nil {
		t.Fatalf("releasing the working-out: %v", err)
	}
	var fleet struct {
		Release *string `json:"release"`
		Change  int64   `json:"change"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/fleets/prod", nil, http.StatusOK), &fleet)
	if nameOf(fleet.Release) != "r2" {
		t.Errorf("fleet release %s after the timeout, want r2: the change stays accepted", nameOf(fleet.Release))
	}
	for _, d := range members(t, svc) {
		if nameOf(d.Desired.Release) != "r2" || d.Desired.Change < fleet.Change {
			t.Errorf("device %s: desired release %s at change %d, want r2 at %d or later once worked in",
				d.DID, nameOf(d.Desired.Release), d.Desired.Change, fleet.Change)
		}
	}
}

// startFleetOfTwoWithAReport is startFleetOfTwo beside a broker, with the
// member did(1) connected and its report, the inventory report, held by the
// fleet service; did(2) never reports.
func startFleetOfTwoWithAReport(t *testing.T, report string) *fleetdtest.Service {
	t.Helper()
	return startFleetOfTwoWithAReportAt(t, report, nil)
}

// startFleetOfTwoWithAReportAt is startFleetOfTwoWithAReport with now as
// the fleet service's clock; nil is the clock of the machine.
func startFleetOfTwoWithAReportAt(t *testing.T, report string, now func() time.Time) *fleetdtest.Service {
	t.Helper()
	svc, _ := startFleetOfTwoReporting(t, report, now)
	return svc
}

// startFleetOfTwoReporting is startFleetOfTwoWithAReportAt that also
// returns the client of did(1), for reports that come later.
func startFleetOfTwoReporting(t *testing.T, report string, now func() time.Time) (*fleetdtest.Service, *fleetdtest.Client) {
	t.Helper()
	b := fleetdtest.StartBroker(t)
	svc := fleetOfTwo(t, fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, Now: now}))
	device := b.Connect(t, did(1))
	device.Publish(t, fleetdtest.InventoryPublication(did(1), []byte(report)))
	deadline := time.Now().Add(10 * time.Second)
	for {
		var stored struct {
			State  string          `json:"state"`
			Actual json.RawMessage `json:"actual"`
		}
		fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices/"+did(1), nil, http.StatusOK), &stored)
		if stored.State == "online" && jsonEqual(t, stored.Actual, []byte(report)) {
			return svc, device
		}
		if time.Now().After(deadline) {
			t.Fatalf("the fleet service holds the report %s of the %s device 10 s after it was sent, want %s of an Online one",
				stored.Actual, stored.State, report)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// laterChange is a change number no change of a test's fleet service
// reaches: a report that names it was made for the desired state of now.
const laterChange = 1 << 40

// membersByDID returns the devices of a wait's result by their DIDs, and
// fails the test when one of them has no list of updates.
func membersByDID(t *testing.T, result []byte) map[string]waitedDevice {
	t.Helper()
	var raw struct {
		Devices []map[string]json.RawMessage `json:"devices"`
	}
	fleetdtest.Decode(t, result, &raw)
	for _, d := range raw.Devices {
		if updates := string(d["updates"]); !strings.HasPrefix(updates, "[") {
			t.Errorf("the device %s has the updates %s, want a list", d["did"], updates)
		}
	}
	var waited struct {
		Devices []waitedDevice `json:"devices"`
	}
	fleetdtest.Decode(t, result, &waited)
	byDID := map[string]waitedDevice{}
	for _, d := range waited.Devices {
		byDID[d.DID] = d
	}
	return byDID
}

func TestFleetSetWithWaitSecondsRunsOutWhileAMemberDoesNotRest(t *testing.T) {
	tests := []struct {
		name   string
		report string
		want   []waitedUpdate
	}{
		{"an app that is activating",
			testutil.InventoryReport(did(1), laterChange, testutil.InventoryApp("ticker", "updated", ""), testutil.InventoryApp("ticker-extra", "activating", "")),
			[]waitedUpdate{{Target: "ticker", State: "updated"}, {Target: "ticker-extra", State: "activating"}}},
		{"a report that names an earlier change than the desired state's",
			testutil.InventoryReport(did(1), 1, testutil.InventoryApp("ticker", "updated", "")),
			[]waitedUpdate{{Target: "ticker", State: "updated"}}},
		{"an OS update that is staging",
			testutil.InventoryReportWithOS(did(1), laterChange, testutil.InventoryOSUpdate("staging", ""), testutil.InventoryApp("ticker", "updated", "")),
			[]waitedUpdate{{Target: "os", State: "staging"}, {Target: "ticker", State: "updated"}}},
		{"an OS update that is activating",
			testutil.InventoryReportWithOS(did(1), laterChange, testutil.InventoryOSUpdate("activating", "")),
			[]waitedUpdate{{Target: "os", State: "activating"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := startFleetOfTwoWithAReport(t, tt.report)
			session := connect(t, svc, svc.AdminToken)

			start := time.Now()
			res := callTool(t, session, "fleet_set", map[string]any{"name": "prod", "release": "r2", "wait_seconds": 2})
			if elapsed := time.Since(start); elapsed < 2*time.Second || elapsed > 4*time.Second {
				t.Errorf("fleet_set with wait_seconds 2 returned after %s, want 2 to 4 s", elapsed)
			}
			if !res.IsError {
				t.Fatalf("fleet_set returned %s, want the timeout: a member does not rest", resultText(t, res))
			}
			envelope := toolError(t, res)
			if envelope.Error.ErrorType != "timeout" || envelope.Error.Code != http.StatusGatewayTimeout || envelope.Error.Message == "" {
				t.Errorf("error = %+v, want the code 504, a message and error_type timeout", envelope.Error)
			}
			reached := membersByDID(t, []byte(resultText(t, res)))
			if len(reached) != 2 {
				t.Fatalf("devices %+v, want the two members", reached)
			}
			// The desired state of both was worked out for the change: the
			// one that reports is what the wait still waits for.
			want := waitedDevice{DID: did(1), State: "online", DesiredRelease: reached[did(1)].DesiredRelease, Updates: tt.want}
			if got := reached[did(1)]; !reflect.DeepEqual(got, want) || nameOf(got.DesiredRelease) != "r2" {
				t.Errorf("the member that reports is %+v with the release %s, want %+v with r2", got, nameOf(got.DesiredRelease), want)
			}
			if got := reached[did(2)]; !got.Done || got.State != "enrolled" || nameOf(got.DesiredRelease) != "r2" || len(got.Updates) != 0 {
				t.Errorf("the member that never reported is %+v, want done, Enrolled, with r2 and no updates", got)
			}
		})
	}
}

func TestFleetSetWithWaitSecondsRunsOutWhileAnOfflineMemberIsAwayActivatingItsOSImage(t *testing.T) {
	// The member reported its OS update as Activating and then nothing for
	// as long as a device stays Online: it is away for the reboot.
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	svc := startFleetOfTwoWithAReportAt(t, testutil.InventoryReportWithOS(did(1), laterChange, testutil.InventoryOSUpdate("activating", "")), clock)
	mu.Lock()
	now = now.Add(fleets.OnlineFor)
	mu.Unlock()
	session := connect(t, svc, svc.AdminToken)

	start := time.Now()
	res := callTool(t, session, "fleet_set", map[string]any{"name": "prod", "release": "r2", "wait_seconds": 2})
	if elapsed := time.Since(start); elapsed < 2*time.Second || elapsed > 4*time.Second {
		t.Errorf("fleet_set with wait_seconds 2 returned after %s, want 2 to 4 s", elapsed)
	}
	if !res.IsError {
		t.Fatalf("fleet_set returned %s, want the timeout: a member is away activating its OS image", resultText(t, res))
	}
	if envelope := toolError(t, res); envelope.Error.ErrorType != "timeout" || envelope.Error.Code != http.StatusGatewayTimeout {
		t.Errorf("error = %+v, want the code 504 and error_type timeout", envelope.Error)
	}
	reached := membersByDID(t, []byte(resultText(t, res)))
	want := waitedDevice{DID: did(1), State: "offline", DesiredRelease: reached[did(1)].DesiredRelease,
		Updates: []waitedUpdate{{Target: "os", State: "activating"}}}
	if got := reached[did(1)]; !reflect.DeepEqual(got, want) || nameOf(got.DesiredRelease) != "r2" {
		t.Errorf("the member that is away is %+v with the release %s, want %+v with r2", got, nameOf(got.DesiredRelease), want)
	}
	if got := reached[did(2)]; !got.Done || got.State != "enrolled" {
		t.Errorf("the member that never reported is %+v, want done and Enrolled", got)
	}
}

func TestFleetSetWithWaitSecondsReturnsEachMembersUpdatesOnceEveryMemberRests(t *testing.T) {
	svc := startFleetOfTwoWithAReport(t, testutil.InventoryReport(did(1), laterChange,
		testutil.InventoryApp("ticker-extra", "updated", ""),
		testutil.InventoryApp("ticker", "", ""),
		testutil.InventoryApp("gateway", "rolled-back", "health-check-failed"),
		testutil.InventoryApp("logger", "failed", "pull-failed"),
		testutil.InventoryApp("maps", "blocked", "os-too-old"),
		testutil.InventoryApp("radio", "awaiting-approval", ""),
		testutil.InventoryApp("nav", "denied", "")))
	session := connect(t, svc, svc.AdminToken)

	start := time.Now()
	res := callTool(t, session, "fleet_set", map[string]any{"name": "prod", "release": "r2", "wait_seconds": 30})
	if elapsed := time.Since(start); elapsed >= 10*time.Second {
		t.Errorf("fleet_set returned after %s, want at once: every member rests", elapsed)
	}
	result := resultJSON(t, res)
	var waited struct {
		Fleet map[string]any `json:"fleet"`
	}
	fleetdtest.Decode(t, result, &waited)
	if waited.Fleet["name"] != "prod" || waited.Fleet["release"] != "r2" {
		t.Errorf("fleet = %v, want prod with release r2", waited.Fleet)
	}
	members := membersByDID(t, result)
	if len(members) != 2 {
		t.Fatalf("devices %+v, want the two members", members)
	}
	why := func(reason string) *string { return &reason }
	want := waitedDevice{DID: did(1), State: "online", DesiredRelease: members[did(1)].DesiredRelease, Done: true, Updates: []waitedUpdate{
		{Target: "ticker-extra", State: "updated"},
		{Target: "gateway", State: "rolled-back", Reason: why("health-check-failed")},
		{Target: "logger", State: "failed", Reason: why("pull-failed")},
		{Target: "maps", State: "blocked", Reason: why("os-too-old")},
		{Target: "radio", State: "awaiting-approval"},
		{Target: "nav", State: "denied"},
	}}
	if got := members[did(1)]; !reflect.DeepEqual(got, want) || nameOf(got.DesiredRelease) != "r2" {
		t.Errorf("the member that reports is %+v with the release %s, want %+v with r2", got, nameOf(got.DesiredRelease), want)
	}
	if got := members[did(2)]; !got.Done || got.State != "enrolled" || len(got.Updates) != 0 {
		t.Errorf("the member that never reported is %+v, want done, Enrolled and no updates", got)
	}
}

func TestFleetSetWithWaitSecondsEndsOnAnOSUpdateThatRestsAndReturnsItAsTheTargetOS(t *testing.T) {
	why := func(reason string) *string { return &reason }
	updated := waitedUpdate{Target: "ticker", State: "updated"}
	tests := []struct {
		name          string
		state, reason string
		want          []waitedUpdate
	}{
		{"no OS update", "", "", []waitedUpdate{updated}},
		{"updated", "updated", "", []waitedUpdate{{Target: "os", State: "updated"}, updated}},
		{"rolled-back", "rolled-back", "boot-failed", []waitedUpdate{{Target: "os", State: "rolled-back", Reason: why("boot-failed")}, updated}},
		{"failed", "failed", "type-mismatch", []waitedUpdate{{Target: "os", State: "failed", Reason: why("type-mismatch")}, updated}},
		{"awaiting-approval", "awaiting-approval", "", []waitedUpdate{{Target: "os", State: "awaiting-approval"}, updated}},
		{"denied", "denied", "", []waitedUpdate{{Target: "os", State: "denied"}, updated}},
		{"RolledBack of an earlier agent", "RolledBack", "boot-failed", []waitedUpdate{{Target: "os", State: "rolled-back", Reason: why("boot-failed")}, updated}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := startFleetOfTwoWithAReport(t, testutil.InventoryReportWithOS(did(1), laterChange,
				testutil.InventoryOSUpdate(tt.state, tt.reason), testutil.InventoryApp("ticker", "updated", "")))
			session := connect(t, svc, svc.AdminToken)

			start := time.Now()
			res := callTool(t, session, "fleet_set", map[string]any{"name": "prod", "release": "r2", "wait_seconds": 30})
			if elapsed := time.Since(start); elapsed >= 10*time.Second {
				t.Errorf("fleet_set returned after %s, want at once: every member rests", elapsed)
			}
			members := membersByDID(t, resultJSON(t, res))
			want := waitedDevice{DID: did(1), State: "online", DesiredRelease: members[did(1)].DesiredRelease, Done: true, Updates: tt.want}
			if got := members[did(1)]; !reflect.DeepEqual(got, want) || nameOf(got.DesiredRelease) != "r2" {
				t.Errorf("the member that reports is %+v with the release %s, want %+v with r2", got, nameOf(got.DesiredRelease), want)
			}
		})
	}
}

func TestFleetSetRefusesAWaitThatIsNotAnIntegerFromOneToThreeHundredAndChangesNothing(t *testing.T) {
	svc := startFleetOfTwo(t)
	session := connect(t, svc, svc.AdminToken)

	refused := []struct {
		name  string
		value any
	}{
		{"0", 0},
		{"301", 301},
		{"the string soon", "soon"},
		{"1.5", 1.5},
		{"the numeric string 5", "5"},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			before := fleetState(t, svc)
			res := callTool(t, session, "fleet_set", map[string]any{"name": "prod", "release": "r2", "wait_seconds": tt.value})
			envelope := toolError(t, res)
			if envelope.Error.ErrorType != "invalid-request" || envelope.Error.Code != http.StatusBadRequest ||
				!strings.Contains(envelope.Error.Message, "wait_seconds") {
				t.Errorf("wait_seconds %v: error %+v, want 400 invalid-request naming wait_seconds", tt.value, envelope.Error)
			}
			if after := fleetState(t, svc); after != before {
				t.Errorf("wait_seconds %v changed the fleet service:\nbefore %s\nafter  %s", tt.value, before, after)
			}
		})
	}
	accepted := []struct {
		name  string
		value any
	}{
		{"1", 1},
		{"300", 300},
	}
	for _, tt := range accepted {
		t.Run(tt.name, func(t *testing.T) {
			res := callTool(t, session, "fleet_set", map[string]any{"name": "prod", "update_mode": "safe", "wait_seconds": tt.value})
			if res.IsError {
				t.Errorf("wait_seconds %v: refused: %s", tt.value, resultText(t, res))
			}
		})
	}
}

func TestFleetSetThatWouldWaitWithoutThePermissionsToWatchTheFleetIsRefusedAndChangesNothing(t *testing.T) {
	tests := []struct {
		name        string
		permissions []string
	}{
		{"without devices:read", []string{"fleets:write", "fleets:read"}},
		{"without fleets:read", []string{"fleets:write", "devices:read"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := startFleetOfTwo(t)
			token := svc.CreateToken(t, svc.CreateLocalUser(t, "agent"), tt.permissions...)
			before := fleetState(t, svc)

			res := callTool(t, connect(t, svc, token), "fleet_set", map[string]any{"name": "prod", "release": "r2", "wait_seconds": 5})
			if e := toolError(t, res); e.Error.Code != http.StatusForbidden || e.Error.ErrorType != "forbidden" {
				t.Errorf("error = %+v, want code 403 and error_type forbidden", e.Error)
			}
			if after := fleetState(t, svc); after != before {
				t.Errorf("the fleet service changed:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

func TestAWaitWhoseListingIsRefusedMidwayStillReturnsTheAcceptedChange(t *testing.T) {
	svc := startFleetOfTwo(t)
	agent := svc.CreateLocalUser(t, "agent")
	session := connect(t, svc, svc.CreateToken(t, agent, "fleets:write", "fleets:read", "devices:read"))
	release := svc.Server.Fleets().HoldWorkingOut()
	t.Cleanup(func() { _ = release(context.Background()) })

	results := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "fleet_set", Arguments: map[string]any{
			"name": "prod", "release": "r2", "wait_seconds": 30,
		}})
		if err != nil {
			t.Errorf("tools/call fleet_set: %v", err)
		}
		results <- res
	}()

	// Once the change is accepted, the agent's user is blocked, so that the
	// wait's next listing of the members is refused.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var fleet struct {
			Release *string `json:"release"`
		}
		fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/fleets/prod", nil, http.StatusOK), &fleet)
		if nameOf(fleet.Release) == "r2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fleet_set did not change the release within 10 s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status, raw := svc.Do(t, http.MethodPost, "/api/v1/users/"+agent+"/block", svc.AdminToken, nil); status/100 != 2 {
		t.Fatalf("block the agent: status %d: %s", status, raw)
	}

	res := <-results
	if res == nil {
		t.FailNow()
	}
	if e := toolError(t, res); e.Error.Code != http.StatusForbidden || !strings.Contains(e.Error.Message, "accepted") {
		t.Errorf("error = %+v, want code 403 with a message that says the change was accepted", e.Error)
	}
	var accepted struct {
		Fleet *struct {
			Name    string  `json:"name"`
			Release *string `json:"release"`
			Change  int64   `json:"change"`
		} `json:"fleet"`
	}
	fleetdtest.Decode(t, []byte(resultText(t, res)), &accepted)
	if accepted.Fleet == nil || accepted.Fleet.Name != "prod" || nameOf(accepted.Fleet.Release) != "r2" || accepted.Fleet.Change == 0 {
		t.Errorf("fleet beside the error = %+v, want prod with release r2 and its change", accepted.Fleet)
	}
}

func TestFleetSetOffersWaitSecondsAsAnOptionalIntegerFromOneToThreeHundred(t *testing.T) {
	tool := registeredTools(t)["fleet_set"]
	prop, ok := tool.InputSchema.Properties["wait_seconds"]
	if !ok {
		t.Fatalf("fleet_set has no argument wait_seconds: %v", tool.InputSchema.Properties)
	}
	if prop["type"] != "integer" || prop["minimum"] != float64(1) || prop["maximum"] != float64(300) {
		t.Errorf("wait_seconds = %v, want an integer from 1 to 300", prop)
	}
	if d, _ := prop["description"].(string); d == "" {
		t.Error("wait_seconds has no description")
	}
	for _, name := range tool.InputSchema.Required {
		if name == "wait_seconds" {
			t.Error("wait_seconds is required, want optional")
		}
	}
}

func TestAWaitStopsWhenTheCallerGoesAway(t *testing.T) {
	svc := startFleetOfTwo(t)
	session := connect(t, svc, svc.AdminToken)
	release := svc.Server.Fleets().HoldWorkingOut()
	t.Cleanup(func() { _ = release(context.Background()) })

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fleet_set", Arguments: map[string]any{
		"name": "prod", "release": "r2", "wait_seconds": 30,
	}})
	if err == nil {
		t.Fatal("fleet_set with wait_seconds 30 returned within 1 s while the working-out was held, want it still waiting")
	}

	// Stopping the fleet service waits for every request in flight, so it
	// takes as long as the wait goes on after its caller left.
	start := time.Now()
	svc.Stop(t)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the wait went on %s after its caller went away, want it to stop at once", elapsed)
	}
}

// metricsWaited is one device of the wait of a metrics tool: its state,
// whether the wait is done with it, and the entry of the metrics collection
// in QM of its last report, null when there is none.
type metricsWaited struct {
	DID     string          `json:"did"`
	State   string          `json:"state"`
	Done    bool            `json:"done"`
	Metrics json.RawMessage `json:"metrics"`
}

// metricsWaitedByDID returns the devices of a metrics tool's wait by their
// DIDs, and fails the test when one of them has other keys than did, state,
// done and metrics.
func metricsWaitedByDID(t *testing.T, result []byte) map[string]metricsWaited {
	t.Helper()
	var raw struct {
		Devices []map[string]json.RawMessage `json:"devices"`
	}
	fleetdtest.Decode(t, result, &raw)
	for _, d := range raw.Devices {
		keys := make([]string, 0, len(d))
		for k := range d {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != "did,done,metrics,state" {
			t.Errorf("the device %s has the keys %v, want did, done, metrics and state", d["did"], keys)
		}
	}
	var waited struct {
		Devices []metricsWaited `json:"devices"`
	}
	fleetdtest.Decode(t, result, &waited)
	byDID := map[string]metricsWaited{}
	for _, d := range waited.Devices {
		byDID[d.DID] = d
	}
	return byDID
}

func TestMetricsToolsWithWaitSecondsReturnOnceTheDevicesConcernedReportWhereTheirCollectionStands(t *testing.T) {
	active := testutil.InventoryQMMetrics("active", 5, "")
	// The member that reports names no metrics collection until the wait of
	// the first call has begun.
	svc, device := startFleetOfTwoReporting(t, testutil.InventoryReport(did(1), laterChange), nil)
	session := connect(t, svc, svc.AdminToken)

	t.Run("metrics_set of a fleet waits for its members", func(t *testing.T) {
		var err error
		returned := make(chan *mcp.CallToolResult, 1)
		go func() {
			var res *mcp.CallToolResult
			res, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "metrics_set", Arguments: map[string]any{
				"fleet": "prod", "enabled": true, "interval_seconds": 5, "wait_seconds": 10,
			}})
			returned <- res
		}()
		time.Sleep(1200 * time.Millisecond)
		if len(returned) != 0 {
			t.Fatal("metrics_set returned before the member reported its metrics collection, want it waiting")
		}
		sent := time.Now()
		device.Publish(t, fleetdtest.InventoryPublication(did(1), []byte(testutil.InventoryReportWithMetrics(did(1), laterChange, active))))
		var res *mcp.CallToolResult
		select {
		case res = <-returned:
		case <-time.After(10 * time.Second):
			t.Fatal("metrics_set did not return within 10 s of the member's report")
		}
		if err != nil {
			t.Fatalf("tools/call metrics_set: %v", err)
		}
		if elapsed := time.Since(sent); elapsed >= 5*time.Second {
			t.Errorf("metrics_set returned %s after the member's report, want at once: every member is done", elapsed)
		}
		result := resultJSON(t, res)
		var waited struct {
			Fleet *struct {
				Name    string          `json:"name"`
				Metrics json.RawMessage `json:"metrics"`
				Change  int64           `json:"change"`
			} `json:"fleet"`
		}
		fleetdtest.Decode(t, result, &waited)
		if waited.Fleet == nil || waited.Fleet.Name != "prod" || waited.Fleet.Change == 0 ||
			!jsonEqual(t, waited.Fleet.Metrics, []byte(`{"enabled":true,"interval_seconds":5}`)) {
			t.Errorf("result %s, want the fleet prod with its new metrics and change", result)
		}
		got := metricsWaitedByDID(t, result)
		if len(got) != 2 {
			t.Fatalf("devices %+v, want the two members", got)
		}
		if d := got[did(1)]; !d.Done || d.State != "online" || !jsonEqual(t, d.Metrics, []byte(active)) {
			t.Errorf("the member that reports is %+v, want done, Online, with the metrics %s", d, active)
		}
		if d := got[did(2)]; !d.Done || d.State != "enrolled" || string(d.Metrics) != "null" {
			t.Errorf("the member that never reported is %+v, want done, Enrolled, with the metrics null", d)
		}
	})

	for _, tt := range []struct {
		tool      string
		arguments map[string]any
	}{
		{"metrics_set", map[string]any{"device": did(1), "enabled": false, "wait_seconds": 10}},
		{"metrics_clear", map[string]any{"did": did(1), "wait_seconds": 10}},
	} {
		t.Run(tt.tool+" of a device waits for that device", func(t *testing.T) {
			start := time.Now()
			result := resultJSON(t, callTool(t, session, tt.tool, tt.arguments))
			if elapsed := time.Since(start); elapsed >= 5*time.Second {
				t.Errorf("%s returned after %s, want at once: the device is done", tt.tool, elapsed)
			}
			var waited struct {
				Device *struct {
					DID    string `json:"did"`
					Change int64  `json:"change"`
				} `json:"device"`
				Fleet json.RawMessage `json:"fleet"`
			}
			fleetdtest.Decode(t, result, &waited)
			if waited.Device == nil || waited.Device.DID != did(1) || waited.Device.Change == 0 || waited.Fleet != nil {
				t.Errorf("result %s, want the device %s with its change and no fleet", result, did(1))
			}
			got := metricsWaitedByDID(t, result)
			if d := got[did(1)]; len(got) != 1 || !d.Done || d.State != "online" || !jsonEqual(t, d.Metrics, []byte(active)) {
				t.Errorf("devices %+v, want %s alone, done, Online, with the metrics %s", got, did(1), active)
			}
		})
	}

	t.Run("without wait_seconds the result is the device alone", func(t *testing.T) {
		got := resultJSON(t, callTool(t, session, "metrics_clear", map[string]any{"did": did(1)}))
		var result map[string]any
		fleetdtest.Decode(t, got, &result)
		if _, ok := result["devices"]; ok || result["did"] != did(1) {
			t.Errorf("result %s, want the device object alone", got)
		}
	})
}

func TestMetricsToolsWhoseWaitRunsOutReturnTheTimeoutWithTheDevicesAndKeepTheChange(t *testing.T) {
	// The member that reports runs an agent whose report carries no metrics.
	svc := startFleetOfTwoWithAReport(t, testutil.InventoryReport(did(1), laterChange))
	session := connect(t, svc, svc.AdminToken)
	tests := []struct {
		name      string
		tool      string
		arguments map[string]any
		dids      []string
		kept      func(t *testing.T)
	}{
		{"metrics_set of a fleet", "metrics_set", map[string]any{"fleet": "prod", "enabled": true, "wait_seconds": 2}, []string{did(1), did(2)}, func(t *testing.T) {
			var fleet struct {
				Metrics json.RawMessage `json:"metrics"`
			}
			fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/fleets/prod", nil, http.StatusOK), &fleet)
			if !jsonEqual(t, fleet.Metrics, []byte(`{"enabled":true,"interval_seconds":10}`)) {
				t.Errorf("the fleet's metrics are %s after the timeout, want on at 10 s: the change stays accepted", fleet.Metrics)
			}
		}},
		{"metrics_set of a device", "metrics_set", map[string]any{"device": did(1), "enabled": true, "interval_seconds": 2, "wait_seconds": 2}, []string{did(1)}, func(t *testing.T) {
			var device struct {
				MetricsOverride json.RawMessage `json:"metrics_override"`
			}
			fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices/"+did(1), nil, http.StatusOK), &device)
			if !jsonEqual(t, device.MetricsOverride, []byte(`{"enabled":true,"interval_seconds":2}`)) {
				t.Errorf("the device's metrics_override is %s after the timeout, want on at 2 s: the change stays accepted", device.MetricsOverride)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now()
			res := callTool(t, session, tt.tool, tt.arguments)
			if elapsed := time.Since(start); elapsed < 2*time.Second || elapsed > 4*time.Second {
				t.Errorf("%s with wait_seconds 2 returned after %s, want 2 to 4 s", tt.tool, elapsed)
			}
			if !res.IsError {
				t.Fatalf("%s returned %s, want the timeout: a device reports no metrics", tt.tool, resultText(t, res))
			}
			if e := toolError(t, res); e.Error.ErrorType != "timeout" || e.Error.Code != http.StatusGatewayTimeout || e.Error.Message == "" {
				t.Errorf("error = %+v, want the code 504, a message and error_type timeout", e.Error)
			}
			got := metricsWaitedByDID(t, []byte(resultText(t, res)))
			if len(got) != len(tt.dids) {
				t.Fatalf("devices %+v, want %v", got, tt.dids)
			}
			if d := got[did(1)]; d.Done || d.State != "online" || string(d.Metrics) != "null" {
				t.Errorf("the device that reports no metrics is %+v, want not done, Online, with the metrics null", d)
			}
			if d, ok := got[did(2)]; ok && (!d.Done || d.State != "enrolled") {
				t.Errorf("the member that never reported is %+v, want done and Enrolled", d)
			}
			tt.kept(t)
		})
	}
}

func TestMetricsToolsTakeAWaitOfOneToThreeHundredSecondsAndRefuseAnyOtherAndChangeNothing(t *testing.T) {
	svc := startFleetOfTwo(t)
	session := connect(t, svc, svc.AdminToken)
	calls := []struct {
		name      string
		tool      string
		arguments map[string]any
	}{
		{"metrics_set of a fleet", "metrics_set", map[string]any{"fleet": "prod", "enabled": true}},
		{"metrics_set of a device", "metrics_set", map[string]any{"device": did(1), "enabled": false}},
		{"metrics_clear", "metrics_clear", map[string]any{"did": did(1)}},
	}
	with := func(arguments map[string]any, wait any) map[string]any {
		out := map[string]any{"wait_seconds": wait}
		for k, v := range arguments {
			out[k] = v
		}
		return out
	}
	for _, c := range calls {
		for _, wait := range []any{0, 301, 1.5} {
			t.Run(fmt.Sprintf("%s refuses %v", c.name, wait), func(t *testing.T) {
				before := fleetState(t, svc)
				envelope := toolError(t, callTool(t, session, c.tool, with(c.arguments, wait)))
				if envelope.Error.ErrorType != "invalid-request" || envelope.Error.Code != http.StatusBadRequest ||
					!strings.Contains(envelope.Error.Message, "wait_seconds") {
					t.Errorf("wait_seconds %v: error %+v, want 400 invalid-request naming wait_seconds", wait, envelope.Error)
				}
				if after := fleetState(t, svc); after != before {
					t.Errorf("wait_seconds %v changed the fleet service:\nbefore %s\nafter  %s", wait, before, after)
				}
			})
		}
		for _, wait := range []any{1, 300} {
			t.Run(fmt.Sprintf("%s takes %v", c.name, wait), func(t *testing.T) {
				// Neither member ever reported, so each is done at once.
				if res := callTool(t, session, c.tool, with(c.arguments, wait)); res.IsError {
					t.Errorf("wait_seconds %v: refused: %s", wait, resultText(t, res))
				}
			})
		}
	}

	tools := registeredTools(t)
	for _, name := range []string{"metrics_set", "metrics_clear"} {
		prop, ok := tools[name].InputSchema.Properties["wait_seconds"]
		if !ok {
			t.Errorf("%s has no argument wait_seconds", name)
			continue
		}
		if prop["type"] != "integer" || prop["minimum"] != float64(1) || prop["maximum"] != float64(300) {
			t.Errorf("%s: wait_seconds = %v, want an integer from 1 to 300", name, prop)
		}
		if d, _ := prop["description"].(string); d == "" {
			t.Errorf("%s: wait_seconds has no description", name)
		}
		if slices.Contains(tools[name].InputSchema.Required, "wait_seconds") {
			t.Errorf("%s: wait_seconds is required, want optional", name)
		}
	}
}

func TestMetricsToolsThatWouldWaitWithoutThePermissionsToWatchAreRefusedAndChangeNothing(t *testing.T) {
	svc := startFleetOfTwo(t)
	tests := []struct {
		name        string
		tool        string
		arguments   map[string]any
		permissions []string
	}{
		{"metrics_set of a fleet without devices:read", "metrics_set",
			map[string]any{"fleet": "prod", "enabled": true, "wait_seconds": 5}, []string{"fleets:write", "fleets:read"}},
		{"metrics_set of a fleet without fleets:read", "metrics_set",
			map[string]any{"fleet": "prod", "enabled": true, "wait_seconds": 5}, []string{"fleets:write", "devices:read"}},
		{"metrics_set of a device without devices:read", "metrics_set",
			map[string]any{"device": did(1), "enabled": true, "wait_seconds": 5}, []string{"devices:write"}},
		{"metrics_clear without devices:read", "metrics_clear",
			map[string]any{"did": did(1), "wait_seconds": 5}, []string{"devices:write"}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token := svc.CreateToken(t, svc.CreateLocalUser(t, fmt.Sprintf("agent%d", i)), tt.permissions...)
			session := connect(t, svc, token)
			before := fleetState(t, svc)
			res := callTool(t, session, tt.tool, tt.arguments)
			if e := toolError(t, res); e.Error.Code != http.StatusForbidden || e.Error.ErrorType != "forbidden" {
				t.Errorf("error = %+v, want code 403 and error_type forbidden", e.Error)
			}
			if after := fleetState(t, svc); after != before {
				t.Errorf("the fleet service changed:\n%s\nwas\n%s", after, before)
			}
		})
	}
}
