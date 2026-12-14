package mcpserver_test

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rhadp/fleetctl/internal/cli"
	"github.com/rhadp/fleetctl/internal/enrollment"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/mcpserver"
	"github.com/spf13/cobra"
)

// toolJSON is a tool as tools/list sends it to a client.
type toolJSON struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema struct {
		Type                 string                    `json:"type"`
		AdditionalProperties *bool                     `json:"additionalProperties"`
		Properties           map[string]map[string]any `json:"properties"`
		Required             []string                  `json:"required"`
	} `json:"inputSchema"`
	Annotations *struct {
		ReadOnlyHint    bool  `json:"readOnlyHint"`
		DestructiveHint *bool `json:"destructiveHint"`
	} `json:"annotations"`
}

// toolsOf returns every tool tools/list offers over session, as a client
// sees it, by name, and fails the test when a name comes twice.
func toolsOf(t *testing.T, session *mcp.ClientSession) map[string]toolJSON {
	t.Helper()
	tools := map[string]toolJSON{}
	for _, tool := range listTools(t, session) {
		raw, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("marshal tool %s: %v", tool.Name, err)
		}
		var tj toolJSON
		fleetdtest.Decode(t, raw, &tj)
		if _, twice := tools[tj.Name]; twice {
			t.Errorf("tools/list offers %s twice", tj.Name)
		}
		tools[tj.Name] = tj
	}
	return tools
}

// registeredTools returns every tool the MCP server of a started fleet
// service offers, as tools/list sends it to a client, by name.
func registeredTools(t *testing.T) map[string]toolJSON {
	t.Helper()
	svc := fleetdtest.Start(t)
	tools := toolsOf(t, connect(t, svc, svc.AdminToken))
	if len(tools) == 0 {
		t.Fatal("the MCP server offers no tools")
	}
	return tools
}

func TestEveryToolSchemaIsAClosedObjectOfTypedDescribedArguments(t *testing.T) {
	for name, tool := range registeredTools(t) {
		t.Run(name, func(t *testing.T) {
			s := tool.InputSchema
			if s.Type != "object" {
				t.Errorf("inputSchema.type = %q, want object", s.Type)
			}
			if s.AdditionalProperties == nil || *s.AdditionalProperties {
				t.Errorf("inputSchema.additionalProperties = %v, want false", s.AdditionalProperties)
			}
			for arg, prop := range s.Properties {
				if prop["type"] == nil {
					t.Errorf("argument %s has no type", arg)
				}
				if d, _ := prop["description"].(string); d == "" {
					t.Errorf("argument %s has no description", arg)
				}
			}
			for _, arg := range s.Required {
				if _, ok := s.Properties[arg]; !ok {
					t.Errorf("required argument %s is not a property", arg)
				}
			}
		})
	}
}

func TestToolsRequireTheirArguments(t *testing.T) {
	tools := registeredTools(t)
	tests := []struct {
		tool string
		want []string
	}{
		{"device_show", []string{"did"}},
		{"device_type_show", []string{"name"}},
		{"release_show", []string{"name"}},
		{"fleet_show", []string{"name"}},
		{"device_list", nil},
		{"ca_show", nil},
		{"status", nil},
		{"device_type_create", []string{"architecture", "name", "os_image_repository"}},
		{"device_type_set", []string{"default_release", "name"}},
		{"release_create", []string{"apps", "device_type", "name", "os_image_digest"}},
		{"fleet_create", []string{"device_type", "name"}},
		{"device_label", []string{"did", "labels"}},
		{"enrollment_deny", []string{"did", "reason"}},
		{"approval_list", nil},
		{"approval_approve", []string{"change", "did"}},
		{"approval_deny", []string{"change", "did"}},
		{"enrollment_token_create", nil},
		{"enrollment_token_revoke", []string{"id"}},
		{"device_override_clear", []string{"did"}},
		{"device_update", []string{"did", "now"}},
		{"fleet_update", []string{"name", "now"}},
		{"device_type_delete", []string{"confirm", "name"}},
		{"release_delete", []string{"confirm", "name"}},
		{"fleet_delete", []string{"confirm", "name"}},
		{"device_delete", []string{"confirm", "did"}},
		{"feature_add", []string{"feature"}},
		{"feature_remove", []string{"feature"}},
		{"entitlement_grant", []string{"did", "feature"}},
		{"entitlement_revoke", []string{"did", "feature"}},
		{"entitlement_list", nil},
		{"metrics_set", []string{"enabled"}},
		{"metrics_clear", []string{"did"}},
	}
	inTable := map[string]bool{}
	for _, tt := range tests {
		inTable[tt.tool] = true
		t.Run(tt.tool, func(t *testing.T) {
			tool, ok := tools[tt.tool]
			if !ok {
				t.Fatalf("no tool %s", tt.tool)
			}
			got := append([]string(nil), tool.InputSchema.Required...)
			sort.Strings(got)
			if len(got) == 0 {
				got = nil
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("required = %v, want %v", got, tt.want)
			}
			if slices.Contains(tt.want, "confirm") {
				if prop := tool.InputSchema.Properties["confirm"]; prop == nil || prop["type"] != "boolean" {
					t.Errorf("confirm = %v, want a boolean argument", prop)
				}
			}
		})
	}

	// Every tool that deletes an object is a row above, which requires
	// confirm, and there are four of them.
	deletes := 0
	for name := range tools {
		if strings.HasSuffix(name, "_delete") {
			deletes++
			if !inTable[name] {
				t.Errorf("tool %s deletes an object and is not in the table, which requires confirm of each", name)
			}
		}
	}
	if deletes != 4 {
		t.Errorf("%d tools delete an object, want 4", deletes)
	}
}

