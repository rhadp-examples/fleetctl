package fleetd_test

// The operator's decisions on the changes devices hold back: the fleet
// service lists the held changes of the devices' last reports, stores a
// decision on one with who made it, and gives a device its decisions with
// its desired state. The devices' side is played by clients of the test's
// broker, which publish the reports.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// The held changes the tests' devices report.
const (
	webChange = "app-web-0123456789ab"
	apiChange = "app-api-ba9876543210"
	osChange  = "os-aaaaaaaaaaaa"
)

// approvalEntry is one held change as the fleet service lists it and as it
// answers a decision.
type approvalEntry struct {
	DID       string  `json:"did"`
	ID        string  `json:"id"`
	Kind      string  `json:"kind"`
	Target    string  `json:"target"`
	Summary   string  `json:"summary"`
	State     string  `json:"state"`
	Reason    *string `json:"reason"`
	Decision  *string `json:"decision"`
	DecidedBy *string `json:"decided_by"`
	DecidedAt *string `json:"decided_at"`
}

// approvalKeys are the keys of a listed change.
var approvalKeys = []string{"decided_at", "decided_by", "decision", "did", "id", "kind", "reason", "state", "summary", "target"}

// name is the entry as <did>/<id>.
func (e approvalEntry) name() string { return e.DID + "/" + e.ID }

// decided is the entry's decision with who made it and when, each "null"
// without one.
func (e approvalEntry) decided() string {
	show := func(s *string) string {
		if s == nil {
			return "null"
		}
		return *s
	}
	return show(e.Decision) + " by " + show(e.DecidedBy) + " at " + show(e.DecidedAt)
}

// held is a held change of a device's report, as the app agent lists it.
func held(id, kind, target, summary, state, reason string) string {
	raw, err := json.Marshal(map[string]string{
		"id": id, "kind": kind, "target": target, "summary": summary, "state": state, "reason": reason,
		"operator": "none", "device": "approved",
	})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// The held changes of the tests, waiting for the operator.
var (
	heldWeb = held(webChange, "app", "web", "restart web for revision 0123456789ab", "awaiting-approval", "operator-approval-missing")
	heldAPI = held(apiChange, "app", "api", "restart api for revision ba9876543210", "awaiting-approval", "device-not-safe")
	heldOS  = held(osChange, "os", "os", "reboot into aaaaaaaaaaaa", "awaiting-approval", "operator-approval-missing")
)

// holding is a report of the device did whose changes are the entries
// changes, each already JSON.
func holding(did string, changes ...string) string {
	return report(did, `"changes":[`+strings.Join(changes, ",")+`]`)
}

// decodeApproval reads one listed change, and fails the test unless it has
// the keys of one and no other.
func decodeApproval(t *testing.T, raw []byte) approvalEntry {
	t.Helper()
	if got := keysOf(t, raw); !reflect.DeepEqual(got, approvalKeys) {
		t.Fatalf("the change %s has the keys %v, want %v", raw, got, approvalKeys)
	}
	var e approvalEntry
	fleetdtest.Decode(t, raw, &e)
	return e
}

// listApprovals reads the list of held changes with token and the query,
// such as "?did=…", and returns its entries and the cursor of the next page,
// empty without one. It fails the test unless the answer is 200 and an
// object of approvals, an array, and at most the cursor.
func listApprovals(t *testing.T, svc *fleetdtest.Service, token, query string) ([]approvalEntry, string) {
	t.Helper()
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/approvals"+query, token, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/approvals%s: status %d, want 200: %s", query, status, raw)
	}
	var page struct {
		Approvals  []json.RawMessage `json:"approvals"`
		NextCursor string            `json:"next_cursor"`
	}
	fleetdtest.Decode(t, raw, &page)
	keys := keysOf(t, raw)
	if page.Approvals == nil || !slices.Contains(keys, "approvals") || len(keys) > 2 || (len(keys) == 2 && page.NextCursor == "") {
		t.Fatalf("GET /api/v1/approvals%s answered %s, want an object of approvals, an array, and at most next_cursor", query, raw)
	}
	entries := []approvalEntry{}
	for _, item := range page.Approvals {
		entries = append(entries, decodeApproval(t, item))
	}
	return entries, page.NextCursor
}

// namesOf are the entries as <did>/<id>, in their order.
func namesOf(entries []approvalEntry) []string {
	names := []string{}
	for _, e := range entries {
		names = append(names, e.name())
	}
	return names
}

