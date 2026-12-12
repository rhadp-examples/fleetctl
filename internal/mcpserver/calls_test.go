package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/txsvc/fleetctl/internal/fleetd"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/mcpserver"
)

// callTool calls the tool name with arguments over session and fails the
// test when the call fails at the protocol level.
func callTool(t *testing.T, session *mcp.ClientSession, name string, arguments map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		t.Fatalf("tools/call %s: %v", name, err)
	}
	return res
}

// resultText returns the text of a tool result's one text content.
func resultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("result has %d contents, want 1", len(res.Content))
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("result content is %T, want text", res.Content[0])
	}
	return text.Text
}

// toolError returns the error envelope of a tool result that is a tool error,
// and fails the test when it is not one.
func toolError(t *testing.T, res *mcp.CallToolResult) fleetdtest.ErrorBody {
	t.Helper()
	text := resultText(t, res)
	if !res.IsError {
		t.Fatalf("result is not a tool error: %s", text)
	}
	return fleetdtest.DecodeError(t, []byte(text))
}

func TestCallsWithArgumentsThatDoNotMatchTheSchemaAreRefused(t *testing.T) {
	svc := fleetdtest.Start(t)
	session := connect(t, svc, svc.AdminToken)

	tests := []struct {
		name      string
		tool      string
		arguments map[string]any
		argument  string
	}{
		{"a required argument missing", "device_show", map[string]any{}, "did"},
		{"an argument the schema does not name", "fleet_list", map[string]any{"nope": "x"}, "nope"},
		{"a string argument given a number", "device_type_show", map[string]any{"name": 7}, "name"},
		{"an integer argument given a string", "fleet_list", map[string]any{"limit": "ten"}, "limit"},
		{"an integer argument given a fraction", "audit_list", map[string]any{"limit": 1.5}, "limit"},
		{"an integer argument given a numeric string", "audit_list", map[string]any{"limit": "5"}, "limit"},
		{"an integer argument of a change given a numeric string", "enrollment_token_create", map[string]any{"count": "2"}, "count"},
		{"an integer argument beyond 64 bits", "audit_list", map[string]any{"limit": json.RawMessage("1e30")}, "limit"},
		{"a list argument given a string", "device_list", map[string]any{"label": "env=prod"}, "label"},
		{"a string argument of a change given a number", "device_type_create", map[string]any{
			"name": "demo-a", "os_image_repository": "quay.io/ns/os", "architecture": 7,
		}, "architecture"},
		{"a boolean argument given a string", "fleet_delete", map[string]any{"name": "prod", "confirm": "yes"}, "confirm"},
		{"an object argument given a list", "fleet_create", map[string]any{
			"name": "prod", "device_type": "demo-a", "selector": []string{"env=prod"},
		}, "selector"},
		{"an object argument with a value that is not a string", "enrollment_approve", map[string]any{
			"did": did(1), "labels": map[string]any{"env": 7},
		}, "labels"},
		{"an object of strings with a null value", "enrollment_approve", map[string]any{
			"did": did(1), "labels": map[string]any{"env": nil},
		}, "labels"},
		{"a list of strings with a null item", "device_list", map[string]any{"label": []any{"env=prod", nil}}, "label"},
		{"a list of objects given an object", "release_create", map[string]any{
			"name": "r1", "device_type": "demo-a", "os_image_digest": digest("a"), "apps": map[string]any{},
		}, "apps"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := toolError(t, callTool(t, session, tt.tool, tt.arguments))
			if e.Error.Code != http.StatusBadRequest || e.Error.ErrorType != "invalid-request" {
				t.Errorf("error = %+v, want code 400 and error_type invalid-request", e.Error)
			}
			if !strings.Contains(e.Error.Message, tt.argument) {
				t.Errorf("message %q does not name the argument %s", e.Error.Message, tt.argument)
			}
		})
	}
}

