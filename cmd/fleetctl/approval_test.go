package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/testutil"
)

// The changes the device of the approval tests holds back.
const (
	heldWebChange = "app-web-0123456789ab"
	heldOSChange  = "os-aaaaaaaaaaaa"
)

// printedApproval is a held change as an approval command prints it.
type printedApproval struct {
	DID       string  `json:"did"`
	ID        string  `json:"id"`
	State     string  `json:"state"`
	Decision  *string `json:"decision"`
	DecidedBy *string `json:"decided_by"`
	DecidedAt *string `json:"decided_at"`
}

// holdingReport is a report of the device did that holds back the changes
// ids, each waiting for the operator.
func holdingReport(did string, ids ...string) string {
	changes := []string{}
	for _, id := range ids {
		kind, target, summary := "app", "web", "restart web for revision 0123456789ab"
		if strings.HasPrefix(id, "os-") {
			kind, target, summary = "os", "os", "reboot into aaaaaaaaaaaa"
		}
		raw, err := json.Marshal(map[string]string{
			"id": id, "kind": kind, "target": target, "summary": summary,
			"state": "awaiting-approval", "reason": "operator-approval-missing", "operator": "none", "device": "approved",
		})
		if err != nil {
			panic(err)
		}
		changes = append(changes, string(raw))
	}
	return `{"did":"` + did + `","changes":[` + strings.Join(changes, ",") + `]}`
}

// listedApprovals returns the ids of the held changes stdout, the output of
// approval list, names.
func listedApprovals(t *testing.T, stdout string) []string {
	t.Helper()
	var page struct {
		Approvals []printedApproval `json:"approvals"`
	}
	testutil.DecodeOneJSON(t, stdout, &page)
	if page.Approvals == nil {
		t.Fatalf("approval list printed %s, want an object with the list approvals", stdout)
	}
	ids := []string{}
	for _, a := range page.Approvals {
		ids = append(ids, a.ID)
	}
	return ids
}

// refusal fails the test unless stdout is the error envelope of the refusal
// status with errorType and the command exited 1.
func refusal(t *testing.T, what, stdout string, exit, status int, errorType string) {
	t.Helper()
	var env errorEnvelope
	testutil.DecodeOneJSON(t, stdout, &env)
	if exit != 1 || env.Error == nil || env.Error.Code != status || env.Error.ErrorType != errorType || env.Error.Message == "" {
		t.Errorf("%s: exit %d, stdout %s; want exit 1 and the error envelope of %d %s with a message", what, exit, stdout, status, errorType)
	}
}