// waitForApprovals waits until the list of every held change holds the
// changes want, each <did>/<id>, in that order, and returns them. A report
// is worked in after it was published, so a test waits for what it brings.
func waitForApprovals(t *testing.T, svc *fleetdtest.Service, want ...string) []approvalEntry {
	t.Helper()
	deadline := time.Now().Add(reportPatience)
	for {
		entries, _ := listApprovals(t, svc, svc.AdminToken, "?limit=1000")
		if slices.Equal(namesOf(entries), want) {
			return entries
		}
		if time.Now().After(deadline) {
			t.Fatalf("the held changes listed after %s are %v, want %v", reportPatience, namesOf(entries), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// reports has the device of the client publish the report, which the test
// then waits to see worked in.
func reports(t *testing.T, device *fleetdtest.Client, report string) {
	t.Helper()
	device.Publish(t, fleetdtest.InventoryPublication(device.CommonName, []byte(report)))
}

// decisionPath is the path of the decision verb, approve or deny, on the
// change of the device did.
func decisionPath(did, change, verb string) string {
	return "/api/v1/approvals/" + did + "/" + change + "/" + verb
}

// decide posts the decision verb on the change of the device did with token,
// and returns the entry of the answer, which must be 200.
func decide(t *testing.T, svc *fleetdtest.Service, token, did, change, verb string, body any) approvalEntry {
	t.Helper()
	status, raw := svc.Do(t, http.MethodPost, decisionPath(did, change, verb), token, body)
	if status != http.StatusOK {
		t.Fatalf("POST %s: status %d, want 200: %s", decisionPath(did, change, verb), status, raw)
	}
	return decodeApproval(t, raw)
}

// expectRefused fails the test unless the answer is the refusal status with
// the error type errorType.
func expectRefused(t *testing.T, what string, status int, raw []byte, want int, errorType string) {
	t.Helper()
	if status != want {
		t.Errorf("%s: status %d, want %d: %s", what, status, want, raw)
		return
	}
	if e := fleetdtest.DecodeError(t, raw); e.Error.ErrorType != errorType || e.Error.Code != want || e.Error.Message == "" {
		t.Errorf("%s: the refusal is %s, want the code %d, the error type %s and a message", what, raw, want, errorType)
	}
}

// deliveredApprovals asks for the desired state of the client's device and
// returns the decisions it carries, each "<id>=<decision>". It fails the
// test unless approvals is an array of objects of id and decision alone.
func deliveredApprovals(t *testing.T, device *fleetdtest.Client) []string {
	t.Helper()
	_, raw := desiredOf(t, device, device.CommonName)
	var state struct {
		Approvals []json.RawMessage `json:"approvals"`
	}
	fleetdtest.Decode(t, raw, &state)
	if state.Approvals == nil {
		t.Fatalf("the desired state %s carries no array approvals", raw)
	}
	decisions := []string{}
	for _, item := range state.Approvals {
		if got, want := keysOf(t, item), []string{"decision", "id"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("the delivered decision %s has the keys %v, want %v", item, got, want)
		}
		var d struct {
			ID       string `json:"id"`
			Decision string `json:"decision"`
		}
		fleetdtest.Decode(t, item, &d)
		decisions = append(decisions, d.ID+"="+d.Decision)
	}
	return decisions
}

// auditedDecision is an audit entry of a decision.
type auditedDecision struct {
	User       string `json:"user"`
	Credential struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"credential"`
	Action    string `json:"action"`
	Resource  string `json:"resource"`
	RequestID string `json:"request_id"`
}

// auditLog returns the audit log's entries, oldest first.
func auditLog(t *testing.T, svc *fleetdtest.Service) []auditedDecision {
	t.Helper()
	var page struct {
		Items []auditedDecision `json:"items"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/audit?limit=1000", nil, http.StatusOK), &page)
	slices.Reverse(page.Items)
	return page.Items
}

// auditedDecisions returns the audit log's entries of the actions approval.…,
// oldest first.
func auditedDecisions(t *testing.T, svc *fleetdtest.Service) []auditedDecision {
	t.Helper()
	found := []auditedDecision{}
	for _, e := range auditLog(t, svc) {
		if strings.HasPrefix(e.Action, "approval.") {
			found = append(found, e)
		}
	}
	return found
}

// tokenWithID creates a personal access token for userID that carries
// permissions and returns its plaintext and its id.
func tokenWithID(t *testing.T, svc *fleetdtest.Service, userID string, permissions ...string) (token, id string) {
	t.Helper()
	raw := mustDo(t, svc, http.MethodPost, "/api/v1/users/"+userID+"/tokens", map[string]any{
		"name": "decider", "permissions": permissions,
	}, http.StatusCreated)
	var tok struct {
		Token   string `json:"token"`
		TokenID string `json:"token_id"`
	}
	fleetdtest.Decode(t, raw, &tok)
	if tok.Token == "" || tok.TokenID == "" {
		t.Fatalf("the token was answered as %s, want its plaintext and its id", raw)
	}
	return tok.Token, tok.TokenID
}

// apiKeyOf gives userID an API key, as apikit's login does, through the
// database handle, and returns its plaintext and its id.
func apiKeyOf(t *testing.T, svc *fleetdtest.Service, userID string) (key, id string) {
	t.Helper()
	res, err := apikit.GenerateAPIKey(svc.Server.DB().SqlDB, userID, 0, svc.Server.Echo().Logger)
	if err != nil {
		t.Fatalf("create an API key for %s: %v", userID, err)
	}
	return res.FullKey, res.KeyID
}

// startHolding starts a broker and a fleet service on the clock, which sends
// no nudge for a change of a desired state, enrolls firstApproved, and
// connects a client with the device's certificate that is subscribed to what
// the fleet service sends the device and has reported the held changes.
func startHolding(t *testing.T, clock *stepClock, changes ...string) (*fleetdtest.Broker, *fleetdtest.Service, *fleetdtest.Client) {
	t.Helper()
	b, svc, device := startWithDevice(t, fleetdtest.Config{NoNudges: true, Now: clock.Now})
	device.Subscribe(t, "fleet/"+firstApproved)
	reports(t, device, holding(firstApproved, changes...))
	waitForReport(t, svc, firstApproved, holding(firstApproved, changes...))
	return b, svc, device
}

func TestListsTheHeldChangesOfTheDevicesLastReportsInTheOrderOfDeviceAndChange(t *testing.T) {
	clock := newStepClock()
	b, svc, first := startWithDevice(t, fleetdtest.Config{Now: clock.Now})
	approve(t, svc, secondApproved)
	second := b.Connect(t, secondApproved)

	if entries, next := listApprovals(t, svc, svc.AdminToken, ""); len(entries) != 0 || next != "" {
		t.Fatalf("before any report the list holds %v and the cursor %q, want neither", namesOf(entries), next)
	}

	// The first device holds two changes and the second one. The entry a
	// device lists for a desired state it could not read is no held change.
	reports(t, first, holding(firstApproved, heldWeb, heldOS,
		`{"kind":"desired-state","state":"failed","reason":"invalid-desired-state"}`))
	reports(t, second, holding(secondApproved, heldAPI))
	want := []string{secondApproved + "/" + apiChange, firstApproved + "/" + webChange, firstApproved + "/" + osChange}
	sort.Strings(want)
	entries := waitForApprovals(t, svc, want...)

	reason := func(s string) *string { return &s }
	listed := map[string]approvalEntry{}
	for _, e := range entries {
		listed[e.name()] = e
	}
	for _, w := range []approvalEntry{
		{DID: firstApproved, ID: webChange, Kind: "app", Target: "web", Summary: "restart web for revision 0123456789ab", State: "awaiting-approval", Reason: reason("operator-approval-missing")},
		{DID: firstApproved, ID: osChange, Kind: "os", Target: "os", Summary: "reboot into aaaaaaaaaaaa", State: "awaiting-approval", Reason: reason("operator-approval-missing")},
		{DID: secondApproved, ID: apiChange, Kind: "app", Target: "api", Summary: "restart api for revision ba9876543210", State: "awaiting-approval", Reason: reason("device-not-safe")},
	} {
		if got := listed[w.name()]; !reflect.DeepEqual(got, w) {
			t.Errorf("the change %s is listed as %+v (reason %v), want %+v with no decision", w.name(), got, got.Reason, w)
		}
	}

	t.Run("one device's changes", func(t *testing.T) {
		got, next := listApprovals(t, svc, svc.AdminToken, "?did="+firstApproved)
		if want := []string{firstApproved + "/" + webChange, firstApproved + "/" + osChange}; !slices.Equal(namesOf(got), want) || next != "" {
			t.Errorf("the changes of %s are %v with the cursor %q, want %v and none", firstApproved, namesOf(got), next, want)
		}
		got, _ = listApprovals(t, svc, svc.AdminToken, "?did="+neverEnrolled)
		if len(got) != 0 {
			t.Errorf("the changes of a DID no device has are %v, want none", namesOf(got))
		}
	})

	t.Run("pages", func(t *testing.T) {
		page, next := listApprovals(t, svc, svc.AdminToken, "?limit=2")
		if !slices.Equal(namesOf(page), want[:2]) || next == "" {
			t.Fatalf("the first page of two is %v with the cursor %q, want %v and a cursor", namesOf(page), next, want[:2])
		}
		rest, last := listApprovals(t, svc, svc.AdminToken, "?limit=2&cursor="+next)
		if !slices.Equal(namesOf(rest), want[2:]) || last != "" {
			t.Errorf("the second page is %v with the cursor %q, want %v and none", namesOf(rest), last, want[2:])
		}
		// A page of one device's changes goes on within that device.
		page, next = listApprovals(t, svc, svc.AdminToken, "?limit=1&did="+firstApproved)
		rest, _ = listApprovals(t, svc, svc.AdminToken, "?limit=1&did="+firstApproved+"&cursor="+next)
		if got, want := namesOf(append(page, rest...)), []string{firstApproved + "/" + webChange, firstApproved + "/" + osChange}; !slices.Equal(got, want) {
			t.Errorf("the two pages of one of %s are %v, want %v", firstApproved, got, want)
		}
		for _, query := range []string{"?limit=0", "?limit=1001", "?limit=two", "?cursor=nonsense", "?cursor=" + "djE6ZGV2aWNlczp4"} {
			status, raw := svc.Do(t, http.MethodGet, "/api/v1/approvals"+query, svc.AdminToken, nil)
			expectRefused(t, "GET /api/v1/approvals"+query, status, raw, http.StatusBadRequest, "invalid-request")
		}
	})

	// A device that is away is listed with what its last report held.
	clock.Advance(time.Hour)
	if d := showDevice(t, svc, firstApproved); d.State != "offline" {
		t.Fatalf("an hour after its report the device is %s, want Offline", d.State)
	}
	if got, _ := listApprovals(t, svc, svc.AdminToken, ""); !slices.Equal(namesOf(got), want) {
		t.Errorf("with the devices Offline the list holds %v, want %v still", namesOf(got), want)
	}

	// A change a later report no longer lists is no longer listed, and the
	// other devices' changes stay.
	reports(t, first, holding(firstApproved, heldOS))
	waitForApprovals(t, svc, secondApproved+"/"+apiChange, firstApproved+"/"+osChange)
	reports(t, first, report(firstApproved))
	waitForApprovals(t, svc, secondApproved+"/"+apiChange)
}

func TestTakesAsHeldOnlyTheWellFormedChangesOfAReportAndNoMoreThanItsLimit(t *testing.T) {
	_, svc, device := startWithDevice(t, fleetdtest.Config{})

	// What a device reports is the device's word: only an entry with an id
	// of the characters a change id is made of, of 300 at most, in a state a
	// held change has, is taken, and its texts are cut.
	long := strings.Repeat("a", 300)
	reports(t, device, holding(firstApproved,
		held("app-a/b", "app", "a", "restart a", "awaiting-approval", "operator-approval-missing"),
		held("app a", "app", "a", "restart a", "awaiting-approval", "operator-approval-missing"),
		held("", "app", "a", "restart a", "awaiting-approval", "operator-approval-missing"),
		held(long+"a", "app", "a", "restart a", "awaiting-approval", "operator-approval-missing"),
		held("app-running-000000000000", "app", "a", "restart a", "activating", "operator-approval-missing"),
		`{"id":7,"state":"awaiting-approval"}`, `"app-text"`, `null`,
		held(long, "app", "a", strings.Repeat("s", 5000), "awaiting-approval", "operator-approval-missing"),
		held("app-denied-000000000000", "app", "denied", "restart denied", "denied", "operator-denied"),
		held("app-denied-000000000000", "app", "again", "listed twice", "awaiting-approval", "operator-approval-missing"),
		`{"id":"app-bare-000000000000","state":"awaiting-approval","kind":7,"summary":null}`,
	))
	entries := waitForApprovals(t, svc,
		firstApproved+"/"+long, firstApproved+"/app-bare-000000000000", firstApproved+"/app-denied-000000000000")
	if got := entries[0].Summary; len(got) >= 5000 || !strings.HasPrefix(got, "sss") {
		t.Errorf("a summary of 5000 characters is listed with %d, want it cut", len(got))
	}
	if e := entries[1]; e.Kind != "" || e.Target != "" || e.Summary != "" || e.Reason != nil {
		t.Errorf("an entry without texts is listed as %+v, want empty texts and no reason", e)
	}
	if e := entries[2]; e.State != "denied" || e.Target != "denied" {
		t.Errorf("an id listed twice is listed as %+v, want its first entry, Denied", e)
	}

	// A report whose changes are no list holds none.
	reports(t, device, report(firstApproved, `"changes":{"id":"app-web-0123456789ab","state":"awaiting-approval"}`))
	waitForApprovals(t, svc)

	many := []string{}
	for i := range 300 {
		many = append(many, held(fmt.Sprintf("app-n%03d-000000000000", i), "app", "n", "restart n", "awaiting-approval", "operator-approval-missing"))
	}
	reports(t, device, holding(firstApproved, many...))
	deadline := time.Now().Add(reportPatience)
	for {
		entries, next := listApprovals(t, svc, svc.AdminToken, "?limit=1000")
		if len(entries) == 256 && next == "" && entries[0].ID == "app-n000-000000000000" && entries[255].ID == "app-n255-000000000000" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("of 300 held changes of one report %d are listed, want the first 256", len(entries))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestADecisionIsStoredWithWhoMadeItAndWhenRecordedNudgedAndDeliveredToTheDevice(t *testing.T) {
	clock := newStepClock()
	_, svc, device := startHolding(t, clock, heldWeb, heldOS)
	before := waitForApprovals(t, svc, firstApproved+"/"+webChange, firstApproved+"/"+osChange)
	operator := svc.CreateLocalUser(t, "operator")
	token, tokenID := tokenWithID(t, svc, operator, "approvals:write")
	keyUser := svc.CreateLocalUser(t, "keyholder")
	key, keyID := apiKeyOf(t, svc, keyUser)

	if got := deliveredApprovals(t, device); len(got) != 0 {
		t.Fatalf("before any decision the desired state carries the decisions %v, want none", got)
	}
	expectNothing(t, device, "before any decision")

	// Approved with a personal access token.
	at := clock.Now().UTC().Format(time.RFC3339)
	approved := decide(t, svc, token, firstApproved, webChange, "approve", nil)
	if want := "approved by " + operator + " at " + at; approved.decided() != want {
		t.Errorf("the approval is answered as decided %s, want %s", approved.decided(), want)
	}
	asListed := before[0]
	asListed.Decision, asListed.DecidedBy, asListed.DecidedAt = approved.Decision, approved.DecidedBy, approved.DecidedAt
	if !reflect.DeepEqual(approved, asListed) {
		t.Errorf("the approval is answered as %+v, want the listed change with the decision, %+v", approved, asListed)
	}
	nextNudge(t, device, nudgePatience)
	expectNothing(t, device, "after the one nudge of the approval")
	if got, want := deliveredApprovals(t, device), []string{webChange + "=approved"}; !slices.Equal(got, want) {
		t.Errorf("after the approval the desired state carries %v, want %v", got, want)
	}
	if listed, _ := listApprovals(t, svc, svc.AdminToken, "?did="+firstApproved); !reflect.DeepEqual(listed[0], approved) || listed[1].Decision != nil {
		t.Errorf("after the approval the list holds %+v, want the approved change as answered and the other undecided", listed)
	}

	// Denied with an API key, a moment later and with an empty object as the
	// body: the decision before is replaced.
	clock.Advance(90 * time.Second)
	later := clock.Now().UTC().Format(time.RFC3339)
	denied := decide(t, svc, key, firstApproved, webChange, "deny", map[string]any{})
	if want := "denied by " + keyUser + " at " + later; denied.decided() != want || later == at {
		t.Errorf("the denial is answered as decided %s, want %s", denied.decided(), want)
	}
	nextNudge(t, device, nudgePatience)
	expectNothing(t, device, "after the one nudge of the denial")
	if got, want := deliveredApprovals(t, device), []string{webChange + "=denied"}; !slices.Equal(got, want) {
		t.Errorf("after the denial the desired state carries %v, want %v", got, want)
	}

	// Every stored decision of the device is delivered, in the order of the
	// ids, and none of another change.
	byAdmin := decide(t, svc, svc.AdminToken, firstApproved, osChange, "approve", nil)
	if want := "approved by admin-token at " + later; byAdmin.decided() != want {
		t.Errorf("the admin token's approval is answered as decided %s, want %s", byAdmin.decided(), want)
	}
	nextNudge(t, device, nudgePatience)
	if got, want := deliveredApprovals(t, device), []string{webChange + "=denied", osChange + "=approved"}; !slices.Equal(got, want) {
		t.Errorf("after both decisions the desired state carries %v, want %v", got, want)
	}

	recorded := auditedDecisions(t, svc)
	want := []struct{ action, resource, user, kind, id string }{
		{"approval.approve", "approvals/" + firstApproved + "/" + webChange, operator, "pat", tokenID},
		{"approval.deny", "approvals/" + firstApproved + "/" + webChange, keyUser, "api_key", keyID},
		{"approval.approve", "approvals/" + firstApproved + "/" + osChange, "admin-token", "admin_token", ""},
	}
	if len(recorded) != len(want) {
		t.Fatalf("the audit log holds the decisions %+v, want %d of them", recorded, len(want))
	}
	for i, w := range want {
		e := recorded[i]
		if e.Action != w.action || e.Resource != w.resource || e.User != w.user || e.Credential.Kind != w.kind || e.Credential.ID != w.id {
			t.Errorf("decision %d is recorded as %+v, want %+v", i+1, e, w)
		}
	}

	// A body that is more than an empty object is refused, and decides
	// nothing.
	status, raw := svc.Do(t, http.MethodPost, decisionPath(firstApproved, osChange, "deny"), svc.AdminToken, map[string]any{"why": "no"})
	expectRefused(t, "a decision with a body", status, raw, http.StatusBadRequest, "invalid-request")
	if got, want := deliveredApprovals(t, device), []string{webChange + "=denied", osChange + "=approved"}; !slices.Equal(got, want) {
		t.Errorf("after a refused body the desired state carries %v, want %v", got, want)
	}
}

func TestADecisionIsStoredAndAnsweredWithoutABrokerConnection(t *testing.T) {
	b, svc, _ := startHolding(t, newStepClock(), heldWeb)
	waitForApprovals(t, svc, firstApproved+"/"+webChange)
	b.Stop(t)
	deadline := time.Now().Add(listPatience)
	for readStatus(t, svc).Broker != "unreachable" {
		if time.Now().After(deadline) {
			t.Fatalf("the fleet service still says it is connected %s after its broker stopped", listPatience)
		}
		time.Sleep(10 * time.Millisecond)
	}

	approved := decide(t, svc, svc.AdminToken, firstApproved, webChange, "approve", nil)
	if approved.Decision == nil || *approved.Decision != "approved" {
		t.Errorf("without a broker the approval is answered as %+v, want it approved", approved)
	}
	if listed, _ := listApprovals(t, svc, svc.AdminToken, ""); len(listed) != 1 || !reflect.DeepEqual(listed[0], approved) {
		t.Errorf("without a broker the list holds %+v, want the approved change", listed)
	}
}

// waitUntilConnected waits until the fleet service says that it reaches its
// devices through the broker.
func waitUntilConnected(t *testing.T, svc *fleetdtest.Service) {
	t.Helper()
	deadline := time.Now().Add(listPatience)
	for readStatus(t, svc).Broker != "connected" {
		if time.Now().After(deadline) {
			t.Fatalf("the fleet service is not connected to its broker after %s", listPatience)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestADecisionHoldsThroughTimeAndARestartUntilAReportNoLongerListsTheChange(t *testing.T) {
	clock := newStepClock()
	b, svc, device := startHolding(t, clock, heldWeb, heldOS)
	waitForApprovals(t, svc, firstApproved+"/"+webChange, firstApproved+"/"+osChange)
	approved := decide(t, svc, svc.AdminToken, firstApproved, webChange, "approve", nil)
	nextNudge(t, device, nudgePatience)

	// 400 days and a restart later the decision is the one that was made.
	clock.Advance(400 * 24 * time.Hour)
	svc.Stop(t)
	svc = fleetdtest.StartWith(t, fleetdtest.Config{Dir: svc.Dir, AdminToken: svc.AdminToken, Broker: b, NoNudges: true, Now: clock.Now})
	waitUntilConnected(t, svc)
	if got, want := deliveredApprovals(t, device), []string{webChange + "=approved"}; !slices.Equal(got, want) {
		t.Errorf("400 days and a restart later the desired state carries %v, want %v", got, want)
	}
	if listed, _ := listApprovals(t, svc, svc.AdminToken, ""); len(listed) != 2 || !reflect.DeepEqual(listed[0], approved) {
		t.Errorf("400 days and a restart later the list holds %+v, want the change as it was approved, %+v", listed, approved)
	}

	// A report that lists the change still, with whatever else, keeps it.
	reports(t, device, holding(firstApproved, heldWeb))
	waitForApprovals(t, svc, firstApproved+"/"+webChange)
	if got, want := deliveredApprovals(t, device), []string{webChange + "=approved"}; !slices.Equal(got, want) {
		t.Errorf("after a report that still lists the change the desired state carries %v, want %v", got, want)
	}

	// The report that no longer lists it ends the decision.
	reports(t, device, holding(firstApproved))
	waitForApprovals(t, svc)
	if got := deliveredApprovals(t, device); len(got) != 0 {
		t.Errorf("after a report without the change the desired state carries %v, want no decision", got)
	}

	// The same id listed again is a change nobody decided.
	reports(t, device, holding(firstApproved, heldWeb))
	again := waitForApprovals(t, svc, firstApproved+"/"+webChange)[0]
	if again.decided() != "null by null at null" {
		t.Errorf("the change listed again is decided %s, want no decision", again.decided())
	}
	if got := deliveredApprovals(t, device); len(got) != 0 {
		t.Errorf("with the change listed again the desired state carries %v, want no decision", got)
	}
}

func TestAReportOfAnAgentThatHasWorkedOutNoDesiredStateYetEndsNoDecision(t *testing.T) {
	clock := newStepClock()
	_, svc, device := startHolding(t, clock, heldWeb, heldOS)
	waitForApprovals(t, svc, firstApproved+"/"+webChange, firstApproved+"/"+osChange)
	approved := decide(t, svc, svc.AdminToken, firstApproved, webChange, "approve", nil)

	// An agent that starts reports before it has worked out its desired
	// state: for the change 0, and with no held change. What it held before
	// is not over by that.
	starting := report(firstApproved, `"desired_change":0`, `"changes":[]`)
	reports(t, device, starting)
	waitForReport(t, svc, firstApproved, starting)
	clock.Advance(time.Second)
	again := holding(firstApproved, heldWeb)
	reports(t, device, again)
	waitForReport(t, svc, firstApproved, again)
	listed := waitForApprovals(t, svc, firstApproved+"/"+webChange)
	if !reflect.DeepEqual(listed[0], approved) {
		t.Errorf("after the report of a starting agent the list holds %+v, want the change as it was approved, %+v", listed[0], approved)
	}
	if got, want := deliveredApprovals(t, device), []string{webChange + "=approved"}; !slices.Equal(got, want) {
		t.Errorf("after the report of a starting agent the desired state carries %v, want %v", got, want)
	}

	// A report for a desired state the agent worked out ends what it no
	// longer lists.
	reports(t, device, report(firstApproved, `"desired_change":3`, `"changes":[]`))
	waitForApprovals(t, svc)
	if got := deliveredApprovals(t, device); len(got) != 0 {
		t.Errorf("after a report without the change the desired state carries %v, want no decision", got)
	}
}

func TestRefusesADecisionOnAChangeTheDevicesLastReportNoLongerLists(t *testing.T) {
	_, svc, device := startHolding(t, newStepClock(), heldWeb, heldOS)
	waitForApprovals(t, svc, firstApproved+"/"+webChange, firstApproved+"/"+osChange)
	decide(t, svc, svc.AdminToken, firstApproved, webChange, "approve", nil)
	nextNudge(t, device, nudgePatience)
	reports(t, device, holding(firstApproved, heldOS))
	waitForApprovals(t, svc, firstApproved+"/"+osChange)
	recorded := auditCount(t, svc)

	for _, verb := range []string{"approve", "deny"} {
		status, raw := svc.Do(t, http.MethodPost, decisionPath(firstApproved, webChange, verb), svc.AdminToken, nil)
		expectRefused(t, verb+" a change that is over", status, raw, http.StatusConflict, "wrong-state")
	}

	if n := auditCount(t, svc); n != recorded {
		t.Errorf("the audit log holds %d entries after the refusals, want %d as before", n, recorded)
	}
	expectNothing(t, device, "after the refused decisions")
	if got := deliveredApprovals(t, device); len(got) != 0 {
		t.Errorf("after the refused decisions the desired state carries %v, want none", got)
	}
	// The change is pending again once a report lists it, undecided.
	reports(t, device, holding(firstApproved, heldWeb, heldOS))
	if again := waitForApprovals(t, svc, firstApproved+"/"+webChange, firstApproved+"/"+osChange)[0]; again.decided() != "null by null at null" {
		t.Errorf("the change listed again is decided %s, want no decision", again.decided())
	}
}

func TestRefusesADecisionOnAChangeNeverListedAndOnNoDeviceAndForgetsADeletedDevicesChanges(t *testing.T) {
	_, svc, device := startHolding(t, newStepClock(), heldWeb, heldOS)
	waitForApprovals(t, svc, firstApproved+"/"+webChange, firstApproved+"/"+osChange)
	recorded := auditCount(t, svc)

	for _, tt := range []struct {
		name, did, change, errorType string
	}{
		{"a change the device never listed", firstApproved, apiChange, "unknown-change"},
		{"an id no device could list", firstApproved, "app%20web", "unknown-change"},
		{"a DID no device has", neverEnrolled, webChange, "unknown-device"},
		{"a DID that is none", "nobody", webChange, "unknown-device"},
	} {
		for _, verb := range []string{"approve", "deny"} {
			status, raw := svc.Do(t, http.MethodPost, decisionPath(tt.did, tt.change, verb), svc.AdminToken, nil)
			expectRefused(t, verb+" "+tt.name, status, raw, http.StatusNotFound, tt.errorType)
		}
	}
	if n := auditCount(t, svc); n != recorded {
		t.Errorf("the audit log holds %d entries after the refusals, want %d as before", n, recorded)
	}
	expectNothing(t, device, "after the refused decisions")
	if listed := waitForApprovals(t, svc, firstApproved+"/"+webChange, firstApproved+"/"+osChange); listed[0].Decision != nil || listed[1].Decision != nil {
		t.Errorf("after the refused decisions the list holds %+v, want both changes undecided", listed)
	}

	// One change is over and one pending when the device is deleted: both
	// go with it, and a device enrolled under the DID again never listed
	// either.
	reports(t, device, holding(firstApproved, heldOS))
	waitForApprovals(t, svc, firstApproved+"/"+osChange)
	mustDo(t, svc, http.MethodDelete, "/api/v1/devices/"+firstApproved, nil, http.StatusNoContent)
	if listed, _ := listApprovals(t, svc, svc.AdminToken, ""); len(listed) != 0 {
		t.Errorf("after its device was deleted the list holds %v, want nothing", namesOf(listed))
	}
	status, raw := svc.Do(t, http.MethodPost, decisionPath(firstApproved, osChange, "approve"), svc.AdminToken, nil)
	expectRefused(t, "approve a change of a deleted device", status, raw, http.StatusNotFound, "unknown-device")

	approve(t, svc, firstApproved)
	for _, change := range []string{webChange, osChange} {
		status, raw := svc.Do(t, http.MethodPost, decisionPath(firstApproved, change, "approve"), svc.AdminToken, nil)
		expectRefused(t, "approve "+change+" of the device enrolled again", status, raw, http.StatusNotFound, "unknown-change")
	}
	if listed, _ := listApprovals(t, svc, svc.AdminToken, ""); len(listed) != 0 {
		t.Errorf("for the device enrolled again the list holds %v, want nothing", namesOf(listed))
	}
}

func TestRefusesTheListAndADecisionWithoutTheirPermissionAndTakesTheAdminTokenAndAnAPIKeyForAll(t *testing.T) {
	// The permission to force has no request of its own here: a route of the
	// test asks for it as a handler does.
	forcing := fleetd.Extension{Register: func(api *echo.Group) {
		api.POST("/test-force", func(c echo.Context) error {
			if err := apikit.RequirePermission(c, "approvals", "force"); err != nil {
				return err
			}
			return c.NoContent(http.StatusNoContent)
		})
	}}
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true, Extensions: []fleetd.Extension{forcing}})
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	device := b.Connect(t, firstApproved)
	device.Subscribe(t, "fleet/"+firstApproved)
	reports(t, device, holding(firstApproved, heldWeb))
	waitForApprovals(t, svc, firstApproved+"/"+webChange)

	agent := svc.CreateLocalUser(t, "agent")
	devicesOnly := svc.CreateToken(t, agent, "devices:write")
	readOnly := svc.CreateToken(t, agent, "approvals:read")
	writeOnly := svc.CreateToken(t, agent, "approvals:write")
	forceOnly := svc.CreateToken(t, agent, "approvals:force")
	key, _ := apiKeyOf(t, svc, svc.CreateLocalUser(t, "keyholder"))
	recorded := auditCount(t, svc)

	refused := []struct {
		name, token, method, path string
	}{
		{"the list with devices:write alone", devicesOnly, http.MethodGet, "/api/v1/approvals"},
		{"the list with approvals:write alone", writeOnly, http.MethodGet, "/api/v1/approvals"},
		{"an approval with devices:write alone", devicesOnly, http.MethodPost, decisionPath(firstApproved, webChange, "approve")},
		{"a denial with devices:write alone", devicesOnly, http.MethodPost, decisionPath(firstApproved, webChange, "deny")},
		{"an approval with approvals:read alone", readOnly, http.MethodPost, decisionPath(firstApproved, webChange, "approve")},
		{"a denial with approvals:read alone", readOnly, http.MethodPost, decisionPath(firstApproved, webChange, "deny")},
		{"an approval with approvals:force alone", forceOnly, http.MethodPost, decisionPath(firstApproved, webChange, "approve")},
		// A refusal tells nothing of what exists.
		{"an approval of no change with approvals:read alone", readOnly, http.MethodPost, decisionPath(firstApproved, apiChange, "approve")},
		{"an approval for no device with approvals:read alone", readOnly, http.MethodPost, decisionPath(neverEnrolled, webChange, "approve")},
		{"forcing with approvals:write alone", writeOnly, http.MethodPost, "/api/v1/test-force"},
	}
	for _, r := range refused {
		status, raw := svc.Do(t, r.method, r.path, r.token, nil)
		expectRefused(t, r.name, status, raw, http.StatusForbidden, "forbidden")
	}
	if listed := waitForApprovals(t, svc, firstApproved+"/"+webChange); listed[0].decided() != "null by null at null" {
		t.Errorf("after the refusals the change is decided %s, want no decision", listed[0].decided())
	}
	if n := auditCount(t, svc); n != recorded {
		t.Errorf("the audit log holds %d entries after the refusals, want %d as before", n, recorded)
	}
	expectNothing(t, device, "after the refused decisions")
	if got := deliveredApprovals(t, device); len(got) != 0 {
		t.Errorf("after the refusals the desired state carries %v, want no decision", got)
	}

	// Each permission lets its own request through.
	if listed, _ := listApprovals(t, svc, readOnly, ""); len(listed) != 1 {
		t.Errorf("with approvals:read the list holds %v, want the one change", namesOf(listed))
	}
	if e := decide(t, svc, writeOnly, firstApproved, webChange, "deny", nil); e.Decision == nil || *e.Decision != "denied" {
		t.Errorf("with approvals:write the denial is answered as %+v, want it denied", e)
	}
	if status, raw := svc.Do(t, http.MethodPost, "/api/v1/test-force", forceOnly, nil); status != http.StatusNoContent {
		t.Errorf("with approvals:force the check of that permission answers %d, want 204: %s", status, raw)
	}

	// The admin token and an API key carry all three.
	for _, cred := range []struct{ name, token string }{{"the admin token", svc.AdminToken}, {"an API key", key}} {
		if listed, _ := listApprovals(t, svc, cred.token, ""); len(listed) != 1 {
			t.Errorf("with %s the list holds %v, want the one change", cred.name, namesOf(listed))
		}
		if e := decide(t, svc, cred.token, firstApproved, webChange, "approve", nil); e.Decision == nil || *e.Decision != "approved" {
			t.Errorf("with %s the approval is answered as %+v, want it approved", cred.name, e)
		}
		if status, raw := svc.Do(t, http.MethodPost, "/api/v1/test-force", cred.token, nil); status != http.StatusNoContent {
			t.Errorf("with %s the check of approvals:force answers %d, want 204: %s", cred.name, status, raw)
		}
	}
}

func TestATokenCanCarryEachOfTheApprovalPermissions(t *testing.T) {
	svc := fleetdtest.Start(t)
	agent := svc.CreateLocalUser(t, "agent")
	for _, permission := range []string{"approvals:read", "approvals:write", "approvals:force"} {
		status, raw := svc.Do(t, http.MethodPost, "/api/v1/users/"+agent+"/tokens", svc.AdminToken, map[string]any{
			"name": "agent-" + strings.ReplaceAll(permission, ":", "-"), "permissions": []string{permission},
		})
		if status != http.StatusCreated {
			t.Errorf("a token with %s: status %d, want 201: %s", permission, status, raw)
			continue
		}
		var tok struct {
			Permissions []string `json:"permissions"`
		}
		fleetdtest.Decode(t, raw, &tok)
		if !slices.Equal(tok.Permissions, []string{permission}) {
			t.Errorf("the token made with %s carries %v, want that permission alone", permission, tok.Permissions)
		}
	}
}

// deliveredForce asks for the desired state of the client's device and
// returns its change number and whether it tells the device to activate
// without approval. It fails the test when the desired state carries force
// as anything but true: the key is there only while it holds.
func deliveredForce(t *testing.T, device *fleetdtest.Client) (change int64, force bool) {
	t.Helper()
	state, raw := desiredOf(t, device, device.CommonName)
	var keys map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &keys)
	value, carried := keys["force"]
	if carried && string(value) != "true" {
		t.Fatalf("the desired state %s carries force as %s, want true or no such key", raw, value)
	}
	return state.Change, carried
}

// forceBody is the body of an update on demand that forces, and waits no
// longer than a second for the devices' responses.
var forceBody = map[string]any{"force": true, "wait_seconds": 1}

// updateAnswered posts an update on demand as updateNow does, while each of
// the devices takes the one nudge it is sent and acknowledges it, as a
// device's app agent does at once: the update is answered then, and not when
// its wait has run out. It returns the nudges of the answer.
func updateAnswered(t *testing.T, svc *fleetdtest.Service, path, token string, body any, devices ...*fleetdtest.Client) []nudgeOutcome {
	t.Helper()
	// Nothing arrives of a request that failed the test.
	done := make(chan []nudgeOutcome, 1)
	go func() {
		defer close(done)
		nudges, _ := updateNow(t, svc, path, token, body)
		done <- nudges
	}()
	for _, device := range devices {
		device.Publish(t, fleetdtest.NudgeResponse(nextNudge(t, device, nudgePatience)))
	}
	nudges, answered := <-done
	if !answered {
		t.FailNow()
	}
	return nudges
}

// forcedUpdate is an app's update, or the OS update, as a report shows one
// the device activated without approval: of the revision, or the digest,
// under the key named.
func forcedUpdate(key, value string) string {
	return fmt.Sprintf(`{"state":"updated","reason":null,%q:%q,"forced":true}`, key, value)
}

// worksIn has the device report a change it holds back that no report
// before listed, and waits until the fleet service lists it: every report
// the device sent before is worked in by then.
func worksIn(t *testing.T, svc *fleetdtest.Service, device *fleetdtest.Client, id string, more ...string) {
	t.Helper()
	marker := held(id, "app", "marker", "restart marker", "awaiting-approval", "operator-approval-missing")
	reports(t, device, report(device.CommonName, append(more, `"changes":[`+marker+`]`)...))
	waitForApprovals(t, svc, device.CommonName+"/"+id)
}

func TestAForcedUpdateOnDemandHasEachDeviceActivateWithoutApprovalUntilItsDesiredStateChangesAndRecordsWhatItForces(t *testing.T) {
	clock := newStepClock()
	deniedAPI := held(apiChange, "app", "api", "restart api for revision ba9876543210", "denied", "operator-denied")
	b, svc, device := startHolding(t, clock, heldWeb, heldOS, deniedAPI)
	waitForApprovals(t, svc, firstApproved+"/"+apiChange, firstApproved+"/"+webChange, firstApproved+"/"+osChange)
	createRelease(t, svc, "r1", osDigest("a"))
	createRelease(t, svc, "r2", osDigest("b"))
	createFleet(t, svc, "r1", "info")
	approve(t, svc, secondApproved)
	second := b.Connect(t, secondApproved)
	second.Subscribe(t, "fleet/"+secondApproved)
	operator := svc.CreateLocalUser(t, "operator")
	token, tokenID := tokenWithID(t, svc, operator, "devices:write", "fleets:write", "approvals:force")

	// Without force an update on demand nudges, and tells the device nothing
	// more.
	plain := updateAnswered(t, svc, devicePath(firstApproved), token, map[string]any{"wait_seconds": 1}, device)
	current, forced := deliveredForce(t, device)
	if forced {
		t.Fatalf("after an update without force the desired state carries force, want no such key")
	}
	if got := auditedDecisions(t, svc); len(got) != 0 {
		t.Fatalf("after an update without force the audit log holds %+v, want no entry of the approvals", got)
	}

	// With force the answer is the same list, the device is nudged once, and
	// the desired state it fetches says so for the change number it has.
	nudges := updateAnswered(t, svc, devicePath(firstApproved), token, forceBody, device)
	if !reflect.DeepEqual(nudges, plain) || !reflect.DeepEqual(nudges, []nudgeOutcome{outcome(firstApproved, "acknowledged")}) {
		t.Errorf("the forced update answered %v, want what the update without force answered, %v", nudges, plain)
	}
	expectNothing(t, device, "after the one nudge of the forced update")
	if change, forced := deliveredForce(t, device); !forced || change != current {
		t.Errorf("after the forced update the desired state has the change %d and force %v, want the change %d with force", change, forced, current)
	}
	if _, forced := deliveredForce(t, second); forced {
		t.Errorf("after the forced update of another device the desired state of %s carries force", secondApproved)
	}

	// One entry names the device and the changes that waited when the command
	// came, not the one an operator denied, beside the entry of the request
	// itself.
	log := auditLog(t, svc)
	if len(log) < 2 {
		t.Fatalf("the audit log holds %+v, want the entries of the forced update", log)
	}
	force, update := log[len(log)-2], log[len(log)-1]
	wantForce := "approvals/" + firstApproved + "/" + webChange + "," + osChange
	if force.Action != "approval.force" || force.Resource != wantForce || force.User != operator ||
		force.Credential.Kind != "pat" || force.Credential.ID != tokenID || force.RequestID == "" {
		t.Errorf("the force is recorded as %+v, want approval.force on %s by %s with the token %s and a request id", force, wantForce, operator, tokenID)
	}
	if update.Action != "device.update" || update.Resource != "devices/"+firstApproved || update.RequestID != force.RequestID {
		t.Errorf("the request is recorded as %+v, want device.update on devices/%s under the request id %q", update, firstApproved, force.RequestID)
	}
	if got := auditedDecisions(t, svc); len(got) != 1 {
		t.Errorf("the audit log holds the entries %+v of the approvals, want the one of the force", got)
	}

	// A fleet's forced update tells every member, and records each once: the
	// one that holds nothing back without a change.
	members := []string{firstApproved, secondApproved}
	sort.Strings(members)
	nudges = updateAnswered(t, svc, fleetPath("all"), token, forceBody, device, second)
	if want := []nudgeOutcome{outcome(members[0], "acknowledged"), outcome(members[1], "acknowledged")}; !reflect.DeepEqual(nudges, want) {
		t.Errorf("the fleet's forced update answered %v, want %v", nudges, want)
	}
	for _, member := range []*fleetdtest.Client{device, second} {
		if _, forced := deliveredForce(t, member); !forced {
			t.Errorf("after the fleet's forced update the desired state of %s carries no force", member.CommonName)
		}
	}
	wantResources := map[string]string{firstApproved: wantForce, secondApproved: "approvals/" + secondApproved}
	recorded := auditedDecisions(t, svc)
	if len(recorded) != 3 {
		t.Fatalf("the audit log holds the entries %+v of the approvals, want one more for each member", recorded)
	}
	for i, member := range members {
		e := recorded[1+i]
		if e.Action != "approval.force" || e.Resource != wantResources[member] || e.User != operator || e.Credential.ID != tokenID {
			t.Errorf("the fleet's force of %s is recorded as %+v, want approval.force on %s by %s", member, e, wantResources[member], operator)
		}
	}
	if log := auditLog(t, svc); log[len(log)-1].Action != "fleet.update" || log[len(log)-1].RequestID != recorded[2].RequestID {
		t.Errorf("the fleet's request is recorded as %+v, want fleet.update under the request id of its forces", log[len(log)-1])
	}

	// The force is for the desired state it was given for: the next one, by
	// another change number, comes without it, also after a restart.
	mustDo(t, svc, http.MethodPatch, "/api/v1/fleets/all", map[string]any{"release": "r2"}, http.StatusOK)
	for _, member := range []*fleetdtest.Client{device, second} {
		if change, forced := deliveredForce(t, member); forced || change <= current {
			t.Errorf("after the fleet's release changed the desired state of %s has the change %d and force %v, want a change after %d without force",
				member.CommonName, change, forced, current)
		}
	}
	if got := auditedDecisions(t, svc); len(got) != 3 {
		t.Errorf("after the fleet's release changed the audit log holds %+v, want no new entry of the approvals", got)
	}

	// Forced again, the new desired state carries it, and still does when the
	// fleet service has started again.
	updateAnswered(t, svc, devicePath(firstApproved), token, forceBody, device)
	latest, forced := deliveredForce(t, device)
	if !forced || latest <= current {
		t.Errorf("forced again, the desired state has the change %d and force %v, want a change after %d with force", latest, forced, current)
	}
	svc.Stop(t)
	svc = fleetdtest.StartWith(t, fleetdtest.Config{Dir: svc.Dir, AdminToken: svc.AdminToken, Broker: b, NoNudges: true, Now: clock.Now})
	waitUntilConnected(t, svc)
	if change, forced := deliveredForce(t, device); !forced || change != latest {
		t.Errorf("after a restart the desired state has the change %d and force %v, want the change %d with force", change, forced, latest)
	}
}

func TestAForcedUpdateOnDemandIsStoredWithoutABrokerConnectionAndDeliveredOnceTheDeviceAsks(t *testing.T) {
	b, svc, device := startWithDevice(t, fleetdtest.Config{NoNudges: true, BrokerRetryCap: time.Second})
	device.Subscribe(t, "fleet/"+firstApproved)
	reports(t, device, holding(firstApproved, heldWeb))
	waitForApprovals(t, svc, firstApproved+"/"+webChange)
	current, forced := deliveredForce(t, device)
	if forced {
		t.Fatalf("before any update the desired state carries force, want no such key")
	}
	b.Stop(t)
	deadline := time.Now().Add(listPatience)
	for readStatus(t, svc).Broker != "unreachable" {
		if time.Now().After(deadline) {
			t.Fatalf("the fleet service still says it is connected %s after its broker stopped", listPatience)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// No nudge leaves: the device is listed as one that was not reached, and
	// the force is recorded all the same.
	nudges, _ := updateNow(t, svc, devicePath(firstApproved), svc.AdminToken, forceBody)
	if want := []nudgeOutcome{outcome(firstApproved, "expired")}; !reflect.DeepEqual(nudges, want) {
		t.Errorf("without a broker the forced update answered %v, want %v", nudges, want)
	}
	if got, want := audited(t, svc, "approval.force"), []string{"approvals/" + firstApproved + "/" + webChange}; !slices.Equal(got, want) {
		t.Errorf("without a broker the forces recorded are %v, want %v", got, want)
	}

	// The device that asks once the broker is back is told to activate
	// without approval, for the desired state that was forced.
	b.Start(t)
	waitUntilConnected(t, svc)
	device = b.Connect(t, firstApproved)
	device.Subscribe(t, "fleet/"+firstApproved)
	if change, forced := deliveredForce(t, device); !forced || change != current {
		t.Errorf("after the forced update without a broker the desired state has the change %d and force %v, want the change %d with force", change, forced, current)
	}
}

func TestAChangeAReportShowsAsForcedIsRecordedOnceForItsDeviceUnlessTheCommandNamedIt(t *testing.T) {
	_, svc, device := startHolding(t, newStepClock(), heldWeb)
	waitForApprovals(t, svc, firstApproved+"/"+webChange)
	updateAnswered(t, svc, devicePath(firstApproved), svc.AdminToken, forceBody, device)
	if got := audited(t, svc, "approval.force"); !slices.Equal(got, []string{"approvals/" + firstApproved + "/" + webChange}) {
		t.Fatalf("the forced update is recorded on %v, want on the change that waited", got)
	}

	// The device activated the change that waited and two that did not wait
	// when the command came: an app's that it staged later, and the reboot.
	// What says forced in another way, or names no change, is none.
	sha := func(short string) string { return "sha256:" + short + strings.Repeat("0", 52) }
	shows := []string{
		`"apps":[` + strings.Join([]string{
			`{"name":"web","update":` + forcedUpdate("revision", sha("0123456789ab")) + `}`,
			`{"name":"api","update":` + forcedUpdate("revision", sha("ba9876543210")) + `}`,
			`{"name":"quiet","update":{"state":"updated","revision":"` + sha("cccccccccccc") + `"}}`,
			`{"name":"said","update":{"state":"updated","revision":"` + sha("dddddddddddd") + `","forced":"true"}}`,
			`{"name":"not/a name","update":` + forcedUpdate("revision", sha("eeeeeeeeeeee")) + `}`,
			`{"name":"unnamed","update":{"state":"updated","revision":7,"forced":true}}`,
			`{"update":` + forcedUpdate("revision", sha("ffffffffffff")) + `}`,
			`"api"`,
		}, ",") + `]`,
		`"os_update":` + forcedUpdate("digest", sha("aaaaaaaaaaaa")),
	}
	reports(t, device, report(firstApproved, shows...))
	worksIn(t, svc, device, "app-marker-000000000001", shows...)

	want := []string{"approvals/" + firstApproved + "/" + apiChange, "approvals/" + firstApproved + "/" + osChange}
	settled := 0
	check := func(when string) {
		t.Helper()
		// A report's forced changes are recorded after the changes it holds
		// back are listed, and reports are worked in one at a time: once a
		// later report's marker is listed, every entry of the reports before
		// it is in the audit log.
		settled++
		worksIn(t, svc, device, fmt.Sprintf("app-settled-%012d", settled))
		found := []string{}
		for _, e := range auditedDecisions(t, svc) {
			if e.Action != "approval.forced" {
				continue
			}
			found = append(found, e.Resource)
			// The entry is the device's word, and looks like nobody else's.
			if e.User != "device" || e.Credential.Kind != "device" || e.Credential.ID != firstApproved || e.RequestID != "" {
				t.Errorf("%s the forced change %s is recorded as %+v, want by the user device with the credential device %s and no request id",
					when, e.Resource, e, firstApproved)
			}
		}
		if !slices.Equal(found, want) {
			t.Errorf("%s the audit log holds the forced changes %v, want %v", when, found, want)
		}
	}
	check("after the report that shows them")

	// The same report again, a report that shows none of them, and one that
	// shows them again add nothing.
	reports(t, device, report(firstApproved, shows...))
	worksIn(t, svc, device, "app-marker-000000000002", shows...)
	check("after the same report")
	worksIn(t, svc, device, "app-marker-000000000003")
	worksIn(t, svc, device, "app-marker-000000000004", shows...)
	check("after a report without them and one with them again")

	// An app the device removed without approval is the change of its
	// removal.
	gone := `"apps":[{"name":"old","update":{"state":"activating","reason":"removal","revision":null,"forced":true}}]`
	worksIn(t, svc, device, "app-marker-000000000005", gone)
	want = append(want, "approvals/"+firstApproved+"/app-old-removal")
	check("after a forced removal")
}

func TestRefusesAForcedUpdateOnDemandWholeWithoutThePermissionToForce(t *testing.T) {
	b, svc, device := startHolding(t, newStepClock(), heldWeb)
	waitForApprovals(t, svc, firstApproved+"/"+webChange)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)
	watch := watchFleetSide(t, b)
	agent := svc.CreateLocalUser(t, "agent")
	token := svc.CreateToken(t, agent, "devices:write", "fleets:write")
	// Neither does the permission to decide a change force one.
	decider := svc.CreateToken(t, agent, "devices:write", "fleets:write", "approvals:read", "approvals:write")
	before := auditCount(t, svc)

	for _, path := range []string{devicePath(firstApproved), fleetPath("f"), devicePath(neverEnrolled), fleetPath("nope")} {
		for name, credential := range map[string]string{"the endpoint's permission alone": token, "the permission to decide": decider} {
			status, raw := svc.Do(t, http.MethodPost, path, credential, map[string]any{"force": true})
			expectRefused(t, "POST "+path+" with force and "+name, status, raw, http.StatusForbidden, "forbidden")
		}
	}
	expectNoneSent(t, watch, "after the refused forced updates")
	if after := auditCount(t, svc); after != before {
		t.Errorf("the audit log holds %d entries, %d before the refused forced updates; want no new one", after, before)
	}
	if _, forced := deliveredForce(t, device); forced {
		t.Error("after the refused forced updates the desired state carries force, want nothing stored")
	}

	// The same token is answered when it does not force: without the key, and
	// with force false.
	for _, path := range []string{devicePath(firstApproved), fleetPath("f")} {
		for _, body := range []map[string]any{{"wait_seconds": 1}, {"force": false, "wait_seconds": 1}} {
			nudges := updateAnswered(t, svc, path, token, body, device)
			if want := []nudgeOutcome{outcome(firstApproved, "acknowledged")}; !reflect.DeepEqual(nudges, want) {
				t.Errorf("POST %s with %v answered %v, want %v", path, body, nudges, want)
			}
		}
	}
	if _, forced := deliveredForce(t, device); forced {
		t.Error("after the updates without force the desired state carries force")
	}
	if got := auditedDecisions(t, svc); len(got) != 0 {
		t.Errorf("after the updates without force the audit log holds %+v, want no entry of the approvals", got)
	}
}

func TestRefusesAnUpdateOnDemandWhoseForceIsNoBooleanAndTakesTrueAndFalse(t *testing.T) {
	b, svc, device := startHolding(t, newStepClock(), heldWeb)
	waitForApprovals(t, svc, firstApproved+"/"+webChange)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "f", "device_type": "demo-a"}, http.StatusCreated)
	watch := watchFleetSide(t, b)
	before := auditCount(t, svc)
	paths := []string{devicePath(firstApproved), fleetPath("f")}

	for _, tt := range []struct{ name, body string }{
		{"a string", `{"force": "yes"}`},
		{"the string true", `{"force": "true"}`},
		{"a number", `{"force": 1}`},
		{"null", `{"force": null}`},
		{"an object", `{"force": {"now": true}}`},
		{"a string beside a time in its range", `{"ttl_seconds": 5, "force": "yes"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, path := range paths {
				status, raw := svc.Do(t, http.MethodPost, path, svc.AdminToken, []byte(tt.body))
				e := fleetdtest.DecodeError(t, raw)
				if status != http.StatusBadRequest || e.Error.ErrorType != "invalid-request" ||
					!strings.Contains(e.Error.Message, "force") || !strings.Contains(e.Error.Message, "true or false") {
					t.Errorf("POST %s with %s: status %d, error type %q, message %q; want 400 invalid-request naming force and what it takes",
						path, tt.body, status, e.Error.ErrorType, e.Error.Message)
				}
			}
		})
	}
	expectNoneSent(t, watch, "after the refused updates")
	if after := auditCount(t, svc); after != before {
		t.Errorf("the audit log holds %d entries, %d before the refused updates; want no new one", after, before)
	}
	if _, forced := deliveredForce(t, device); forced {
		t.Error("after the refused updates the desired state carries force, want nothing stored")
	}

	// The two booleans are taken, each as what it says.
	for _, tt := range []struct {
		body string
		want bool
	}{{`{"force": false, "wait_seconds": 1}`, false}, {`{"force": true, "wait_seconds": 1}`, true}} {
		for _, path := range paths {
			nudges := updateAnswered(t, svc, path, svc.AdminToken, []byte(tt.body), device)
			if want := []nudgeOutcome{outcome(firstApproved, "acknowledged")}; !reflect.DeepEqual(nudges, want) {
				t.Errorf("POST %s with %s answered %v, want %v", path, tt.body, nudges, want)
			}
			if _, forced := deliveredForce(t, device); forced != tt.want {
				t.Errorf("after POST %s with %s the desired state carries force: %v, want %v", path, tt.body, forced, tt.want)
			}
		}
	}
}
