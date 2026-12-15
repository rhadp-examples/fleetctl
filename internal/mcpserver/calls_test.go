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
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/mcpserver"
	"github.com/rhadp/fleetctl/internal/pki"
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
			"name": "demo-a", "os_image_repository": "ghcr.io/ns/os", "architecture": 7,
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
		"name": name, "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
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

// createFeatureRelease creates the release name of deviceType, whose apps
// are the features, each with a signal of its own name, with the admin
// token.
func createFeatureRelease(t *testing.T, svc *fleetdtest.Service, name, deviceType string, features ...string) {
	t.Helper()
	apps := []any{}
	for _, feature := range features {
		apps = append(apps, map[string]any{
			"name": feature, "class": "feature-on-demand", "image": "ghcr.io/ns/" + feature + "@" + digest("b"),
			"activation": "restart", "signal": feature + "=on",
		})
	}
	mustDo(t, svc, http.MethodPost, "/api/v1/releases", map[string]any{
		"name": name, "device_type": deviceType, "os_image_digest": digest("a"), "apps": apps,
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
			"name": "demo-b", "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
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
			"name": "ticker", "class": "independent", "image": "ghcr.io/ns/ticker:1.0", "activation": "restart",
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
		"name": "demo-a", "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
	}, "/api/v1/device-types/demo-a")
	svc.RequestEnrollment(t, did(1), "demo-a")
	svc.RequestEnrollment(t, did(2), "demo-a")
	call(t, "release_create", map[string]any{
		"name": "r1", "device_type": "demo-a", "os_image_digest": digest("a"),
		"apps": []any{map[string]any{
			"name": "ticker", "class": "independent", "image": "ghcr.io/ns/ticker@" + digest("b"), "activation": "restart",
			"config_files": []any{map[string]any{"path": "/etc/ticker.conf", "content": "interval=5\n"}},
		}},
	}, "/api/v1/releases/r1")
	call(t, "device_type_set", map[string]any{"name": "demo-a", "default_release": "r1"}, "/api/v1/device-types/demo-a")
	call(t, "fleet_create", map[string]any{
		"name": "prod", "device_type": "demo-a", "selector": map[string]any{"env": "prod"},
		"release": "r1", "config_values": map[string]any{"tier": "gold"},
	}, "/api/v1/fleets/prod")
	call(t, "fleet_set", map[string]any{"name": "prod", "update_mode": "safe", "release": nil}, "/api/v1/fleets/prod")

	if got := call(t, "enrollment_approve", map[string]any{"did": did(1), "labels": map[string]any{"env": "prod"}}, ""); got["state"] != "approved" {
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

	if got := call(t, "enrollment_deny", map[string]any{"did": did(2), "reason": "unknown site"}, ""); got["state"] != "rejected" {
		t.Errorf("enrollment_deny: state %v, want Rejected", got["state"])
	}
	if got := call(t, "enrollment_reopen", map[string]any{"did": did(2)}, ""); got["state"] != "pending" {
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
		"name": "a", "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
	}); status != http.StatusCreated {
		t.Fatalf("create device type a: status %d: %s", status, raw)
	}
	session := connect(t, svc, token)
	for _, name := range []string{"b", "c"} {
		resultJSON(t, callTool(t, session, "device_type_create", map[string]any{
			"name": name, "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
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
			"name": "demo-b", "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
		}, "forbidden"},
		{"a call missing an argument", session, "device_type_create", map[string]any{
			"name": "demo-b", "os_image_repository": "ghcr.io/ns/os",
		}, "invalid-request"},
		{"a delete without confirm", session, "device_type_delete", map[string]any{"name": "demo-a"}, "confirm-required"},
		{"a call the action refuses", session, "device_type_create", map[string]any{
			"name": "demo-a", "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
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

	report := `{"did":"` + did(1) + `","qm":"running","x":[1,2]}`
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

func TestDeviceShowReturnsWhenTheDevicesCertificateExpiresAndTheCAItIsUnder(t *testing.T) {
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true})
	createDeviceType(t, svc, "demo-a")
	enrollDevice(t, svc, did(1), "demo-a")
	session := connect(t, svc, svc.AdminToken)

	raw := resultJSON(t, callTool(t, session, "device_show", map[string]any{"did": did(1)}))
	var shown map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &shown)
	if _, ok := shown["certificate"]; !ok {
		t.Fatalf("device_show returned no \"certificate\": %s", raw)
	}
	var certificate map[string]string
	if err := json.Unmarshal(shown["certificate"], &certificate); err != nil || len(certificate) != 2 {
		t.Fatalf("device_show returned the certificate %s (%v), want an object of not_after and ca", shown["certificate"], err)
	}
	// The device was approved just now, and its certificate is valid for 365
	// days, under the CA the fleet service signs with.
	notAfter, err := time.Parse(time.RFC3339, certificate["not_after"])
	if want := time.Now().Add(365 * 24 * time.Hour); err != nil || notAfter.Sub(want).Abs() > time.Minute {
		t.Errorf("device_show returned the certificate's not_after %q (%v), want an RFC 3339 time 365 days from now, about %s",
			certificate["not_after"], err, want.UTC().Format(time.RFC3339))
	}
	if want := pki.Fingerprint(b.CA.Cert); certificate["ca"] != want {
		t.Errorf("device_show returned the certificate's ca %q, want the SHA-256 fingerprint of the CA's certificate, %s", certificate["ca"], want)
	}
	var rest map[string]json.RawMessage
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices/"+did(1), nil, http.StatusOK), &rest)
	if !bytes.Equal(shown["certificate"], rest["certificate"]) {
		t.Errorf("device_show returned the certificate %s, want what the REST API answers, %s", shown["certificate"], rest["certificate"])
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
		"device_update": {"did", "force", "now", "ttl_seconds", "wait_seconds"},
		"fleet_update":  {"force", "name", "now", "ttl_seconds", "wait_seconds"},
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

	// Device 1 answers its nudges as a device's app agent does; device 2 is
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
	if want := []nudge{{did(1), "acknowledged"}}; !slices.Equal(updated.Nudges, want) || nudged() != 1 {
		t.Errorf("device_update returned %s after %d nudges, want %v after one", raw, nudged(), want)
	}
	if rest := mustDo(t, svc, http.MethodPost, "/api/v1/devices/"+did(1)+"/update", map[string]any{}, http.StatusOK); !jsonEqual(t, raw, rest) {
		t.Errorf("device_update returned %s, want what the REST API answers, %s", raw, rest)
	}

	began := time.Now()
	raw = resultJSON(t, callTool(t, session, "fleet_update", map[string]any{"name": "prod", "now": true, "ttl_seconds": 60, "wait_seconds": 1}))
	took := time.Since(began)
	fleetdtest.Decode(t, raw, &updated)
	if want := []nudge{{did(1), "acknowledged"}, {did(2), "sent"}}; !slices.Equal(updated.Nudges, want) {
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
		{"fleet_update", map[string]any{"name": "prod", "now": true, "force": "yes"}, "force"},
		{"device_update", map[string]any{"did": did(1), "now": true, "force": 1}, "force"},
		{"device_update", map[string]any{"did": did(1), "now": true, "force": nil}, "force"},
		{"device_update", map[string]any{"did": did(1), "force": true}, "now"},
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

// holdingReport is a report of the device did that holds back the changes
// ids, each waiting for the operator, as a app agent in safe mode lists them.
func holdingReport(did string, ids ...string) string {
	changes := []map[string]string{}
	for _, id := range ids {
		kind, target, summary := "app", "web", "restart web for revision 0123456789ab"
		if strings.HasPrefix(id, "os-") {
			kind, target, summary = "os", "os", "reboot into aaaaaaaaaaaa"
		}
		changes = append(changes, map[string]string{
			"id": id, "kind": kind, "target": target, "summary": summary,
			"state": "awaiting-approval", "reason": "operator-approval-missing", "operator": "none", "device": "approved",
		})
	}
	raw, err := json.Marshal(map[string]any{"did": did, "changes": changes})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// heldChange is a held change as approval_list lists it and as a decision's
// tool returns it.
type heldChange struct {
	DID       string  `json:"did"`
	ID        string  `json:"id"`
	Decision  *string `json:"decision"`
	DecidedBy *string `json:"decided_by"`
	DecidedAt *string `json:"decided_at"`
}

func TestTheApprovalToolsListAndDecideHeldChangesAndAForcedUpdateNeedsThePermissionToForce(t *testing.T) {
	const web, os = "app-web-0123456789ab", "os-aaaaaaaaaaaa"
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b})
	createDeviceType(t, svc, "demo-a")
	enrollDevice(t, svc, did(1), "demo-a")
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{"name": "prod", "device_type": "demo-a"}, http.StatusCreated)
	device := b.Connect(t, did(1))
	nudged := device.AnswerNudges(t, 0)
	device.Publish(t, fleetdtest.InventoryPublication(did(1), []byte(holdingReport(did(1), web, os))))
	listed := func() []heldChange {
		t.Helper()
		var page struct {
			Approvals []heldChange `json:"approvals"`
		}
		fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/approvals", nil, http.StatusOK), &page)
		return page.Approvals
	}
	for deadline := time.Now().Add(10 * time.Second); len(listed()) != 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the fleet service lists %+v 10 s after the report, want the two held changes", listed())
		}
	}

	// The agent holds every permission but the one to force.
	agent := svc.CreateLocalUser(t, "agent")
	session := connect(t, svc, svc.CreateToken(t, agent, everyPermissionBut("approvals:force")...))

	// Each of the three commands is a tool of its name, and the two updates
	// take force, which no call needs.
	tools := toolsOf(t, session)
	commands := mcpserver.FleetctlCommands()
	for name, want := range map[string]struct{ arguments, required []string }{
		"approval_list":    {[]string{"cursor", "did", "limit"}, nil},
		"approval_approve": {[]string{"change", "did"}, []string{"change", "did"}},
		"approval_deny":    {[]string{"change", "did"}, []string{"change", "did"}},
	} {
		tool, ok := tools[name]
		if !ok {
			t.Fatalf("no tool %s", name)
		}
		if !slices.Contains(commands, name) {
			t.Errorf("the tool %s has no fleetctl command among %v", name, commands)
		}
		if got := slices.Sorted(maps.Keys(tool.InputSchema.Properties)); !slices.Equal(got, want.arguments) {
			t.Errorf("the tool %s takes %v, want %v", name, got, want.arguments)
		}
		if got := slices.Sorted(slices.Values(tool.InputSchema.Required)); !slices.Equal(got, want.required) {
			t.Errorf("the tool %s requires %v, want %v", name, got, want.required)
		}
		for _, text := range []string{"did", "change", "cursor"} {
			if prop, ok := tool.InputSchema.Properties[text]; ok && prop["type"] != "string" {
				t.Errorf("%s: %s is %v, want a string", name, text, prop["type"])
			}
		}
	}
	for _, name := range []string{"device_update", "fleet_update"} {
		tool := tools[name]
		if prop := tool.InputSchema.Properties["force"]; prop == nil || prop["type"] != "boolean" || slices.Contains(tool.InputSchema.Required, "force") {
			t.Errorf("%s: force is %v and required are %v, want an optional boolean", name, prop, tool.InputSchema.Required)
		}
	}

	// The list is the REST API's, whole and of one device.
	for _, list := range []struct {
		arguments map[string]any
		path      string
	}{
		{map[string]any{}, "/api/v1/approvals"},
		{map[string]any{"did": did(1)}, "/api/v1/approvals?did=" + did(1)},
		{map[string]any{"did": did(2)}, "/api/v1/approvals?did=" + did(2)},
		{map[string]any{"did": did(1), "limit": 1}, "/api/v1/approvals?did=" + did(1) + "&limit=1"},
	} {
		got := resultJSON(t, callTool(t, session, "approval_list", list.arguments))
		if want := mustDo(t, svc, http.MethodGet, list.path, nil, http.StatusOK); !jsonEqual(t, got, want) {
			t.Errorf("approval_list with %v returned %s, want what GET %s answers, %s", list.arguments, got, list.path, want)
		}
	}

	// A decision is stored with the caller as who made it, and recorded
	// with the caller's credential.
	for _, decision := range []struct{ tool, change, want, action string }{
		{"approval_approve", web, "approved", "approval.approve"},
		{"approval_deny", os, "denied", "approval.deny"},
	} {
		var decided heldChange
		fleetdtest.Decode(t, resultJSON(t, callTool(t, session, decision.tool, map[string]any{"did": did(1), "change": decision.change})), &decided)
		if decided.DID != did(1) || decided.ID != decision.change || decided.Decision == nil || *decided.Decision != decision.want ||
			decided.DecidedBy == nil || *decided.DecidedBy != agent || decided.DecidedAt == nil {
			t.Errorf("%s returned %+v, want the change %s %s by %s at a time", decision.tool, decided, decision.change, decision.want, agent)
		}
		entries := entriesOn(t, svc, "approvals/"+did(1)+"/"+decision.change)
		if len(entries) != 1 || entries[0].Action != decision.action || entries[0].User != agent ||
			entries[0].Credential.Kind != "pat" || entries[0].Credential.ID == "" || entries[0].RequestID == "" {
			t.Errorf("the audit log holds %+v on the change %s, want one %s by %s with a pat and a request id", entries, decision.change, decision.action, agent)
		}
	}
	for i, want := range []string{"approved", "denied"} {
		if stored := listed(); len(stored) != 2 || stored[i].Decision == nil || *stored[i].Decision != want ||
			stored[i].DecidedBy == nil || *stored[i].DecidedBy != agent {
			t.Fatalf("the fleet service lists %+v after the decisions, want the first change approved and the second denied, each by %s", stored, agent)
		}
	}

	// A decision the endpoint refuses is the REST API's refusal.
	e := toolError(t, callTool(t, session, "approval_approve", map[string]any{"did": did(1), "change": "app-web-ffffffffffff"}))
	if e.Error.Code != http.StatusNotFound || e.Error.ErrorType != "unknown-change" {
		t.Errorf("approval_approve of a change never listed: error %+v, want 404 unknown-change", e.Error)
	}
	reader := connect(t, svc, svc.CreateToken(t, svc.CreateLocalUser(t, "reader"), everyPermissionBut("approvals:write")...))
	e = toolError(t, callTool(t, reader, "approval_deny", map[string]any{"did": did(1), "change": web}))
	if e.Error.Code != http.StatusForbidden || e.Error.ErrorType != "forbidden" {
		t.Errorf("approval_deny without approvals:write: error %+v, want 403 forbidden", e.Error)
	}
	if stored := listed(); stored[0].Decision == nil || *stored[0].Decision != "approved" {
		t.Errorf("the refused approval_deny changed the decision on %s to %v", web, stored[0].Decision)
	}

	// forces returns the audit entries that record a force of the device.
	forces := func() []string {
		t.Helper()
		recorded := []string{}
		for _, e := range auditEntries(t, svc) {
			if e.Action == "approval.force" && strings.HasPrefix(e.Resource, "approvals/"+did(1)) {
				recorded = append(recorded, e.User+" on "+e.Resource)
			}
		}
		return recorded
	}

	// force needs approvals:force: without it the update is refused whole.
	time.Sleep(300 * time.Millisecond)
	before, sent := len(auditEntries(t, svc)), nudged()
	for _, refused := range []struct {
		tool      string
		arguments map[string]any
	}{
		{"device_update", map[string]any{"did": did(1), "now": true, "force": true}},
		{"fleet_update", map[string]any{"name": "prod", "now": true, "force": true, "wait_seconds": 1}},
	} {
		e := toolError(t, callTool(t, session, refused.tool, refused.arguments))
		if e.Error.Code != http.StatusForbidden || e.Error.ErrorType != "forbidden" {
			t.Errorf("%s with force and without approvals:force: error %+v, want 403 forbidden", refused.tool, e.Error)
		}
	}
	time.Sleep(300 * time.Millisecond)
	if after := len(auditEntries(t, svc)); after != before || nudged() != sent {
		t.Errorf("after the refused updates the audit log holds %d entries and the device got %d nudges, want %d and %d as before", after, nudged(), before, sent)
	}

	// force false asks for nothing more than an update does.
	resultJSON(t, callTool(t, session, "device_update", map[string]any{"did": did(1), "now": true, "force": false}))
	if got := forces(); len(got) != 0 {
		t.Errorf("the audit log records the forces %v after an update with force false, want none", got)
	}

	// With the permission the update forces what the device holds.
	forcer := svc.CreateLocalUser(t, "forcer")
	forcing := connect(t, svc, svc.CreateToken(t, forcer, everyPermissionBut("")...))
	raw := resultJSON(t, callTool(t, forcing, "device_update", map[string]any{"did": did(1), "now": true, "force": true}))
	var updated struct {
		Nudges []struct {
			DID   string `json:"did"`
			State string `json:"state"`
		} `json:"nudges"`
	}
	fleetdtest.Decode(t, raw, &updated)
	if len(updated.Nudges) != 1 || updated.Nudges[0].DID != did(1) || updated.Nudges[0].State != "acknowledged" {
		t.Errorf("device_update with force returned %s, want the acknowledged nudge of %s", raw, did(1))
	}
	if got := forces(); len(got) != 1 || !strings.HasPrefix(got[0], forcer+" on approvals/"+did(1)+"/") {
		t.Errorf("the audit log records the forces %v after device_update with force, want one by %s on the device's held changes", got, forcer)
	}
}

func TestFeatureAndEntitlementToolsDoWhatTheirCommandsDoForTheCaller(t *testing.T) {
	svc := fleetdtest.Start(t)
	createDeviceType(t, svc, "demo-a")
	createFeatureRelease(t, svc, "r1", "demo-a", "nav", "park")
	mustDo(t, svc, http.MethodPatch, "/api/v1/device-types/demo-a", map[string]any{"default_release": "r1"}, http.StatusOK)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "prod", "device_type": "demo-a", "selector": map[string]any{"env": "prod"}, "release": "r1",
	}, http.StatusCreated)
	enrollDevice(t, svc, did(1), "demo-a")
	agent := svc.CreateLocalUser(t, "agent")
	session := connect(t, svc, svc.CreateToken(t, agent, everyPermissionBut("")...))
	// added returns the features GET path shows as added, a fleet's or a
	// device's, as JSON.
	added := func(path string) string {
		t.Helper()
		var shown struct {
			Features json.RawMessage `json:"features"`
		}
		fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, path, nil, http.StatusOK), &shown)
		return string(shown.Features)
	}
	fleet, device := "/api/v1/fleets/prod", "/api/v1/devices/"+did(1)

	t.Run("feature_add and feature_remove are one tool each, for a fleet or a device", func(t *testing.T) {
		listed := toolsOf(t, session)
		for _, name := range []string{"feature_add", "feature_remove"} {
			tool, ok := listed[name]
			if !ok {
				t.Fatalf("tools/list offers no tool %s", name)
			}
			for _, arg := range []string{"feature", "fleet", "device"} {
				if tool.InputSchema.Properties[arg]["type"] != "string" {
					t.Errorf("%s: the argument %s is %v, want a string", name, arg, tool.InputSchema.Properties[arg])
				}
			}
		}
		if _, err := mcpserver.NewHandler(mcpserver.Config{}); err != nil {
			t.Errorf("the registry's check of the package's own tools: %v", err)
		}

		got := resultJSON(t, callTool(t, session, "feature_add", map[string]any{"feature": "nav", "fleet": "prod", "prestage": true}))
		if !jsonEqual(t, got, []byte(`{"feature":"nav","prestage":true}`)) {
			t.Errorf("feature_add to a fleet returns %s, want the add as stored", got)
		}
		if got := added(fleet); !jsonEqual(t, []byte(got), []byte(`[{"feature":"nav","prestage":true}]`)) {
			t.Errorf("after feature_add the fleet shows the features %s, want nav, pre-staged", got)
		}
		got = resultJSON(t, callTool(t, session, "feature_add", map[string]any{"feature": "park", "device": did(1)}))
		if !jsonEqual(t, got, []byte(`{"feature":"park","prestage":false}`)) {
			t.Errorf("feature_add to a device returns %s, want the add as stored", got)
		}
		if got := added(device); !jsonEqual(t, []byte(got), []byte(`[{"feature":"park","prestage":false}]`)) {
			t.Errorf("after feature_add the device shows the features %s, want park", got)
		}
		if entries := entriesOn(t, svc, "fleets/prod/features/nav"); len(entries) != 1 || entries[0].Action != "feature.add" || entries[0].User != agent {
			t.Errorf("the audit log holds %+v on the fleet's feature, want one feature.add by the agent", entries)
		}

		// Neither or both of fleet and device: nothing is sent.
		before := fleetState(t, svc)
		for _, tool := range []string{"feature_add", "feature_remove"} {
			for name, arguments := range map[string]map[string]any{
				"neither": {"feature": "park"},
				"both":    {"feature": "park", "fleet": "prod", "device": did(1)},
			} {
				e := toolError(t, callTool(t, session, tool, arguments))
				if e.Error.Code != http.StatusBadRequest || e.Error.ErrorType != "invalid-request" ||
					!strings.Contains(e.Error.Message, "fleet") || !strings.Contains(e.Error.Message, "device") {
					t.Errorf("%s with %s of fleet and device: error %+v, want 400 invalid-request naming fleet and device", tool, name, e.Error)
				}
			}
		}
		if after := fleetState(t, svc); after != before {
			t.Errorf("the refused calls changed the fleet service:\n%s\nwas\n%s", after, before)
		}

		got = resultJSON(t, callTool(t, session, "feature_remove", map[string]any{"feature": "nav", "fleet": "prod"}))
		if !jsonEqual(t, got, []byte(`{"feature":"nav"}`)) {
			t.Errorf("feature_remove from a fleet returns %s, want the feature", got)
		}
		resultJSON(t, callTool(t, session, "feature_remove", map[string]any{"feature": "park", "device": did(1)}))
		if f, d := added(fleet), added(device); f != "[]" || d != "[]" {
			t.Errorf("after feature_remove the fleet shows the features %s and the device %s, want none", f, d)
		}
	})

	t.Run("the entitlement tools grant as the caller, list and revoke", func(t *testing.T) {
		listed := toolsOf(t, session)
		for _, name := range []string{"entitlement_grant", "entitlement_revoke", "entitlement_list"} {
			if _, ok := listed[name]; !ok {
				t.Fatalf("tools/list offers no tool %s", name)
			}
		}
		var granted struct {
			DID       string  `json:"did"`
			Feature   string  `json:"feature"`
			Until     *string `json:"until"`
			GrantedBy string  `json:"granted_by"`
		}
		got := resultJSON(t, callTool(t, session, "entitlement_grant", map[string]any{"did": did(1), "feature": "nav", "until": "2030-01-31"}))
		fleetdtest.Decode(t, got, &granted)
		if granted.DID != did(1) || granted.Feature != "nav" || granted.Until == nil || *granted.Until != "2030-01-31T23:59:59Z" || granted.GrantedBy != agent {
			t.Errorf("entitlement_grant returns %s, want the entitlement of the device for nav until the end of 2030-01-31, granted by the agent %s", got, agent)
		}
		entries := entriesOn(t, svc, "devices/"+did(1)+"/entitlements/nav")
		if len(entries) != 1 || entries[0].Action != "entitlement.grant" || entries[0].User != agent || entries[0].Credential.Kind != "pat" {
			t.Errorf("the audit log holds %+v on the entitlement, want one entitlement.grant by the agent's token", entries)
		}
		list := resultJSON(t, callTool(t, session, "entitlement_list", map[string]any{"did": did(1)}))
		if want := mustDo(t, svc, http.MethodGet, "/api/v1/entitlements?did="+did(1), nil, http.StatusOK); !jsonEqual(t, list, want) || !bytes.Contains(list, []byte(`"granted_by":"`+agent+`"`)) {
			t.Errorf("entitlement_list returns %s, want what GET /api/v1/entitlements answers, %s, with the grant of the agent", list, want)
		}
		// A grant without until, or with null, has no end.
		got = resultJSON(t, callTool(t, session, "entitlement_grant", map[string]any{"did": did(1), "feature": "nav", "until": nil}))
		fleetdtest.Decode(t, got, &granted)
		if !bytes.Contains(got, []byte(`"until":null`)) {
			t.Errorf("entitlement_grant with the until null returns %s, want no until", got)
		}

		got = resultJSON(t, callTool(t, session, "entitlement_revoke", map[string]any{"did": did(1), "feature": "nav"}))
		if !jsonEqual(t, got, []byte(`{"did":"`+did(1)+`","feature":"nav"}`)) {
			t.Errorf("entitlement_revoke returns %s, want the device and the feature", got)
		}
		list = resultJSON(t, callTool(t, session, "entitlement_list", map[string]any{}))
		if !jsonEqual(t, list, []byte(`{"entitlements":[]}`)) {
			t.Errorf("after entitlement_revoke entitlement_list returns %s, want no entitlement", list)
		}
		e := toolError(t, callTool(t, session, "entitlement_revoke", map[string]any{"did": did(1), "feature": "nav"}))
		if e.Error.Code != http.StatusNotFound || e.Error.ErrorType != "unknown-entitlement" {
			t.Errorf("entitlement_revoke of no entitlement: error %+v, want 404 unknown-entitlement", e.Error)
		}
	})
}