func TestApprovalCommandsListTheChangesADeviceHoldsAndStoreTheDecisionsOnThem(t *testing.T) {
	run, svc, device := startWithReportingDevice(t)
	svc.RequestEnrollment(t, did2, "demo-a")
	run(0, "enrollment", "approve", did2)

	if got := listedApprovals(t, run(0, "approval", "list")); len(got) != 0 {
		t.Fatalf("approval list printed the changes %v before any device reported, want none", got)
	}

	device.Publish(t, fleetdtest.InventoryPublication(did1, []byte(holdingReport(did1, heldWebChange, heldOSChange))))
	deadline := time.Now().Add(10 * time.Second)
	stdout := run(0, "approval", "list")
	for strings.Join(listedApprovals(t, stdout), ",") != heldWebChange+","+heldOSChange {
		if time.Now().After(deadline) {
			t.Fatalf("approval list printed %s 10 s after the report, want the changes %s and %s", stdout, heldWebChange, heldOSChange)
		}
		time.Sleep(20 * time.Millisecond)
		stdout = run(0, "approval", "list")
	}
	if _, rest := svc.Do(t, http.MethodGet, "/api/v1/approvals", svc.AdminToken, nil); !sameJSON(t, []byte(stdout), rest) {
		t.Errorf("approval list printed %s, want what GET /api/v1/approvals answers, %s", stdout, rest)
	}

	// --did lists the changes of one device, --limit and --cursor page.
	ofDevice := run(0, "approval", "list", "--did", did1)
	if _, rest := svc.Do(t, http.MethodGet, "/api/v1/approvals?did="+did1, svc.AdminToken, nil); !sameJSON(t, []byte(ofDevice), rest) {
		t.Errorf("approval list --did printed %s, want what GET /api/v1/approvals?did= answers, %s", ofDevice, rest)
	}
	if got := listedApprovals(t, run(0, "approval", "list", "--did", did2)); len(got) != 0 {
		t.Errorf("approval list --did of a device that holds nothing printed %v, want none", got)
	}
	var first struct {
		NextCursor string `json:"next_cursor"`
	}
	firstPage := run(0, "approval", "list", "--limit", "1")
	testutil.DecodeOneJSON(t, firstPage, &first)
	if got := listedApprovals(t, firstPage); len(got) != 1 || got[0] != heldWebChange || first.NextCursor == "" {
		t.Fatalf("approval list --limit 1 printed %s, want %s alone and a next_cursor", firstPage, heldWebChange)
	}
	if got := listedApprovals(t, run(0, "approval", "list", "--cursor", first.NextCursor)); len(got) != 1 || got[0] != heldOSChange {
		t.Errorf("approval list --cursor printed %v, want %s alone", got, heldOSChange)
	}

	// A decision is printed as the fleet service answers it, and listed.
	for _, decision := range []struct{ verb, change, want string }{
		{"approve", heldWebChange, "approved"},
		{"deny", heldOSChange, "denied"},
	} {
		var decided printedApproval
		testutil.DecodeOneJSON(t, run(0, "approval", decision.verb, did1, decision.change), &decided)
		if decided.DID != did1 || decided.ID != decision.change || decided.Decision == nil || *decided.Decision != decision.want ||
			decided.DecidedBy == nil || *decided.DecidedBy != "admin-token" || decided.DecidedAt == nil {
			t.Errorf("approval %s printed %+v, want the change %s of %s %s by admin-token at a time",
				decision.verb, decided, decision.change, did1, decision.want)
		}
	}
	var page struct {
		Approvals []printedApproval `json:"approvals"`
	}
	testutil.DecodeOneJSON(t, run(0, "approval", "list", "--did", did1), &page)
	for i, want := range []string{"approved", "denied"} {
		if len(page.Approvals) != 2 || page.Approvals[i].Decision == nil || *page.Approvals[i].Decision != want {
			t.Fatalf("approval list after the decisions printed %+v, want the first change approved and the second denied", page.Approvals)
		}
	}

	// A decision the fleet service refuses is printed as its error envelope.
	stdout, _, exit := runFleetctl(t, nil, "approval", "approve", did1, "app-web-ffffffffffff", "--endpoint-url", svc.URL, "--api-key", svc.AdminToken)
	refusal(t, "approve of a change the device never listed", stdout, exit, http.StatusNotFound, "unknown-change")
	stdout, _, exit = runFleetctl(t, nil, "approval", "deny", did3, heldWebChange, "--endpoint-url", svc.URL, "--api-key", svc.AdminToken)
	refusal(t, "deny on no device", stdout, exit, http.StatusNotFound, "unknown-device")
	reader := svc.CreateToken(t, svc.CreateLocalUser(t, "reader"), "approvals:read", "devices:write")
	stdout, _, exit = runFleetctl(t, nil, "approval", "deny", did1, heldWebChange, "--endpoint-url", svc.URL, "--api-key", reader)
	refusal(t, "deny without approvals:write", stdout, exit, http.StatusForbidden, "forbidden")

	// A change the device's next report no longer lists is over.
	device.Publish(t, fleetdtest.InventoryPublication(did1, []byte(holdingReport(did1, heldOSChange))))
	deadline = time.Now().Add(10 * time.Second)
	for len(listedApprovals(t, run(0, "approval", "list"))) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("approval list still names %s 10 s after a report without it", heldWebChange)
		}
		time.Sleep(20 * time.Millisecond)
	}
	stdout, _, exit = runFleetctl(t, nil, "approval", "approve", did1, heldWebChange, "--endpoint-url", svc.URL, "--api-key", svc.AdminToken)
	refusal(t, "approve of a change that is over", stdout, exit, http.StatusConflict, "wrong-state")
}

func TestUpdateNowWithForceForcesTheDevicesHeldChangesAndIsRefusedWithoutThePermissionToForce(t *testing.T) {
	run, svc, device := startWithReportingDevice(t)
	device.Publish(t, fleetdtest.InventoryPublication(did1, []byte(holdingReport(did1, heldWebChange))))
	deadline := time.Now().Add(10 * time.Second)
	for len(listedApprovals(t, run(0, "approval", "list"))) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("approval list names no change 10 s after the report that holds %s", heldWebChange)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// forced returns the audit entries that record a force of the device.
	forced := func() []string {
		t.Helper()
		var log struct {
			Items []struct {
				Action   string `json:"action"`
				Resource string `json:"resource"`
			} `json:"items"`
		}
		testutil.DecodeOneJSON(t, run(0, "audit", "list", "--resource", "approvals/"+did1), &log)
		resources := []string{}
		for _, e := range log.Items {
			if e.Action == "approval.force" {
				resources = append(resources, e.Resource)
			}
		}
		return resources
	}

	// Without the permission to force the command is refused whole.
	nudger := svc.CreateToken(t, svc.CreateLocalUser(t, "nudger"), "devices:read", "devices:write", "approvals:read", "approvals:write")
	stdout, _, exit := runFleetctl(t, nil, "device", "update", did1, "--now", "--force", "--wait", "1", "--endpoint-url", svc.URL, "--api-key", nudger)
	refusal(t, "device update --now --force without approvals:force", stdout, exit, http.StatusForbidden, "forbidden")
	if got := forced(); len(got) != 0 {
		t.Errorf("the audit log records the forces %v after the refused command, want none", got)
	}

	// Without --force nothing is forced.
	run(0, "device", "update", did1, "--now", "--wait", "1")
	if got := forced(); len(got) != 0 {
		t.Errorf("the audit log records the forces %v after an update without --force, want none", got)
	}

	var answer struct {
		Nudges []struct {
			DID string `json:"did"`
		} `json:"nudges"`
	}
	testutil.DecodeOneJSON(t, run(0, "device", "update", did1, "--now", "--force", "--wait", "1"), &answer)
	if len(answer.Nudges) != 1 || answer.Nudges[0].DID != did1 {
		t.Errorf("device update --now --force printed %+v, want the nudge of %s", answer, did1)
	}
	if got, want := forced(), "approvals/"+did1+"/"+heldWebChange; len(got) != 1 || got[0] != want {
		t.Errorf("the audit log records the forces %v after device update --now --force, want one on %s", got, want)
	}
}