func TestEveryToolSaysByItsAnnotationsAndDescriptionWhatItsActionDoes(t *testing.T) {
	commands := commandsByTool()
	for name, tool := range registeredTools(t) {
		t.Run(name, func(t *testing.T) {
			of, ok := commands[name]
			if !ok {
				t.Fatalf("no fleetctl command for tool %s", name)
			}
			method := of[0].Route.Method
			a := tool.Annotations
			if a == nil {
				t.Fatal("tool has no annotations")
			}
			desc := strings.ToLower(tool.Description)
			switch method {
			case http.MethodGet:
				if !a.ReadOnlyHint {
					t.Errorf("GET: readOnlyHint false, want true")
				}
			case http.MethodDelete:
				if a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
					t.Errorf("DELETE: readOnlyHint %v, destructiveHint %v; want false, true", a.ReadOnlyHint, a.DestructiveHint)
				}
				if !strings.Contains(desc, "delete") {
					t.Errorf("DELETE: description %q does not say it deletes", tool.Description)
				}
			case http.MethodPost, http.MethodPut, http.MethodPatch:
				if a.ReadOnlyHint {
					t.Errorf("%s: readOnlyHint true, want false", method)
				}
				if !strings.Contains(desc, "change") {
					t.Errorf("%s: description %q does not say it changes", method, tool.Description)
				}
			default:
				t.Errorf("unexpected method %s", method)
			}
		})
	}
}

// apikitCommands are the commands of fleetctl's root that apikit or cobra
// add; their actions are apikit's own, and no tool stands for them.
var apikitCommands = map[string]bool{
	"login": true, "user": true, "keys": true, "tokens": true, "admin": true,
	"version": true, "help": true, "completion": true,
}

// fleetctlCommand is a command this repository adds to fleetctl: its words
// below the root, the name of the tool it is offered as, and the REST
// method and path its annotations name, with the path of its other endpoint
// when it names two.
type fleetctlCommand struct {
	Words string
	Tool  string
	Route mcpserver.Route
}

// fleetctlCommands returns every command this repository adds to fleetctl.
// A command's tool is the one its annotation tool names, and without that
// annotation the words of the command's path below the root joined with
// underscores, a hyphen becoming an underscore.
func fleetctlCommands() []fleetctlCommand {
	var commands []fleetctlCommand
	var walk func(cmd *cobra.Command, words []string)
	walk = func(cmd *cobra.Command, words []string) {
		if !cmd.HasSubCommands() {
			tool := cmd.Annotations["tool"]
			if tool == "" {
				tool = strings.ReplaceAll(strings.Join(words, "_"), "-", "_")
			}
			commands = append(commands, fleetctlCommand{
				Words: strings.Join(words, " "),
				Tool:  tool,
				Route: mcpserver.Route{
					Method: cmd.Annotations["method"],
					Path:   cmd.Annotations["path"],
					OrPath: cmd.Annotations["or_path"],
				},
			})
			return
		}
		for _, sub := range cmd.Commands() {
			walk(sub, append(append([]string(nil), words...), sub.Name()))
		}
	}
	for _, cmd := range cli.NewRoot().Commands() {
		if !apikitCommands[cmd.Name()] {
			walk(cmd, []string{cmd.Name()})
		}
	}
	return commands
}