// jsonEqual reports whether a and b hold the same JSON value.
func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		t.Fatalf("decode %s: %v", a, err)
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	ca, _ := json.Marshal(va)
	cb, _ := json.Marshal(vb)
	return bytes.Equal(ca, cb)
}

// did returns the DID of device n: n in 32 hexadecimal digits.
func did(n int) string {
	return fmt.Sprintf("%032x", n)
}

// digest returns a sha256 digest whose 64 hexadecimal characters are all c.
func digest(c string) string {
	return "sha256:" + strings.Repeat(c, 64)
}

// mustDo sends one REST request with the admin token, and fails the test
// unless the fleet service answers status.
func mustDo(t *testing.T, svc *fleetdtest.Service, method, path string, body any, status int) []byte {
	t.Helper()
	got, raw := svc.Do(t, method, path, svc.AdminToken, body)
	if got != status {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, got, status, raw)
	}
	return raw
}

// createDeviceType creates the device type name for aarch64 with the admin
// token.
func createDeviceType(t *testing.T, svc *fleetdtest.Service, name string) {
	t.Helper()
	mustDo(t, svc, http.MethodPost, "/api/v1/device-types", map[string]any{
		"name": name, "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
	}, http.StatusCreated)
}

// createRelease creates the release name of deviceType, without apps, with
// the admin token.
func createRelease(t *testing.T, svc *fleetdtest.Service, name, deviceType string) {
	t.Helper()
	mustDo(t, svc, http.MethodPost, "/api/v1/releases", map[string]any{
		"name": name, "device_type": deviceType, "os_image_digest": digest("a"), "apps": []any{},
	}, http.StatusCreated)
}

// enrollDevice adds the device did of deviceType through an enrollment
// request that the admin token approves.
func enrollDevice(t *testing.T, svc *fleetdtest.Service, did, deviceType string) {
	t.Helper()
	svc.RequestEnrollment(t, did, deviceType)
	mustDo(t, svc, http.MethodPost, "/api/v1/enrollments/"+did+"/approve", map[string]any{}, http.StatusOK)
}

// everyPermissionBut returns every permission the fleet service registers,
// each "resource:action", except except.
func everyPermissionBut(except string) []string {
	var perms []string
	for _, p := range fleetd.Permissions() {
		if name := p.Resource + ":" + p.Action; name != except {
			perms = append(perms, name)
		}
	}
	return perms
}

// fleetState returns what the fleet service holds, as the admin token reads
// it: the device types, the releases, the fleets, the devices, the
// enrollment tokens and requests, and the audit log.
func fleetState(t *testing.T, svc *fleetdtest.Service) string {
	t.Helper()
	var state strings.Builder
	for _, path := range []string{
		"/api/v1/device-types", "/api/v1/releases", "/api/v1/fleets", "/api/v1/devices",
		"/api/v1/enrollment-tokens", "/api/v1/enrollments", "/api/v1/audit",
	} {
		state.Write(mustDo(t, svc, http.MethodGet, path+"?limit=1000", nil, http.StatusOK))
		state.WriteByte('\n')
	}
	return state.String()
}

// resultJSON returns the JSON of a tool result that is not a tool error, and
// fails the test unless its text content and its structured content are
// the same JSON.
func resultJSON(t *testing.T, res *mcp.CallToolResult) []byte {
	t.Helper()
	text := resultText(t, res)
	if res.IsError {
		t.Fatalf("result is a tool error: %s", text)
	}
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	if !jsonEqual(t, []byte(text), structured) {
		t.Fatalf("structured content %s is not the text %s", structured, text)
	}
	return []byte(text)
}