// metricsTools is what the tests of the metrics tools work on: the fleet
// service with the fleet prod and the device did(1) in it, and the session of
// agent, who holds every permission.
type metricsTools struct {
	svc           *fleetdtest.Service
	session       *mcp.ClientSession
	agent         string
	fleet, device string
}

// shown returns the JSON of key in what GET path answers.
func (m metricsTools) shown(t *testing.T, path, key string) string {
	t.Helper()
	var object map[string]json.RawMessage
	fleetdtest.Decode(t, mustDo(t, m.svc, http.MethodGet, path, nil, http.StatusOK), &object)
	return string(object[key])
}

// returnedKey returns the JSON of key in raw, a tool's result.
func returnedKey(t *testing.T, raw []byte, key string) string {
	t.Helper()
	var object map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &object)
	return string(object[key])
}

func TestMetricsToolsSetAndClearTheSettingOfAFleetOrADeviceForTheCaller(t *testing.T) {
	svc := fleetdtest.Start(t)
	createDeviceType(t, svc, "demo-a")
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "prod", "device_type": "demo-a", "selector": map[string]any{"env": "prod"},
	}, http.StatusCreated)
	enrollDevice(t, svc, did(1), "demo-a")
	agent := svc.CreateLocalUser(t, "agent")
	m := metricsTools{
		svc: svc, session: connect(t, svc, svc.CreateToken(t, agent, everyPermissionBut("")...)), agent: agent,
		fleet: "/api/v1/fleets/prod", device: "/api/v1/devices/" + did(1),
	}

	t.Run("the tool list offers metrics_set with enabled required and interval_seconds from 1 to 10 and metrics_clear of a did", m.offersBothTools)
	t.Run("metrics_set sets the metrics of a fleet and of a device as the caller", m.setsFleetAndDevice)
	t.Run("metrics_clear takes back the setting of a device and answers the same when there is none", m.clearsTheDevicesSetting)
	t.Run("a call without the permission of its endpoint is refused as forbidden and changes nothing", m.refusesCallsWithoutThePermission)
	t.Run("metrics_set without exactly one of fleet and device or a boolean enabled or with an interval out of range is refused and sends nothing", m.refusesArgumentsAndSendsNothing)
}