// commandsByTool returns the commands of fleetctlCommands by the tool they
// are offered as.
func commandsByTool() map[string][]fleetctlCommand {
	byTool := map[string][]fleetctlCommand{}
	for _, c := range fleetctlCommands() {
		byTool[c.Tool] = append(byTool[c.Tool], c)
	}
	return byTool
}

func TestEveryFleetctlCommandHasExactlyOneToolAndNoToolIsWithoutOne(t *testing.T) {
	commands := fleetctlCommands()
	if len(commands) == 0 {
		t.Fatal("fleetctl has no commands of its own")
	}
	byTool := commandsByTool()
	tools := registeredTools(t)
	routes := mcpserver.Routes()

	for _, c := range commands {
		if _, ok := tools[c.Tool]; !ok {
			t.Errorf("the fleetctl command %q has no tool %s", c.Words, c.Tool)
		}
	}
	for name := range tools {
		if _, ok := byTool[name]; !ok {
			t.Errorf("tool %s has no fleetctl command", name)
		}
	}
	for name, of := range byTool {
		route, ok := routes[name]
		if !ok {
			continue
		}
		// A tool of one command sends what the command sends; a tool of
		// several sends, by its arguments, each one's request, and each
		// of its endpoints is a command's.
		if len(of) == 1 {
			if route != of[0].Route {
				t.Errorf("tool %s sends %s %s (or %q), its command %s %s (or %q)", name, route.Method, route.Path, route.OrPath, of[0].Route.Method, of[0].Route.Path, of[0].Route.OrPath)
			}
			continue
		}
		sent := map[string]bool{}
		for _, c := range of {
			if c.Route.Method != route.Method || c.Route.OrPath != "" || (c.Route.Path != route.Path && c.Route.Path != route.OrPath) {
				t.Errorf("the command %q of tool %s sends %s %s (or %q), want %s %s or %s", c.Words, name, c.Route.Method, c.Route.Path, c.Route.OrPath, route.Method, route.Path, route.OrPath)
			}
			sent[c.Route.Path] = true
		}
		if !sent[route.Path] || (route.OrPath != "" && !sent[route.OrPath]) {
			t.Errorf("tool %s sends %s %s (or %q), and its commands %+v do not send each", name, route.Method, route.Path, route.OrPath, of)
		}
	}
	// A command over two endpoints is one tool over the same two, and so
	// are the commands of a setting of a fleet or a device, which differ in
	// the setting they send.
	for _, name := range []string{"feature_add", "feature_remove"} {
		if route := routes[name]; route.Path == "" || route.OrPath == "" || len(byTool[name]) != 1 || route != byTool[name][0].Route {
			t.Errorf("tool %s sends %s %s (or %q), want the two endpoints of its command, %+v", name, route.Method, route.Path, route.OrPath, byTool[name])
		}
	}
	if route := routes["metrics_set"]; route.Path == "" || route.OrPath == "" {
		t.Errorf("tool metrics_set sends %s %s (or %q), want the fleet's and the device's metrics", route.Method, route.Path, route.OrPath)
	}
	toolOf := map[string]string{}
	for _, c := range commands {
		toolOf[c.Words] = c.Tool
	}
	for words, want := range map[string]string{
		"fleet metrics enable":   "metrics_set",
		"fleet metrics disable":  "metrics_set",
		"device metrics enable":  "metrics_set",
		"device metrics disable": "metrics_set",
		"device metrics clear":   "metrics_clear",
		"feature add":            "feature_add",
		"device override clear":  "device_override_clear",
	} {
		if got := toolOf[words]; got != want {
			t.Errorf("the command %q is offered as the tool %q, want %s", words, got, want)
		}
	}
}

// restRequest is a request to the REST API: its method, its path with the
// query, and its body, nil for none.
type restRequest struct {
	method string
	path   string
	body   any
}

// variesByCall are the keys whose values differ from one request to the
// next for the same action: ids, times, a new enrollment token's plaintext
// and the change numbers that each change takes.
var variesByCall = map[string]bool{
	"id": true, "token": true, "created_at": true, "expires_at": true, "requested_at": true,
	"decided_at": true, "granted_at": true, "time": true, "request_id": true, "change": true,
}