func TestCallsWithoutThePermissionOfTheirActionAreRefusedAndChangeNothing(t *testing.T) {
	svc := fleetdtest.Start(t)
	createDeviceType(t, svc, "demo-a")
	enrollDevice(t, svc, did(1), "demo-a")
	svc.RequestEnrollment(t, did(2), "demo-a")

	tests := []struct {
		name      string
		tool      string
		arguments map[string]any
		lacking   string
	}{
		{"device_type_create without device_types:write", "device_type_create", map[string]any{
			"name": "demo-b", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
		}, "device_types:write"},
		{"device_show without devices:read", "device_show", map[string]any{"did": did(1)}, "devices:read"},
		{"enrollment_approve without enrollments:write", "enrollment_approve", map[string]any{"did": did(2)}, "enrollments:write"},
		{"audit_list without audit:read", "audit_list", map[string]any{}, "audit:read"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token := svc.CreateToken(t, svc.CreateLocalUser(t, fmt.Sprintf("agent%d", i)), everyPermissionBut(tt.lacking)...)
			before := fleetState(t, svc)

			e := toolError(t, callTool(t, connect(t, svc, token), tt.tool, tt.arguments))
			if e.Error.Code != http.StatusForbidden || e.Error.ErrorType != "forbidden" {
				t.Errorf("error = %+v, want code 403 and error_type forbidden", e.Error)
			}
			if after := fleetState(t, svc); after != before {
				t.Errorf("the fleet service changed:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

func TestRefusalsOfAnActionComeBackAsTheRESTAPIGivesThem(t *testing.T) {
	svc := fleetdtest.Start(t)
	createDeviceType(t, svc, "demo-a")
	createRelease(t, svc, "r1", "demo-a")
	mustDo(t, svc, http.MethodPatch, "/api/v1/device-types/demo-a", map[string]any{"default_release": "r1"}, http.StatusOK)
	enrollDevice(t, svc, did(1), "demo-a")
	session := connect(t, svc, svc.AdminToken)

	tagged := map[string]any{
		"name": "r2", "device_type": "demo-a", "os_image_digest": digest("a"),
		"apps": []any{map[string]any{
			"name": "ticker", "class": "independent", "image": "quay.io/ns/ticker:1.0", "activation": "restart",
		}},
	}
	tests := []struct {
		name      string
		tool      string
		arguments map[string]any
		method    string
		path      string
		body      any
		wantCode  int
		wantType  string
	}{
		{"device_type_show of an unknown name", "device_type_show", map[string]any{"name": "nope"},
			http.MethodGet, "/api/v1/device-types/nope", nil, http.StatusNotFound, "unknown-device-type"},
		{"release_create with an app image by tag", "release_create", tagged,
			http.MethodPost, "/api/v1/releases", tagged, http.StatusConflict, "not-pinned"},
		{"release_delete of a device type's default release", "release_delete", map[string]any{"name": "r1", "confirm": true},
			http.MethodDelete, "/api/v1/releases/r1", nil, http.StatusConflict, "in-use"},
		{"enrollment_approve of an approved request", "enrollment_approve", map[string]any{"did": did(1)},
			http.MethodPost, "/api/v1/enrollments/" + did(1) + "/approve", map[string]any{}, http.StatusConflict, "wrong-state"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := callTool(t, session, tt.tool, tt.arguments)
			e := toolError(t, res)
			if e.Error.Code != tt.wantCode || e.Error.ErrorType != tt.wantType {
				t.Errorf("error = %+v, want code %d and error_type %s", e.Error, tt.wantCode, tt.wantType)
			}
			status, want := svc.Do(t, tt.method, tt.path, svc.AdminToken, tt.body)
			if status != tt.wantCode {
				t.Fatalf("%s %s: status %d, want %d: %s", tt.method, tt.path, status, tt.wantCode, want)
			}
			if got := resultText(t, res); !jsonEqual(t, []byte(got), want) {
				t.Errorf("tool error %s, want the REST API's %s", got, want)
			}
		})
	}
}

func TestDeletesWithoutConfirmAreRefusedAndDeleteNothing(t *testing.T) {
	svc := fleetdtest.Start(t)
	createDeviceType(t, svc, "demo-a")
	createDeviceType(t, svc, "spare")
	createRelease(t, svc, "r1", "demo-a")
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "prod", "device_type": "demo-a"}, http.StatusCreated)
	enrollDevice(t, svc, did(1), "demo-a")
	session := connect(t, svc, svc.AdminToken)

	tests := []struct {
		tool  string
		names map[string]any
		path  string
	}{
		{"device_type_delete", map[string]any{"name": "spare"}, "/api/v1/device-types/spare"},
		{"release_delete", map[string]any{"name": "r1"}, "/api/v1/releases/r1"},
		{"fleet_delete", map[string]any{"name": "prod"}, "/api/v1/fleets/prod"},
		{"device_delete", map[string]any{"did": did(1)}, "/api/v1/devices/" + did(1)},
	}
	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			arguments := func(confirm any) map[string]any {
				args := map[string]any{}
				for k, v := range tt.names {
					args[k] = v
				}
				if confirm != nil {
					args["confirm"] = confirm
				}
				return args
			}
			for _, refused := range []struct {
				name      string
				arguments map[string]any
			}{
				{"without confirm", arguments(nil)},
				{"with confirm false", arguments(false)},
			} {
				e := toolError(t, callTool(t, session, tt.tool, refused.arguments))
				if e.Error.Code != http.StatusBadRequest || e.Error.ErrorType != "confirm-required" {
					t.Errorf("%s: error = %+v, want code 400 and error_type confirm-required", refused.name, e.Error)
				}
				if status, raw := svc.Do(t, http.MethodGet, tt.path, svc.AdminToken, nil); status != http.StatusOK {
					t.Errorf("%s: GET %s: status %d, want 200, the object still there: %s", refused.name, tt.path, status, raw)
				}
			}

			got := resultJSON(t, callTool(t, session, tt.tool, arguments(true)))
			if !jsonEqual(t, got, []byte("{}")) {
				t.Errorf("result %s, want {}", got)
			}
			if status, raw := svc.Do(t, http.MethodGet, tt.path, svc.AdminToken, nil); status != http.StatusNotFound {
				t.Errorf("GET %s after the delete: status %d, want 404: %s", tt.path, status, raw)
			}
		})
	}
}