// offersBothTools checks the schemas of metrics_set and metrics_clear as
// tools/list offers them.
func (m metricsTools) offersBothTools(t *testing.T) {
	listed := toolsOf(t, m.session)
	set, ok := listed["metrics_set"]
	if !ok {
		t.Fatal("tools/list offers no tool metrics_set")
	}
	props := set.InputSchema.Properties
	if got := slices.Sorted(maps.Keys(props)); !slices.Equal(got, []string{"device", "enabled", "fleet", "interval_seconds", "wait_seconds"}) {
		t.Errorf("metrics_set takes %v, want device, enabled, fleet, interval_seconds and wait_seconds", got)
	}
	if props["fleet"]["type"] != "string" || props["device"]["type"] != "string" || props["enabled"]["type"] != "boolean" {
		t.Errorf("metrics_set: fleet, device and enabled are %v, %v and %v; want two strings and a boolean",
			props["fleet"]["type"], props["device"]["type"], props["enabled"]["type"])
	}
	if p := props["interval_seconds"]; p["type"] != "integer" || p["minimum"] != float64(1) || p["maximum"] != float64(10) {
		t.Errorf("metrics_set: interval_seconds is %v, want an integer from 1 to 10", p)
	}
	if got := slices.Sorted(slices.Values(set.InputSchema.Required)); !slices.Equal(got, []string{"enabled"}) {
		t.Errorf("metrics_set requires %v, want enabled alone", got)
	}
	clear, ok := listed["metrics_clear"]
	if !ok {
		t.Fatal("tools/list offers no tool metrics_clear")
	}
	if got := slices.Sorted(maps.Keys(clear.InputSchema.Properties)); !slices.Equal(got, []string{"did", "wait_seconds"}) {
		t.Errorf("metrics_clear takes %v, want did and wait_seconds and no confirm", got)
	}
	if got := clear.InputSchema.Required; !slices.Equal(got, []string{"did"}) {
		t.Errorf("metrics_clear requires %v, want did", got)
	}
	if _, err := mcpserver.NewHandler(mcpserver.Config{}); err != nil {
		t.Errorf("the registry's check of the package's own tools: %v", err)
	}
}