// normalised returns the JSON raw with every value that differs by call
// replaced by a placeholder, and every string that is one of names replaced
// by one placeholder, so that the answers of two requests that act on
// different objects of the same kind compare equal.
func normalised(t *testing.T, raw []byte, names ...string) string {
	t.Helper()
	var v any
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	fleetdtest.Decode(t, raw, &v)
	var walk func(v any) any
	walk = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			for k, inner := range v {
				if variesByCall[k] {
					v[k] = "<varies>"
				} else {
					v[k] = walk(inner)
				}
			}
			return v
		case []any:
			for i, inner := range v {
				v[i] = walk(inner)
			}
			return v
		case string:
			for _, name := range names {
				if name != "" && v == name {
					return "<name>"
				}
			}
			return v
		default:
			return v
		}
	}
	out, err := json.Marshal(walk(v))
	if err != nil {
		t.Fatalf("marshal %s: %v", raw, err)
	}
	return string(out)
}

// The changes the devices 1 and 2 of the parity table hold back.
const (
	parityWebChange = "app-web-0123456789ab"
	parityOSChange  = "os-aaaaaaaaaaaa"
)

// parityFleet is the fleet service the parity table runs on, seeded once,
// and the personal access token of an agent that holds every permission.
type parityFleet struct {
	svc   *fleetdtest.Service
	token string
	// noDevicesToken is the token of an agent that holds every permission
	// but devices:read.
	noDevicesToken string
	// tokens are the ids of two unused enrollment tokens.
	tokens [2]string
}

// seedParityFleet starts the fleet service and seeds it: the device type
// demo-a, its releases r1 and r2, the fleet prod, the release r-feat with the
// features nav and park and the fleet feat that runs it, the devices 1, labelled
// env=prod and so a member of prod, and 2, two unused enrollment tokens, and enrollment requests in every state:
// Approved for devices 1 and 2, Pending for 3 to 6, and Rejected for 7 and
// 8. Devices 1 and 2 each hold back the changes parityWebChange and
// parityOSChange; the fleet service has no broker, so the held changes are
// given to its store as a report's would be.
func seedParityFleet(t *testing.T) parityFleet {
	t.Helper()
	svc := fleetdtest.Start(t)
	createDeviceType(t, svc, "demo-a")
	createRelease(t, svc, "r1", "demo-a")
	createRelease(t, svc, "r2", "demo-a")
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "prod", "device_type": "demo-a", "selector": map[string]any{"env": "prod"},
	}, http.StatusCreated)
	createFeatureRelease(t, svc, "r-feat", "demo-a", "nav", "park")
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "feat", "device_type": "demo-a", "selector": map[string]any{"env": "feat"}, "release": "r-feat",
	}, http.StatusCreated)
	enrollDevice(t, svc, did(1), "demo-a")
	enrollDevice(t, svc, did(2), "demo-a")
	mustDo(t, svc, http.MethodPatch, "/api/v1/devices/"+did(1)+"/labels", map[string]any{"env": "prod"}, http.StatusOK)
	for n := 3; n <= 8; n++ {
		svc.RequestEnrollment(t, did(n), "demo-a")
	}
	for n := 7; n <= 8; n++ {
		mustDo(t, svc, http.MethodPost, "/api/v1/enrollments/"+did(n)+"/deny", map[string]any{"reason": "unknown site"}, http.StatusOK)
	}
	for n := 1; n <= 2; n++ {
		if _, err := svc.Server.Approvals().Observe(t.Context(), did(n), []byte(holdingReport(did(n), parityWebChange, parityOSChange))); err != nil {
			t.Fatalf("keeping the held changes of device %d: %v", n, err)
		}
	}
	var issued struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodPost, "/api/v1/enrollment-tokens", map[string]any{"count": 2}, http.StatusCreated), &issued)
	if len(issued.Items) != 2 {
		t.Fatalf("issued %d enrollment tokens, want 2", len(issued.Items))
	}
	return parityFleet{
		svc:            svc,
		token:          svc.CreateToken(t, svc.CreateLocalUser(t, "agent"), everyPermissionBut("")...),
		noDevicesToken: svc.CreateToken(t, svc.CreateLocalUser(t, "agent-without-devices"), everyPermissionBut("devices:read")...),
		tokens:         [2]string{issued.Items[0].ID, issued.Items[1].ID},
	}
}