func TestAChangingToolDoesItsActionAndReturnsWhatItsEndpointReturns(t *testing.T) {
	svc := fleetdtest.Start(t)
	session := connect(t, svc, svc.AdminToken)

	// call calls the tool, and fails the test unless the result is the JSON
	// that GET path answers afterwards, when path is not empty; it returns the
	// result's JSON.
	call := func(t *testing.T, tool string, arguments map[string]any, path string) map[string]any {
		t.Helper()
		got := resultJSON(t, callTool(t, session, tool, arguments))
		if path != "" {
			if want := mustDo(t, svc, http.MethodGet, path, nil, http.StatusOK); !jsonEqual(t, got, want) {
				t.Errorf("%s: result %s, want what GET %s answers, %s", tool, got, path, want)
			}
		}
		var object map[string]any
		fleetdtest.Decode(t, got, &object)
		return object
	}

	call(t, "device_type_create", map[string]any{
		"name": "demo-a", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
	}, "/api/v1/device-types/demo-a")
	svc.RequestEnrollment(t, did(1), "demo-a")
	svc.RequestEnrollment(t, did(2), "demo-a")
	call(t, "release_create", map[string]any{
		"name": "r1", "device_type": "demo-a", "os_image_digest": digest("a"),
		"apps": []any{map[string]any{
			"name": "ticker", "class": "independent", "image": "quay.io/ns/ticker@" + digest("b"), "activation": "restart",
			"config_files": []any{map[string]any{"path": "/etc/ticker.conf", "content": "interval=5\n"}},
		}},
	}, "/api/v1/releases/r1")
	call(t, "device_type_set", map[string]any{"name": "demo-a", "default_release": "r1"}, "/api/v1/device-types/demo-a")
	call(t, "fleet_create", map[string]any{
		"name": "prod", "device_type": "demo-a", "selector": map[string]any{"env": "prod"},
		"release": "r1", "config_values": map[string]any{"tier": "gold"},
	}, "/api/v1/fleets/prod")
	call(t, "fleet_set", map[string]any{"name": "prod", "update_mode": "safe", "release": nil}, "/api/v1/fleets/prod")

	if got := call(t, "enrollment_approve", map[string]any{"did": did(1), "labels": map[string]any{"env": "prod"}}, ""); got["state"] != "Approved" {
		t.Errorf("enrollment_approve: state %v, want Approved", got["state"])
	}
	call(t, "device_label", map[string]any{"did": did(1), "labels": map[string]any{"site": "berlin", "env": nil}}, "/api/v1/devices/"+did(1))
	call(t, "device_override_set", map[string]any{"did": did(1), "release": "r1", "update_mode": nil}, "/api/v1/devices/"+did(1))
	if got := call(t, "device_override_clear", map[string]any{"did": did(1)}, "/api/v1/devices/"+did(1)); got["override"] != nil {
		t.Errorf("device_override_clear: override %v, want null", got["override"])
	}
	device := call(t, "device_show", map[string]any{"did": did(1)}, "")
	if labels, _ := device["labels"].(map[string]any); labels["site"] != "berlin" || labels["env"] != nil {
		t.Errorf("device labels %v, want site=berlin alone", device["labels"])
	}

	if got := call(t, "enrollment_deny", map[string]any{"did": did(2), "reason": "unknown site"}, ""); got["state"] != "Rejected" {
		t.Errorf("enrollment_deny: state %v, want Rejected", got["state"])
	}
	if got := call(t, "enrollment_reopen", map[string]any{"did": did(2)}, ""); got["state"] != "Pending" {
		t.Errorf("enrollment_reopen: state %v, want Pending", got["state"])
	}

	tokens := call(t, "enrollment_token_create", map[string]any{"count": 2, "ttl": "1h"}, "")
	items, _ := tokens["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("enrollment_token_create: %d tokens, want 2: %v", len(items), tokens)
	}
	id, _ := items[0].(map[string]any)["id"].(string)
	if got := call(t, "enrollment_token_revoke", map[string]any{"id": id}, ""); len(got) != 0 {
		t.Errorf("enrollment_token_revoke: result %v, want {}", got)
	}
}