func TestApprovalCommandsSendOneRequestAndPrintTheAnswer(t *testing.T) {
	t.Parallel()
	list := `{"approvals":[{"did":"` + did1 + `","id":"` + heldWebChange + `","state":"awaiting-approval","decision":null}],"next_cursor":"next"}`
	approved := `{"did":"` + did1 + `","id":"` + heldWebChange + `","state":"awaiting-approval","decision":"approved"}`
	denied := `{"did":"` + did1 + `","id":"` + heldOSChange + `","state":"awaiting-approval","decision":"denied"}`
	nudges := `{"nudges":[{"did":"` + did1 + `","state":"acknowledged"}]}`
	decide := "/api/v1/approvals/" + did1 + "/"
	tests := []oneRequestCase{
		{"list", args("approval", "list"),
			http.StatusOK, list, http.MethodGet, "/api/v1/approvals", url.Values{}, "", list},
		{"list of one device", args("approval", "list", "--did", did1),
			http.StatusOK, list, http.MethodGet, "/api/v1/approvals", url.Values{"did": {did1}}, "", list},
		{"list with limit and cursor", args("approval", "list", "--did", did1, "--limit", "2", "--cursor", "c"),
			http.StatusOK, list, http.MethodGet, "/api/v1/approvals", url.Values{"did": {did1}, "limit": {"2"}, "cursor": {"c"}}, "", list},
		{"approve", args("approval", "approve", did1, heldWebChange),
			http.StatusOK, approved, http.MethodPost, decide + heldWebChange + "/approve", url.Values{}, "", approved},
		{"deny", args("approval", "deny", did1, heldOSChange),
			http.StatusOK, denied, http.MethodPost, decide + heldOSChange + "/deny", url.Values{}, "", denied},
		{"device update now with force", args("device", "update", did1, "--now", "--force"),
			http.StatusOK, nudges, http.MethodPost, "/api/v1/devices/" + did1 + "/update", url.Values{}, `{"force":true}`, nudges},
		{"device update now with force and the times", args("device", "update", did1, "--now", "--force", "--ttl", "60", "--wait", "5"),
			http.StatusOK, nudges, http.MethodPost, "/api/v1/devices/" + did1 + "/update", url.Values{},
			`{"force":true,"ttl_seconds":60,"wait_seconds":5}`, nudges},
		{"device update now with force set to false", args("device", "update", did1, "--now", "--force=false"),
			http.StatusOK, nudges, http.MethodPost, "/api/v1/devices/" + did1 + "/update", url.Values{}, `{}`, nudges},
		{"fleet update now with force", args("fleet", "update", "f1", "--now", "--force"),
			http.StatusOK, nudges, http.MethodPost, "/api/v1/fleets/f1/update", url.Values{}, `{"force":true}`, nudges},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.check(t)
		})
	}
}

func TestApprovalCommandsThatCannotBeSentAreUsageErrorsAndSendNoRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{"approve without a change", []string{"approval", "approve", did1}},
		{"approve without a device", []string{"approval", "approve"}},
		{"approve with a third argument", []string{"approval", "approve", did1, heldWebChange, "extra"}},
		{"deny without a change", []string{"approval", "deny", did1}},
		{"list with an argument", []string{"approval", "list", did1}},
		{"device update with force and without --now", []string{"device", "update", did1, "--force"}},
		{"fleet update with force and without --now", []string{"fleet", "update", "f1", "--force"}},
		{"device update with a force that is no boolean", []string{"device", "update", did1, "--now", "--force=yes"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, flags := startCatalogServer(t, http.StatusOK, `{}`)
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.args, flags...)...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.ErrorType != "usage" || env.Error.Code != 2 || env.Error.Message == "" {
				t.Errorf("error = {code %d, error_type %q, message %q}, want {code 2, error_type \"usage\"} and a message",
					env.Error.Code, env.Error.ErrorType, env.Error.Message)
			}
			if n := len(s.received()); n != 0 {
				t.Errorf("test server got %d requests, want 0", n)
			}
		})
	}
}