// setsFleetAndDevice sets the metrics of the fleet and of the device with
// metrics_set, and checks what it returns, what GET shows and the audit log.
func (m metricsTools) setsFleetAndDevice(t *testing.T) {
	got := resultJSON(t, callTool(t, m.session, "metrics_set", map[string]any{"fleet": "prod", "enabled": true, "interval_seconds": 5}))
	want := `{"enabled":true,"interval_seconds":5}`
	if s := returnedKey(t, got, "metrics"); !jsonEqual(t, []byte(s), []byte(want)) || returnedKey(t, got, "name") != `"prod"` {
		t.Errorf("metrics_set of a fleet returns %s, want the fleet prod with the metrics %s", got, want)
	}
	if s := m.shown(t, m.fleet, "metrics"); !jsonEqual(t, []byte(s), []byte(want)) {
		t.Errorf("after metrics_set the fleet shows the metrics %s, want %s", s, want)
	}
	if entries := entriesOn(t, m.svc, "fleets/prod"); len(entries) == 0 || entries[0].Action != "fleet.metrics-set" || entries[0].User != m.agent {
		t.Errorf("the audit log holds %+v on the fleet, want a fleet.metrics-set by the agent last", entries)
	}

	got = resultJSON(t, callTool(t, m.session, "metrics_set", map[string]any{"device": did(1), "enabled": false}))
	want = `{"enabled":false,"interval_seconds":10}`
	if s := returnedKey(t, got, "metrics_override"); !jsonEqual(t, []byte(s), []byte(want)) || returnedKey(t, got, "did") != `"`+did(1)+`"` {
		t.Errorf("metrics_set of a device returns %s, want the device with the metrics_override %s", got, want)
	}
	if s := m.shown(t, m.device, "metrics_override"); !jsonEqual(t, []byte(s), []byte(want)) {
		t.Errorf("after metrics_set the device shows the metrics_override %s, want %s", s, want)
	}
}

