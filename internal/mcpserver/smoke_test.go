package mcpserver_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/txsvc/fleetctl/internal/fleetd"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
)

// agentCall calls the tool name over session, fails the test when the result
// is a tool error, and returns the result's JSON, checking that its text and
// its structured content carry the same value.
func agentCall(t *testing.T, session *mcp.ClientSession, name string, arguments map[string]any) []byte {
	t.Helper()
	res := callTool(t, session, name, arguments)
	text := resultText(t, res)
	if res.IsError {
		t.Fatalf("%s returned a tool error: %s", name, text)
	}
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal the structured content of %s: %v", name, err)
	}
	if !jsonEqual(t, structured, []byte(text)) {
		t.Fatalf("%s: structured content %s is not its text %s", name, structured, text)
	}
	return []byte(text)
}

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
	const (
		deviceType = "demo-a"
		release    = "r1"
		fleet      = "prod"
	)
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
	tools := listTools(t, session)
	if len(tools) != len(everyTool) {
		t.Fatalf("tools/list returned %d tools, want %d", len(tools), len(everyTool))
	}
	for _, tool := range tools {
		if tool.InputSchema == nil {
			t.Errorf("tool %s has no input schema", tool.Name)
		}
	}

	created := agentCall(t, session, "device_type_create", map[string]any{
		"name": deviceType, "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
	})
	sameAsREST(t, svc, token, "device_type_create", created, "/api/v1/device-types/"+deviceType)

	created = agentCall(t, session, "release_create", map[string]any{
		"name": release, "device_type": deviceType, "os_image_digest": digest("a"), "apps": []any{},
	})
	sameAsREST(t, svc, token, "release_create", created, "/api/v1/releases/"+release)

	created = agentCall(t, session, "device_type_set", map[string]any{"name": deviceType, "default_release": release})
	sameAsREST(t, svc, token, "device_type_set", created, "/api/v1/device-types/"+deviceType)

	created = agentCall(t, session, "fleet_create", map[string]any{
		"name": fleet, "device_type": deviceType, "selector": map[string]any{"env": "prod"}, "release": release,
	})
	sameAsREST(t, svc, token, "fleet_create", created, "/api/v1/fleets/"+fleet)

	var issued struct {
		Items []struct {
			ID    string `json:"id"`
			Token string `json:"token"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, agentCall(t, session, "enrollment_token_create", map[string]any{}), &issued)
	if len(issued.Items) != 1 || issued.Items[0].Token == "" {
		t.Fatalf("enrollment_token_create issued %+v, want one token with its plaintext", issued.Items)
	}

	// The agent passes the token to the device, which asks to enroll with it.
	svc.RequestEnrollmentWith(t, issued.Items[0].Token, deviceDID, deviceType)

	pending := agentCall(t, session, "enrollment_list", map[string]any{"state": "Pending"})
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
	fleetdtest.Decode(t, agentCall(t, session, "enrollment_approve", map[string]any{
		"did": deviceDID, "labels": map[string]any{"env": "prod"},
	}), &decision)
	if decision.DID != deviceDID || decision.State != "Approved" {
		t.Fatalf("enrollment_approve decided %+v, want %s Approved", decision, deviceDID)
	}

	shown := agentCall(t, session, "device_show", map[string]any{"did": deviceDID})
	sameAsREST(t, svc, token, "device_show", shown, "/api/v1/devices/"+deviceDID)
	var device struct {
		State   string  `json:"state"`
		Fleet   *string `json:"fleet"`
		Desired struct {
			Release *string `json:"release"`
		} `json:"desired"`
	}
	fleetdtest.Decode(t, shown, &device)
	if device.State != "Enrolled" || nameOf(device.Fleet) != fleet || nameOf(device.Desired.Release) != release {
		t.Errorf("device_show returned state %q, fleet %q and desired release %q; want Enrolled, %s and %s",
			device.State, nameOf(device.Fleet), nameOf(device.Desired.Release), fleet, release)
	}

	// The audit log holds the agent's six changes, each with its user and
	// its personal access token.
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