func TestAToolCallIsInTheAuditLogAsTheSameRESTRequestIs(t *testing.T) {
	svc := fleetdtest.Start(t)
	userID := svc.CreateLocalUser(t, "agent")
	token := svc.CreateToken(t, userID, "device_types:write")

	if status, raw := svc.Do(t, http.MethodPost, "/api/v1/device-types", token, map[string]any{
		"name": "a", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
	}); status != http.StatusCreated {
		t.Fatalf("create device type a: status %d: %s", status, raw)
	}
	session := connect(t, svc, token)
	for _, name := range []string{"b", "c"} {
		resultJSON(t, callTool(t, session, "device_type_create", map[string]any{
			"name": name, "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
		}))
	}

	rest := entriesOn(t, svc, "device-types/a")
	if len(rest) != 1 {
		t.Fatalf("%d audit entries on device-types/a, want 1", len(rest))
	}
	r := rest[0]
	requestIDs := map[string]bool{r.RequestID: true}
	for _, name := range []string{"b", "c"} {
		tool := entriesOn(t, svc, "device-types/"+name)
		if len(tool) != 1 {
			t.Fatalf("%d audit entries on device-types/%s, want 1", len(tool), name)
		}
		c := tool[0]
		if c.Action != r.Action || c.User != r.User || c.Credential != r.Credential {
			t.Errorf("%s: tool call's entry %+v, want the action, user and credential of the REST request's %+v", name, c, r)
		}
		if c.User != userID || c.Credential.Kind != "pat" || c.Credential.ID == "" {
			t.Errorf("%s: tool call's entry names user %q and credential %+v, want %s with a pat", name, c.User, c.Credential, userID)
		}
		if c.RequestID == "" || requestIDs[c.RequestID] {
			t.Errorf("%s: tool call's request id %q, want one of its own, not one of %v", name, c.RequestID, requestIDs)
		}
		requestIDs[c.RequestID] = true
	}
}

