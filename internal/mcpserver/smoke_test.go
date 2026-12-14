package mcpserver_test

import (
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// The names of what the agent of the smoke test sets up.
const (
	smokeDeviceType = "demo-a"
	smokeRelease    = "r1"
	smokeFleet      = "prod"
)

// sameAsREST fails the test unless got, a tool's result, is the JSON the REST
// endpoint at path answers token's GET with.
func sameAsREST(t *testing.T, svc *fleetdtest.Service, token, tool string, got []byte, path string) {
	t.Helper()
	status, want := svc.Do(t, http.MethodGet, path, token, nil)
	if status != http.StatusOK {
		t.Fatalf("GET %s: status %d: %s", path, status, want)
	}
	if !jsonEqual(t, got, want) {
		t.Errorf("%s returned %s, want what GET %s answers: %s", tool, got, path, want)
	}
}

func TestAnAgentSetsUpAFleetAndAdmitsADeviceThroughTheMCPServerAlone(t *testing.T) {
	svc := fleetdtest.Start(t)
	deviceDID := did(1)

	// An admin gives the agent a local user and a token with every permission
	// the fleet service registers.
	agent := svc.CreateLocalUser(t, "agent")
	var permissions []string
	for _, p := range fleetd.Permissions() {
		permissions = append(permissions, p.Resource+":"+p.Action)
	}
	token := svc.CreateToken(t, agent, permissions...)

	// Everything from here on is the agent's, through the MCP server alone.
	session := connect(t, svc, token)
	checkSmokeTools(t, listTools(t, session))
	setUpSmokeFleet(t, svc, session, token)

	var issued struct {
		Items []struct {
			ID    string `json:"id"`
			Token string `json:"token"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, resultJSON(t, callTool(t, session, "enrollment_token_create", map[string]any{})), &issued)
	if len(issued.Items) != 1 || issued.Items[0].Token == "" {
		t.Fatalf("enrollment_token_create issued %+v, want one token with its plaintext", issued.Items)
	}

	// The agent passes the token to the device, which asks to enroll with it.
	svc.RequestEnrollmentWith(t, issued.Items[0].Token, deviceDID, smokeDeviceType)

	pending := resultJSON(t, callTool(t, session, "enrollment_list", map[string]any{"state": "Pending"}))
	sameAsREST(t, svc, token, "enrollment_list", pending, "/api/v1/enrollments?"+url.Values{"state": {"Pending"}}.Encode())
	var requests struct {
		Items []struct {
			DID string `json:"did"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, pending, &requests)
	if len(requests.Items) != 1 || requests.Items[0].DID != deviceDID {
		t.Fatalf("enrollment_list listed %s, want the device's request alone", pending)
	}

	var decision struct {
		DID   string `json:"did"`
		State string `json:"state"`
	}
	fleetdtest.Decode(t, resultJSON(t, callTool(t, session, "enrollment_approve", map[string]any{
		"did": deviceDID, "labels": map[string]any{"env": "prod"},
	})), &decision)
	if decision.DID != deviceDID || decision.State != "Approved" {
		t.Fatalf("enrollment_approve decided %+v, want %s Approved", decision, deviceDID)
	}

	checkSmokeDevice(t, svc, session, token, deviceDID)
	checkSmokeAudit(t, svc, agent)
}

// checkSmokeTools fails the test unless tools, as tools/list returned them,
// are every tool by name, each with an input schema.
func checkSmokeTools(t *testing.T, tools []*mcp.Tool) {
	t.Helper()
	var names []string
	for _, tool := range tools {
		names = append(names, tool.Name)
		if tool.InputSchema == nil {
			t.Errorf("tool %s has no input schema", tool.Name)
		}
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, everyTool) {
		t.Fatalf("tools/list returned %v, want %v", names, everyTool)
	}
}

// setUpSmokeFleet has the agent create the device type, its release, which
// it makes the device type's default, and the fleet of the smoke test over
// session, and fails the test unless each tool returns what GET of the
// object answers token afterwards.
func setUpSmokeFleet(t *testing.T, svc *fleetdtest.Service, session *mcp.ClientSession, token string) {
	t.Helper()
	created := resultJSON(t, callTool(t, session, "device_type_create", map[string]any{
		"name": smokeDeviceType, "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
	}))
	sameAsREST(t, svc, token, "device_type_create", created, "/api/v1/device-types/"+smokeDeviceType)

	created = resultJSON(t, callTool(t, session, "release_create", map[string]any{
		"name": smokeRelease, "device_type": smokeDeviceType, "os_image_digest": digest("a"), "apps": []any{},
	}))
	sameAsREST(t, svc, token, "release_create", created, "/api/v1/releases/"+smokeRelease)

	created = resultJSON(t, callTool(t, session, "device_type_set", map[string]any{"name": smokeDeviceType, "default_release": smokeRelease}))
	sameAsREST(t, svc, token, "device_type_set", created, "/api/v1/device-types/"+smokeDeviceType)

	created = resultJSON(t, callTool(t, session, "fleet_create", map[string]any{
		"name": smokeFleet, "device_type": smokeDeviceType, "selector": map[string]any{"env": "prod"}, "release": smokeRelease,
	}))
	sameAsREST(t, svc, token, "fleet_create", created, "/api/v1/fleets/"+smokeFleet)
}

// checkSmokeDevice has the agent show the device deviceDID over session, and
// fails the test unless device_show returns what GET of the device answers
// token, and the device is Enrolled in the smoke test's fleet with its
// release as its desired release.
func checkSmokeDevice(t *testing.T, svc *fleetdtest.Service, session *mcp.ClientSession, token, deviceDID string) {
	t.Helper()
	shown := resultJSON(t, callTool(t, session, "device_show", map[string]any{"did": deviceDID}))
	sameAsREST(t, svc, token, "device_show", shown, "/api/v1/devices/"+deviceDID)
	var device struct {
		State   string  `json:"state"`
		Fleet   *string `json:"fleet"`
		Desired struct {
			Release *string `json:"release"`
		} `json:"desired"`
	}
	fleetdtest.Decode(t, shown, &device)
	if device.State != "Enrolled" || nameOf(device.Fleet) != smokeFleet || nameOf(device.Desired.Release) != smokeRelease {
		t.Errorf("device_show returned state %q, fleet %q and desired release %q; want Enrolled, %s and %s",
			device.State, nameOf(device.Fleet), nameOf(device.Desired.Release), smokeFleet, smokeRelease)
	}
}

// checkSmokeAudit fails the test unless the audit log holds the six changes
// of the user agent, each with its personal access token, and no other entry
// of the agent, and no entry of those actions by anyone else.
func checkSmokeAudit(t *testing.T, svc *fleetdtest.Service, agent string) {
	t.Helper()
	wantActions := map[string]bool{
		"device-type.create": false, "release.create": false, "device-type.set": false,
		"fleet.create": false, "enrollment-token.create": false, "enrollment.approve": false,
	}
	// The admin's two entries, the agent's user and token, come before.
	var agentEntries int
	for _, e := range auditEntries(t, svc) {
		if e.User != agent {
			if _, ok := wantActions[e.Action]; ok {
				t.Errorf("audit entry %s names user %q, want the agent %q", e.Action, e.User, agent)
			}
			continue
		}
		agentEntries++
		if _, ok := wantActions[e.Action]; !ok {
			t.Errorf("unexpected audit entry of the agent %+v", e)
			continue
		}
		wantActions[e.Action] = true
		if e.Credential.Kind != "pat" {
			t.Errorf("audit entry %s has credential kind %q, want pat", e.Action, e.Credential.Kind)
		}
	}
	if agentEntries != len(wantActions) {
		t.Errorf("the audit log holds %d entries of the agent, want its %d changes", agentEntries, len(wantActions))
	}
	for action, seen := range wantActions {
		if !seen {
			t.Errorf("no audit entry for %s", action)
		}
	}
}