// clearsTheDevicesSetting takes back the device's setting with
// metrics_clear twice, and checks that both calls return the same.
func (m metricsTools) clearsTheDevicesSetting(t *testing.T) {
	resultJSON(t, callTool(t, m.session, "metrics_set", map[string]any{"device": did(1), "enabled": true, "interval_seconds": 3}))
	first := resultJSON(t, callTool(t, m.session, "metrics_clear", map[string]any{"did": did(1)}))
	if s := returnedKey(t, first, "metrics_override"); s != "null" || returnedKey(t, first, "did") != `"`+did(1)+`"` {
		t.Errorf("metrics_clear returns %s, want the device with the metrics_override null", first)
	}
	if s := m.shown(t, m.device, "metrics_override"); s != "null" {
		t.Errorf("after metrics_clear the device shows the metrics_override %s, want null", s)
	}
	second := resultJSON(t, callTool(t, m.session, "metrics_clear", map[string]any{"did": did(1)}))
	if g, w := normalised(t, second), normalised(t, first); g != w {
		t.Errorf("a second metrics_clear returns\n%s\nwant what the first returned\n%s", g, w)
	}
}

// refusesCallsWithoutThePermission calls each metrics tool as a user who
// lacks the permission of its endpoint.
func (m metricsTools) refusesCallsWithoutThePermission(t *testing.T) {
	for i, tt := range []struct {
		tool      string
		arguments map[string]any
		lacking   string
	}{
		{"metrics_set", map[string]any{"fleet": "prod", "enabled": false}, "fleets:write"},
		{"metrics_set", map[string]any{"device": did(1), "enabled": true}, "devices:write"},
		{"metrics_clear", map[string]any{"did": did(1)}, "devices:write"},
	} {
		token := m.svc.CreateToken(t, m.svc.CreateLocalUser(t, fmt.Sprintf("lacking%d", i)), everyPermissionBut(tt.lacking)...)
		before := fleetState(t, m.svc)
		e := toolError(t, callTool(t, connect(t, m.svc, token), tt.tool, tt.arguments))
		if e.Error.Code != http.StatusForbidden || e.Error.ErrorType != "forbidden" {
			t.Errorf("%s %v without %s: error %+v, want 403 forbidden", tt.tool, tt.arguments, tt.lacking, e.Error)
		}
		if after := fleetState(t, m.svc); after != before {
			t.Errorf("%s without %s changed the fleet service:\n%s\nwas\n%s", tt.tool, tt.lacking, after, before)
		}
	}
}