// parityRow is one row of the parity table: a call of a tool and the REST
// request it stands for, then a call the endpoint refuses and its REST
// request. A row whose tool creates, changes the state of or deletes an
// object acts on one object through the tool and on another of the same kind
// through REST; names are the two, which compare as one.
type parityRow struct {
	tool        string
	arguments   map[string]any
	rest        restRequest
	names       []string
	refused     map[string]any
	refusedREST restRequest
	// whileRefused, when set, makes the fleet service refuse the call for a
	// reason other than its arguments.
	whileRefused func(t *testing.T)
	// refusedToken, when set, is the credential the refused call is made
	// with, for an endpoint that refuses nothing but a credential without
	// its permission.
	refusedToken string
}

// parityRows are the rows of the parity table on the fleet f, one for each
// tool, in the order they run: the reads, the changes, then the deletes of
// what the changes created.
func parityRows(f parityFleet) []parityRow {
	get := func(path string) restRequest { return restRequest{http.MethodGet, "/api/v1" + path, nil} }
	post := func(path string, body any) restRequest { return restRequest{http.MethodPost, "/api/v1" + path, body} }
	patch := func(path string, body any) restRequest { return restRequest{http.MethodPatch, "/api/v1" + path, body} }
	put := func(path string, body any) restRequest { return restRequest{http.MethodPut, "/api/v1" + path, body} }
	del := func(path string) restRequest { return restRequest{http.MethodDelete, "/api/v1" + path, nil} }
	deviceType := func(name string) map[string]any {
		return map[string]any{"name": name, "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64"}
	}
	release := func(name string) map[string]any {
		return map[string]any{"name": name, "device_type": "demo-a", "os_image_digest": digest("a"), "apps": []any{}}
	}
	fleet := func(name string) map[string]any {
		return map[string]any{"name": name, "device_type": "demo-a", "selector": map[string]any{"fleet": name}}
	}

	return []parityRow{
		{tool: "ca_show", arguments: map[string]any{}, rest: get("/ca"),
			refused: map[string]any{}, refusedREST: get("/ca"),
			whileRefused: func(t *testing.T) {
				t.Setenv(enrollment.CACertFileEnv, filepath.Join(t.TempDir(), "missing.crt"))
			}},
		{tool: "status", arguments: map[string]any{}, rest: get("/status"),
			refused: map[string]any{}, refusedREST: get("/status"), refusedToken: f.noDevicesToken},
		{tool: "audit_list", arguments: map[string]any{"limit": json.RawMessage("1e1")}, rest: get("/audit?limit=10"),
			refused: map[string]any{"since": "yesterday"}, refusedREST: get("/audit?since=yesterday")},
		{tool: "device_type_list", arguments: map[string]any{"limit": 1}, rest: get("/device-types?limit=1"),
			refused: map[string]any{"cursor": "nope"}, refusedREST: get("/device-types?cursor=nope")},
		{tool: "device_type_show", arguments: map[string]any{"name": "demo-a"}, rest: get("/device-types/demo-a"),
			refused: map[string]any{"name": "nope"}, refusedREST: get("/device-types/nope")},
		{tool: "release_list", arguments: map[string]any{"type": "demo-a"}, rest: get("/releases?type=demo-a"),
			refused: map[string]any{"cursor": "nope"}, refusedREST: get("/releases?cursor=nope")},
		{tool: "release_show", arguments: map[string]any{"name": "r1"}, rest: get("/releases/r1"),
			refused: map[string]any{"name": "nope"}, refusedREST: get("/releases/nope")},
		{tool: "fleet_list", arguments: map[string]any{}, rest: get("/fleets"),
			refused: map[string]any{"cursor": "nope"}, refusedREST: get("/fleets?cursor=nope")},
		{tool: "fleet_show", arguments: map[string]any{"name": "prod"}, rest: get("/fleets/prod"),
			refused: map[string]any{"name": "nope"}, refusedREST: get("/fleets/nope")},
		{tool: "device_list", arguments: map[string]any{"type": "demo-a", "label": []string{"env=prod"}},
			rest:    get("/devices?type=demo-a&label=env%3Dprod"),
			refused: map[string]any{"label": []string{"nope"}}, refusedREST: get("/devices?label=nope")},
		{tool: "device_show", arguments: map[string]any{"did": did(1)}, rest: get("/devices/" + did(1)),
			refused: map[string]any{"did": did(99)}, refusedREST: get("/devices/" + did(99))},
		{tool: "enrollment_token_list", arguments: map[string]any{}, rest: get("/enrollment-tokens"),
			refused: map[string]any{"cursor": "nope"}, refusedREST: get("/enrollment-tokens?cursor=nope")},
		{tool: "enrollment_list", arguments: map[string]any{"state": "Pending"}, rest: get("/enrollments?state=Pending"),
			refused: map[string]any{"state": "Gone"}, refusedREST: get("/enrollments?state=Gone")},
		{tool: "approval_list", arguments: map[string]any{"did": did(1), "limit": 1}, rest: get("/approvals?did=" + did(1) + "&limit=1"),
			refused: map[string]any{"cursor": "nope"}, refusedREST: get("/approvals?cursor=nope")},
		{tool: "entitlement_list", arguments: map[string]any{"did": did(1), "limit": 1}, rest: get("/entitlements?did=" + did(1) + "&limit=1"),
			refused: map[string]any{"cursor": "nope"}, refusedREST: get("/entitlements?cursor=nope")},

		{tool: "device_type_create", arguments: deviceType("t-mcp"), rest: post("/device-types", deviceType("t-rest")),
			names:   []string{"t-mcp", "t-rest"},
			refused: deviceType("demo-a"), refusedREST: post("/device-types", deviceType("demo-a"))},
		{tool: "device_type_set", arguments: map[string]any{"name": "demo-a", "default_release": "r1"},
			rest:    patch("/device-types/demo-a", map[string]any{"default_release": "r1"}),
			refused: map[string]any{"name": "nope", "default_release": "r1"}, refusedREST: patch("/device-types/nope", map[string]any{"default_release": "r1"})},
		{tool: "release_create", arguments: release("r-mcp"), rest: post("/releases", release("r-rest")),
			names:   []string{"r-mcp", "r-rest"},
			refused: release("r1"), refusedREST: post("/releases", release("r1"))},
		{tool: "fleet_create", arguments: fleet("f-mcp"), rest: post("/fleets", fleet("f-rest")),
			names:   []string{"f-mcp", "f-rest"},
			refused: fleet("prod"), refusedREST: post("/fleets", fleet("prod"))},
		{tool: "fleet_set", arguments: map[string]any{"name": "prod", "update_mode": "safe"},
			rest:    patch("/fleets/prod", map[string]any{"update_mode": "safe"}),
			refused: map[string]any{"name": "nope", "update_mode": "safe"}, refusedREST: patch("/fleets/nope", map[string]any{"update_mode": "safe"})},
		{tool: "device_label", arguments: map[string]any{"did": did(1), "labels": map[string]any{"site": "berlin"}},
			rest:    patch("/devices/"+did(1)+"/labels", map[string]any{"site": "berlin"}),
			refused: map[string]any{"did": did(99), "labels": map[string]any{"site": "berlin"}}, refusedREST: patch("/devices/"+did(99)+"/labels", map[string]any{"site": "berlin"})},
		{tool: "device_override_set", arguments: map[string]any{"did": did(1), "release": "r2"},
			rest:    put("/devices/"+did(1)+"/override", map[string]any{"release": "r2"}),
			refused: map[string]any{"did": did(99), "release": "r2"}, refusedREST: put("/devices/"+did(99)+"/override", map[string]any{"release": "r2"})},
		{tool: "device_override_clear", arguments: map[string]any{"did": did(1)}, rest: del("/devices/" + did(1) + "/override"),
			refused: map[string]any{"did": did(99)}, refusedREST: del("/devices/" + did(99) + "/override")},
		// The fleet service of the table has no broker, so every nudge is
		// expired at once: the answers hold the devices, each Expired.
		{tool: "device_update", arguments: map[string]any{"did": did(1), "now": true, "ttl_seconds": 60, "wait_seconds": json.RawMessage("5.0")},
			rest:    post("/devices/"+did(1)+"/update", map[string]any{"ttl_seconds": 60, "wait_seconds": 5}),
			refused: map[string]any{"did": did(99), "now": true}, refusedREST: post("/devices/"+did(99)+"/update", map[string]any{})},
		{tool: "fleet_update", arguments: map[string]any{"name": "prod", "now": true},
			rest:    post("/fleets/prod/update", map[string]any{}),
			refused: map[string]any{"name": "nope", "now": true, "wait_seconds": 1}, refusedREST: post("/fleets/nope/update", map[string]any{"wait_seconds": 1})},
		{tool: "enrollment_token_create", arguments: map[string]any{"count": json.RawMessage("1.0"), "ttl": "1h"},
			rest:    post("/enrollment-tokens", map[string]any{"count": 1, "ttl": "1h"}),
			refused: map[string]any{"ttl": "soon"}, refusedREST: post("/enrollment-tokens", map[string]any{"ttl": "soon"})},
		{tool: "enrollment_token_revoke", arguments: map[string]any{"id": f.tokens[0]}, rest: del("/enrollment-tokens/" + f.tokens[1]),
			refused: map[string]any{"id": "nope"}, refusedREST: del("/enrollment-tokens/nope")},
		{tool: "enrollment_approve", arguments: map[string]any{"did": did(3)}, rest: post("/enrollments/"+did(4)+"/approve", map[string]any{}),
			names:   []string{did(3), did(4)},
			refused: map[string]any{"did": did(1)}, refusedREST: post("/enrollments/"+did(1)+"/approve", map[string]any{})},
		{tool: "enrollment_deny", arguments: map[string]any{"did": did(5), "reason": "unknown site"},
			rest:    post("/enrollments/"+did(6)+"/deny", map[string]any{"reason": "unknown site"}),
			names:   []string{did(5), did(6)},
			refused: map[string]any{"did": did(1), "reason": "unknown site"}, refusedREST: post("/enrollments/"+did(1)+"/deny", map[string]any{"reason": "unknown site"})},
		{tool: "enrollment_reopen", arguments: map[string]any{"did": did(7)}, rest: post("/enrollments/"+did(8)+"/reopen", nil),
			names:   []string{did(7), did(8)},
			refused: map[string]any{"did": did(1)}, refusedREST: post("/enrollments/"+did(1)+"/reopen", nil)},
		// Devices 1 and 2 hold the same two changes: the tool decides the
		// one of device 1, the REST request the one of device 2.
		{tool: "approval_approve", arguments: map[string]any{"did": did(1), "change": parityWebChange},
			rest:    post("/approvals/"+did(2)+"/"+parityWebChange+"/approve", nil),
			names:   []string{did(1), did(2)},
			refused: map[string]any{"did": did(1), "change": "app-web-ffffffffffff"}, refusedREST: post("/approvals/"+did(1)+"/app-web-ffffffffffff/approve", nil)},
		{tool: "approval_deny", arguments: map[string]any{"did": did(1), "change": parityOSChange},
			rest:    post("/approvals/"+did(2)+"/"+parityOSChange+"/deny", nil),
			names:   []string{did(1), did(2)},
			refused: map[string]any{"did": did(99), "change": parityOSChange}, refusedREST: post("/approvals/"+did(99)+"/"+parityOSChange+"/deny", nil)},
		// The tool adds one feature of the fleet's release and removes it
		// again, the REST requests the other.
		{tool: "feature_add", arguments: map[string]any{"feature": "nav", "fleet": "feat", "prestage": true},
			rest:    put("/fleets/feat/features/park", map[string]any{"prestage": true}),
			names:   []string{"nav", "park"},
			refused: map[string]any{"feature": "nope", "fleet": "feat"}, refusedREST: put("/fleets/feat/features/nope", map[string]any{})},
		{tool: "feature_remove", arguments: map[string]any{"feature": "nav", "fleet": "feat"}, rest: del("/fleets/feat/features/park"),
			names:   []string{"nav", "park"},
			refused: map[string]any{"feature": "nav", "fleet": "nope"}, refusedREST: del("/fleets/nope/features/nav")},
		// The tool entitles device 1 and takes that back, the REST requests
		// device 2.
		{tool: "entitlement_grant", arguments: map[string]any{"did": did(1), "feature": "nav", "until": "2030-01-31"},
			rest:    put("/devices/"+did(2)+"/entitlements/nav", map[string]any{"until": "2030-01-31"}),
			names:   []string{did(1), did(2)},
			refused: map[string]any{"did": did(1), "feature": "nav", "until": "soon"}, refusedREST: put("/devices/"+did(1)+"/entitlements/nav", map[string]any{"until": "soon"})},
		{tool: "entitlement_revoke", arguments: map[string]any{"did": did(1), "feature": "nav"}, rest: del("/devices/" + did(2) + "/entitlements/nav"),
			names:   []string{did(1), did(2)},
			refused: map[string]any{"did": did(1), "feature": "nope"}, refusedREST: del("/devices/" + did(1) + "/entitlements/nope")},
		// The tool and the REST request give the fleet, and then the device,
		// the same setting; and clearing a device's setting twice answers
		// the same.
		{tool: "metrics_set", arguments: map[string]any{"fleet": "prod", "enabled": true, "interval_seconds": json.RawMessage("5.0")},
			rest:    put("/fleets/prod/metrics", map[string]any{"enabled": true, "interval_seconds": 5}),
			refused: map[string]any{"fleet": "nope", "enabled": true}, refusedREST: put("/fleets/nope/metrics", map[string]any{"enabled": true})},
		{tool: "metrics_clear", arguments: map[string]any{"did": did(1)}, rest: del("/devices/" + did(1) + "/metrics"),
			refused: map[string]any{"did": did(99)}, refusedREST: del("/devices/" + did(99) + "/metrics")},

		{tool: "device_type_delete", arguments: map[string]any{"name": "t-mcp", "confirm": true}, rest: del("/device-types/t-rest"),
			refused: map[string]any{"name": "nope", "confirm": true}, refusedREST: del("/device-types/nope")},
		{tool: "release_delete", arguments: map[string]any{"name": "r-mcp", "confirm": true}, rest: del("/releases/r-rest"),
			refused: map[string]any{"name": "nope", "confirm": true}, refusedREST: del("/releases/nope")},
		{tool: "fleet_delete", arguments: map[string]any{"name": "f-mcp", "confirm": true}, rest: del("/fleets/f-rest"),
			refused: map[string]any{"name": "nope", "confirm": true}, refusedREST: del("/fleets/nope")},
		{tool: "device_delete", arguments: map[string]any{"did": did(3), "confirm": true}, rest: del("/devices/" + did(4)),
			refused: map[string]any{"did": did(99), "confirm": true}, refusedREST: del("/devices/" + did(99))},
	}
}