func TestNothingIsRecordedForReadsRefusalsToolListOrInitialize(t *testing.T) {
	svc := fleetdtest.Start(t)
	createDeviceType(t, svc, "demo-a")
	reader := svc.CreateToken(t, svc.CreateLocalUser(t, "reader"), everyPermissionBut("device_types:write")...)
	before := len(auditEntries(t, svc))

	session := connect(t, svc, svc.AdminToken)
	listTools(t, session)
	resultJSON(t, callTool(t, session, "device_type_list", map[string]any{}))
	refusals := []struct {
		name      string
		session   *mcp.ClientSession
		tool      string
		arguments map[string]any
		wantType  string
	}{
		{"a forbidden call", connect(t, svc, reader), "device_type_create", map[string]any{
			"name": "demo-b", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
		}, "forbidden"},
		{"a call missing an argument", session, "device_type_create", map[string]any{
			"name": "demo-b", "os_image_repository": "quay.io/ns/os",
		}, "invalid-request"},
		{"a delete without confirm", session, "device_type_delete", map[string]any{"name": "demo-a"}, "confirm-required"},
		{"a call the action refuses", session, "device_type_create", map[string]any{
			"name": "demo-a", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
		}, "already-exists"},
	}
	for _, r := range refusals {
		if e := toolError(t, callTool(t, r.session, r.tool, r.arguments)); e.Error.ErrorType != r.wantType {
			t.Errorf("%s: error_type %q, want %s", r.name, e.Error.ErrorType, r.wantType)
		}
	}

	if after := len(auditEntries(t, svc)); after != before {
		t.Errorf("audit entries: %d, were %d before; want no new entry", after, before)
	}
}

func TestDeviceShowReturnsTheDevicesLastReportAndWhenItArrivedBesideItsDesiredState(t *testing.T) {
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b})
	createDeviceType(t, svc, "demo-a")
	enrollDevice(t, svc, did(1), "demo-a")
	session := connect(t, svc, svc.AdminToken)
	show := func() map[string]json.RawMessage {
		t.Helper()
		raw := resultJSON(t, callTool(t, session, "device_show", map[string]any{"did": did(1)}))
		var shown map[string]json.RawMessage
		fleetdtest.Decode(t, raw, &shown)
		for _, key := range []string{"actual", "last_seen", "desired"} {
			if _, ok := shown[key]; !ok {
				t.Fatalf("device_show returned no %q: %s", key, raw)
			}
		}
		return shown
	}

	if shown := show(); string(shown["actual"]) != "null" || string(shown["last_seen"]) != "null" {
		t.Errorf("device_show of a device that never reported returned actual %s and last_seen %s, want null for both",
			shown["actual"], shown["last_seen"])
	}

	report := `{"did":"` + did(1) + `","qm":"Running","x":[1,2]}`
	b.Connect(t, did(1)).Publish(t, fleetdtest.InventoryPublication(did(1), []byte(report)))
	deadline := time.Now().Add(5 * time.Second)
	shown := show()
	for string(shown["actual"]) != report {
		if time.Now().After(deadline) {
			t.Fatalf("device_show returned actual %s 5 s after the report, want %s", shown["actual"], report)
		}
		time.Sleep(10 * time.Millisecond)
		shown = show()
	}
	var seen time.Time
	if err := json.Unmarshal(shown["last_seen"], &seen); err != nil || time.Since(seen).Abs() > 5*time.Second {
		t.Errorf("device_show returned last_seen %s (%v), want the time the report arrived, just now", shown["last_seen"], err)
	}
	var rest map[string]json.RawMessage
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices/"+did(1), nil, http.StatusOK), &rest)
	if !bytes.Equal(shown["actual"], rest["actual"]) || !bytes.Equal(shown["last_seen"], rest["last_seen"]) {
		t.Errorf("device_show returned actual %s seen at %s, want what the REST API answers, %s at %s",
			shown["actual"], shown["last_seen"], rest["actual"], rest["last_seen"])
	}
}