// refusesArgumentsAndSendsNothing calls metrics_set with arguments its
// schema refuses. Each refusal is the MCP server's own, worded as its check
// of the arguments words it and not as the REST API would, which shows that
// no request was sent.
func (m metricsTools) refusesArgumentsAndSendsNothing(t *testing.T) {
	const exactlyOne = `metrics_set needs exactly one of the arguments "fleet" and "device"; nothing was sent`
	const interval = `argument "interval_seconds" must be an integer from 1 to 10`
	for _, tt := range []struct {
		name      string
		arguments map[string]any
		named     []string
		message   string
	}{
		{"both fleet and device", map[string]any{"fleet": "prod", "device": did(1), "enabled": true}, []string{"fleet", "device"}, exactlyOne},
		{"neither fleet nor device", map[string]any{"enabled": true}, []string{"fleet", "device"}, exactlyOne},
		{"no enabled", map[string]any{"fleet": "prod"}, []string{"enabled"}, `missing required argument "enabled"`},
		{"an enabled that is no boolean", map[string]any{"fleet": "prod", "enabled": "yes"}, []string{"enabled"}, `argument "enabled" must be true or false`},
		{"the interval 0", map[string]any{"fleet": "prod", "enabled": true, "interval_seconds": 0}, []string{"interval_seconds"}, interval},
		{"the interval 11", map[string]any{"fleet": "prod", "enabled": true, "interval_seconds": 11}, []string{"interval_seconds"}, interval},
		{"the interval 2.5", map[string]any{"fleet": "prod", "enabled": true, "interval_seconds": 2.5}, []string{"interval_seconds"}, interval},
		{"an interval that is a string", map[string]any{"device": did(1), "enabled": true, "interval_seconds": "5"}, []string{"interval_seconds"}, interval},
	} {
		before := m.shown(t, m.fleet, "change") + m.shown(t, m.device, "change") + fleetState(t, m.svc)
		e := toolError(t, callTool(t, m.session, "metrics_set", tt.arguments))
		if e.Error.Code != http.StatusBadRequest || e.Error.ErrorType != "invalid-request" {
			t.Errorf("%s: error %+v, want 400 invalid-request", tt.name, e.Error)
		}
		for _, arg := range tt.named {
			if !strings.Contains(e.Error.Message, arg) {
				t.Errorf("%s: message %q does not name %s", tt.name, e.Error.Message, arg)
			}
		}
		if e.Error.Message != tt.message {
			t.Errorf("%s: message %q, want the MCP server's own refusal %q, sent to no endpoint", tt.name, e.Error.Message, tt.message)
		}
		if after := m.shown(t, m.fleet, "change") + m.shown(t, m.device, "change") + fleetState(t, m.svc); after != before {
			t.Errorf("%s changed the fleet service:\n%s\nwas\n%s", tt.name, after, before)
		}
	}
}