func TestEveryToolReturnsWhatItsEndpointReturnsToTheSameCaller(t *testing.T) {
	f := seedParityFleet(t)
	session := connect(t, f.svc, f.token)

	var covered []string
	for _, row := range parityRows(f) {
		covered = append(covered, row.tool)
		t.Run(row.tool, func(t *testing.T) { checkParity(t, f, session, row) })
	}
	sort.Strings(covered)
	if !reflect.DeepEqual(covered, everyTool) {
		t.Errorf("the table covers %v, want every tool %v", covered, everyTool)
	}
}

// checkParity calls the tool of row over session and sends its REST request
// with f's token, and fails the test unless the tool returns what REST
// answers, exactly for a read; then it does the same with the call the endpoint refuses, and
// fails the test unless the tool error is the REST API's refusal.
func checkParity(t *testing.T, f parityFleet, session *mcp.ClientSession, row parityRow) {
	t.Helper()
	got := resultJSON(t, callTool(t, session, row.tool, row.arguments))
	status, want := f.svc.Do(t, row.rest.method, row.rest.path, f.token, row.rest.body)
	if status/100 != 2 {
		t.Fatalf("%s %s: status %d: %s", row.rest.method, row.rest.path, status, want)
	}
	if g, w := normalised(t, got, row.names...), normalised(t, want, row.names...); g != w {
		t.Errorf("tool result\n%s\nwant what %s %s answers\n%s", g, row.rest.method, row.rest.path, w)
	}
	// A read reads the same objects through the tool and through REST, so
	// even the values that differ by call are the same.
	if row.rest.method == http.MethodGet && !jsonEqual(t, got, want) {
		t.Errorf("tool result %s, want exactly what %s answers, %s", got, row.rest.path, want)
	}

	if row.whileRefused != nil {
		row.whileRefused(t)
	}
	token := f.token
	if row.refusedToken != "" {
		token = row.refusedToken
		session = connect(t, f.svc, token)
	}
	res := callTool(t, session, row.tool, row.refused)
	status, raw := f.svc.Do(t, row.refusedREST.method, row.refusedREST.path, token, row.refusedREST.body)
	if status < 400 {
		t.Fatalf("%s %s: status %d, want a refusal: %s", row.refusedREST.method, row.refusedREST.path, status, raw)
	}
	e, w := toolError(t, res), fleetdtest.DecodeError(t, raw)
	if e.Error.Code != status || e.Error != w.Error {
		t.Errorf("tool error %+v, want the REST API's %d %+v", e.Error, status, w.Error)
	}
}