func TestStatusAndTheTwoUpdatesAreToolsOfTheirCommandsAndAnUpdateReturnsTheNudgesOfTheRESTAnswer(t *testing.T) {
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true})
	createDeviceType(t, svc, "demo-a")
	enrollDevice(t, svc, did(1), "demo-a")
	enrollDevice(t, svc, did(2), "demo-a")
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "prod", "device_type": "demo-a"}, http.StatusCreated)
	session := connect(t, svc, svc.AdminToken)

	// Each of the three is a tool, with a fleetctl command of its name, and
	// an update takes the command's arguments.
	tools := toolsOf(t, session)
	commands := mcpserver.FleetctlCommands()
	for name, arguments := range map[string][]string{
		"status":        {},
		"device_update": {"did", "now", "ttl_seconds", "wait_seconds"},
		"fleet_update":  {"name", "now", "ttl_seconds", "wait_seconds"},
	} {
		tool, ok := tools[name]
		if !ok {
			t.Errorf("no tool %s", name)
			continue
		}
		if !slices.Contains(commands, name) {
			t.Errorf("the tool %s has no fleetctl command among %v", name, commands)
		}
		got := slices.Sorted(maps.Keys(tool.InputSchema.Properties))
		if !slices.Equal(got, arguments) {
			t.Errorf("the tool %s takes %v, want %v", name, got, arguments)
		}
	}
	for name, tool := range tools {
		if !strings.HasSuffix(name, "_update") {
			continue
		}
		props := tool.InputSchema.Properties
		if props["now"]["type"] != "boolean" || props["ttl_seconds"]["type"] != "integer" || props["wait_seconds"]["type"] != "integer" {
			t.Errorf("%s: now, ttl_seconds and wait_seconds are %v, %v and %v; want a boolean and two integers",
				name, props["now"]["type"], props["ttl_seconds"]["type"], props["wait_seconds"]["type"])
		}
		if props["ttl_seconds"]["minimum"] != float64(1) || props["ttl_seconds"]["maximum"] != float64(86400) ||
			props["wait_seconds"]["minimum"] != float64(1) || props["wait_seconds"]["maximum"] != float64(300) {
			t.Errorf("%s: ttl_seconds is %v and wait_seconds %v, want 1 to 86400 and 1 to 300", name, props["ttl_seconds"], props["wait_seconds"])
		}
	}

	// Device 1 answers its nudges as a device's QM agent does; device 2 is
	// not connected.
	nudged := b.Connect(t, did(1)).AnswerNudges(t, 0)
	type nudge struct {
		DID   string `json:"did"`
		State string `json:"state"`
	}
	var updated struct {
		Nudges []nudge `json:"nudges"`
	}
	raw := resultJSON(t, callTool(t, session, "device_update", map[string]any{"did": did(1), "now": true}))
	fleetdtest.Decode(t, raw, &updated)
	if want := []nudge{{did(1), "Acknowledged"}}; !slices.Equal(updated.Nudges, want) || nudged() != 1 {
		t.Errorf("device_update returned %s after %d nudges, want %v after one", raw, nudged(), want)
	}
	if rest := mustDo(t, svc, http.MethodPost, "/api/v1/devices/"+did(1)+"/update", map[string]any{}, http.StatusOK); !jsonEqual(t, raw, rest) {
		t.Errorf("device_update returned %s, want what the REST API answers, %s", raw, rest)
	}

	began := time.Now()
	raw = resultJSON(t, callTool(t, session, "fleet_update", map[string]any{"name": "prod", "now": true, "ttl_seconds": 60, "wait_seconds": 1}))
	took := time.Since(began)
	fleetdtest.Decode(t, raw, &updated)
	if want := []nudge{{did(1), "Acknowledged"}, {did(2), "Sent"}}; !slices.Equal(updated.Nudges, want) {
		t.Errorf("fleet_update returned %s, want %v", raw, want)
	}
	if took < time.Second || took > 3*time.Second {
		t.Errorf("fleet_update with wait_seconds 1 returned after %s, want after about 1 s", took)
	}
	if rest := mustDo(t, svc, http.MethodPost, "/api/v1/fleets/prod/update", map[string]any{"ttl_seconds": 60, "wait_seconds": 1}, http.StatusOK); !jsonEqual(t, raw, rest) {
		t.Errorf("fleet_update returned %s, want what the REST API answers, %s", raw, rest)
	}
	for resource, action := range map[string]string{"devices/" + did(1): "device.update", "fleets/prod": "fleet.update"} {
		var actions []string
		for _, e := range entriesOn(t, svc, resource) {
			if strings.HasSuffix(e.Action, ".update") {
				actions = append(actions, e.Action)
			}
		}
		if !slices.Equal(actions, []string{action, action}) {
			t.Errorf("the audit log holds %v on %s, want %s for the tool's call and for the REST request", actions, resource, action)
		}
	}
}

func TestAnUpdateToolSendsNothingWithoutNowOrWithATimeTheEndpointDoesNotTake(t *testing.T) {
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true})
	createDeviceType(t, svc, "demo-a")
	enrollDevice(t, svc, did(1), "demo-a")
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "prod", "device_type": "demo-a"}, http.StatusCreated)
	session := connect(t, svc, svc.AdminToken)
	nudged := b.Connect(t, did(1)).AnswerNudges(t, 0)

	// An update is sent only when now is true, as the command needs --now,
	// and with times the endpoint takes.
	before, sent := len(auditEntries(t, svc)), nudged()
	for _, refused := range []struct {
		tool      string
		arguments map[string]any
		named     string
	}{
		{"device_update", map[string]any{"did": did(1)}, "now"},
		{"device_update", map[string]any{"did": did(1), "now": false}, "now"},
		{"device_update", map[string]any{"did": did(1), "now": "yes"}, "now"},
		{"fleet_update", map[string]any{"name": "prod"}, "now"},
		{"fleet_update", map[string]any{"name": "prod", "now": false, "wait_seconds": 1}, "now"},
		{"device_update", map[string]any{"did": did(1), "now": true, "ttl_seconds": 0}, "ttl_seconds"},
		{"device_update", map[string]any{"did": did(1), "now": true, "ttl_seconds": 86401}, "ttl_seconds"},
		{"device_update", map[string]any{"did": did(1), "now": true, "ttl_seconds": 1.5}, "ttl_seconds"},
		{"fleet_update", map[string]any{"name": "prod", "now": true, "wait_seconds": 0}, "wait_seconds"},
		{"fleet_update", map[string]any{"name": "prod", "now": true, "wait_seconds": 301}, "wait_seconds"},
		{"fleet_update", map[string]any{"name": "prod", "now": true, "force": true}, "force"},
	} {
		e := toolError(t, callTool(t, session, refused.tool, refused.arguments))
		if e.Error.Code != http.StatusBadRequest || e.Error.ErrorType != "invalid-request" || !strings.Contains(e.Error.Message, refused.named) {
			t.Errorf("%s with %v: error %+v, want 400 invalid-request naming %s", refused.tool, refused.arguments, e.Error, refused.named)
		}
	}
	time.Sleep(300 * time.Millisecond)
	if after := len(auditEntries(t, svc)); after != before || nudged() != sent {
		t.Errorf("after the refused calls the audit log holds %d entries and the device got %d nudges, want %d and %d as before", after, nudged(), before, sent)
	}
}
