package mcpserver_test

import (
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/mcpserver"
	"github.com/txsvc/apikit"
)

// thingCreate and thingDelete are the actions of a part of the fleet service
// that only the tests have: POST /things and DELETE /things/:name.
var (
	thingCreate = mcpserver.Action{
		Name:        "thing_create",
		Description: "Create a thing. Needs things:write.",
		Method:      http.MethodPost,
		Path:        "/things",
		Args: []mcpserver.Arg{
			{Name: "name", Kind: mcpserver.KindString, Required: true, Description: "The thing's name."},
		},
	}
	thingDelete = mcpserver.Action{
		Name:        "thing_delete",
		Description: "Delete a thing. Needs things:write.",
		Method:      http.MethodDelete,
		Path:        "/things/:name",
		Args: []mcpserver.Arg{
			{Name: "name", Kind: mcpserver.KindString, Required: true, Description: "The thing's name."},
		},
		Confirms: "thing",
	}
)

// things is the test part of the fleet service: things by name, which
// POST /things creates and DELETE /things/:name deletes, each behind the
// permission things:write and recorded in the audit log as thing.create and
// thing.delete.
type things struct {
	mu    sync.Mutex
	names map[string]bool
}

// has reports whether the thing name exists.
func (th *things) has(name string) bool {
	th.mu.Lock()
	defer th.mu.Unlock()
	return th.names[name]
}

// register adds the routes of things to the authenticated API group.
func (th *things) register(api *echo.Group) {
	api.POST("/things", func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "things", "write"); err != nil {
			return err
		}
		var body struct {
			Name string `json:"name"`
		}
		if err := c.Bind(&body); err != nil || body.Name == "" {
			return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, "a thing needs a name", "invalid-request")
		}
		th.mu.Lock()
		defer th.mu.Unlock()
		if th.names[body.Name] {
			return apikit.WriteAPIErrorWithType(c, http.StatusConflict, fmt.Sprintf("thing %q exists", body.Name), "duplicate-thing")
		}
		th.names[body.Name] = true
		audit.Name(c, "thing.create", "things/"+body.Name)
		return c.JSON(http.StatusCreated, map[string]string{"name": body.Name})
	})
	api.DELETE("/things/:name", func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "things", "write"); err != nil {
			return err
		}
		name := c.Param("name")
		th.mu.Lock()
		defer th.mu.Unlock()
		if !th.names[name] {
			return apikit.WriteAPIErrorWithType(c, http.StatusNotFound, fmt.Sprintf("no thing %q", name), "unknown-thing")
		}
		delete(th.names, name)
		audit.Name(c, "thing.delete", "things/"+name)
		return c.NoContent(http.StatusNoContent)
	})
}

// startWithThings starts the fleet service with the test part of things,
// its permissions things:read and things:write, and its two tools, whose
// names are added to fleetctl's commands.
func startWithThings(t *testing.T) (*fleetdtest.Service, *things) {
	t.Helper()
	th := &things{names: map[string]bool{}}
	svc := fleetdtest.StartWith(t, fleetdtest.Config{
		Extensions: []fleetd.Extension{{
			Permissions: []apikit.Permission{{Resource: "things", Action: "read"}, {Resource: "things", Action: "write"}},
			Register:    th.register,
			Actions:     []mcpserver.Action{thingCreate, thingDelete},
		}},
		Commands: append(mcpserver.FleetctlCommands(), "thing_create", "thing_delete"),
	})
	return svc, th
}

// auditEntries returns every entry of the audit log, newest first, as the
// admin token reads it.
func auditEntries(t *testing.T, svc *fleetdtest.Service) []audit.Entry {
	t.Helper()
	var page audit.Page
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/audit?limit=1000", nil, http.StatusOK), &page)
	return page.Items
}

// entriesOn returns the entries of the audit log on resource.
func entriesOn(t *testing.T, svc *fleetdtest.Service, resource string) []audit.Entry {
	t.Helper()
	var on []audit.Entry
	for _, e := range auditEntries(t, svc) {
		if e.Resource == resource {
			on = append(on, e)
		}
	}
	return on
}

func TestAToolAnotherPartOfTheFleetServiceRegistersFollowsTheRulesOfEveryTool(t *testing.T) {
	svc, th := startWithThings(t)
	writerID := svc.CreateLocalUser(t, "writer")
	writer := svc.CreateToken(t, writerID, "things:write")
	reader := svc.CreateToken(t, svc.CreateLocalUser(t, "reader"), "things:read")

	t.Run("tools/list offers both with schemas and annotations", func(t *testing.T) {
		checkThingTools(t, toolsOf(t, connect(t, svc, reader)))
	})

	t.Run("a call without a credential is refused before the tool", func(t *testing.T) {
		status, raw := postRPC(t, svc, "", map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "thing_create", "arguments": map[string]any{"name": "a"}},
		})
		if status != http.StatusUnauthorized {
			t.Errorf("status %d, want 401: %s", status, raw)
		}
		if th.has("a") {
			t.Error("thing a was created")
		}
	})

	t.Run("a call whose arguments do not match is refused naming the argument", func(t *testing.T) {
		e := toolError(t, callTool(t, connect(t, svc, writer), "thing_create", map[string]any{}))
		if e.Error.Code != http.StatusBadRequest || e.Error.ErrorType != "invalid-request" || !strings.Contains(e.Error.Message, "name") {
			t.Errorf("error = %+v, want code 400, error_type invalid-request and a message naming name", e.Error)
		}
	})

	t.Run("a call without the permission is forbidden", func(t *testing.T) {
		e := toolError(t, callTool(t, connect(t, svc, reader), "thing_create", map[string]any{"name": "a"}))
		if e.Error.Code != http.StatusForbidden || e.Error.ErrorType != "forbidden" {
			t.Errorf("error = %+v, want code 403 and error_type forbidden", e.Error)
		}
		if th.has("a") {
			t.Error("thing a was created")
		}
	})

	t.Run("a call that succeeds is in the audit log with its caller", func(t *testing.T) {
		got := resultJSON(t, callTool(t, connect(t, svc, writer), "thing_create", map[string]any{"name": "a"}))
		if !jsonEqual(t, got, []byte(`{"name":"a"}`)) {
			t.Errorf("result %s, want {\"name\":\"a\"}", got)
		}
		entries := entriesOn(t, svc, "things/a")
		if len(entries) != 1 {
			t.Fatalf("%d audit entries on things/a, want 1: %+v", len(entries), entries)
		}
		if e := entries[0]; e.Action != "thing.create" || e.User != writerID || e.Credential.Kind != "pat" || e.Credential.ID == "" || e.RequestID == "" {
			t.Errorf("entry %+v, want thing.create by %s with a pat and a request id", e, writerID)
		}
	})

	t.Run("a refusal of the action comes back as the REST API gives it", func(t *testing.T) {
		res := callTool(t, connect(t, svc, writer), "thing_create", map[string]any{"name": "a"})
		status, want := svc.Do(t, http.MethodPost, "/api/v1/things", writer, map[string]any{"name": "a"})
		if status != http.StatusConflict {
			t.Fatalf("POST /api/v1/things: status %d, want 409: %s", status, want)
		}
		if e := toolError(t, res); e.Error.Code != http.StatusConflict || e.Error.ErrorType != "duplicate-thing" {
			t.Errorf("error = %+v, want code 409 and error_type duplicate-thing", e.Error)
		}
		if got := resultText(t, res); !jsonEqual(t, []byte(got), want) {
			t.Errorf("tool error %s, want the REST API's %s", got, want)
		}
	})

	t.Run("a delete without confirm is refused and deletes nothing", func(t *testing.T) {
		checkThingDelete(t, svc, th, connect(t, svc, writer))
	})
}

// thingList is an action GET /things of the tests' part of the fleet
// service, with the arguments args.
func thingList(args ...mcpserver.Arg) mcpserver.Action {
	return mcpserver.Action{Name: "thing_list", Description: "List things. Needs things:read.", Method: http.MethodGet, Path: "/things", Args: args}
}

// thingShow is an action GET /things/:name of the tests' part of the fleet
// service, with the arguments args.
func thingShow(args ...mcpserver.Arg) mcpserver.Action {
	return mcpserver.Action{Name: "thing_show", Description: "Show a thing. Needs things:read.", Method: http.MethodGet, Path: "/things/:name", Args: args}
}

// thingArg is an argument of a thing action named name, of kind.
func thingArg(name string, kind mcpserver.ArgKind) mcpserver.Arg {
	return mcpserver.Arg{Name: name, Kind: kind, Description: "A " + name + "."}
}

// checkThingTools fails the test unless listed, the tools tools/list offers
// by name, holds thing_create and thing_delete, each with a closed schema of
// a string name, its required arguments, and the annotations of a change
// and of a delete.
func checkThingTools(t *testing.T, listed map[string]toolJSON) {
	t.Helper()
	tests := []struct {
		tool        string
		required    []string
		destructive bool
	}{
		{"thing_create", []string{"name"}, false},
		{"thing_delete", []string{"confirm", "name"}, true},
	}
	for _, tt := range tests {
		tool, ok := listed[tt.tool]
		if !ok {
			t.Errorf("tools/list has no %s", tt.tool)
			continue
		}
		s := tool.InputSchema
		if s.Type != "object" || s.AdditionalProperties == nil || *s.AdditionalProperties {
			t.Errorf("%s: schema type %q, additionalProperties %v; want a closed object", tt.tool, s.Type, s.AdditionalProperties)
		}
		if s.Properties["name"]["type"] != "string" {
			t.Errorf("%s: argument name = %v, want a string", tt.tool, s.Properties["name"])
		}
		required := append([]string(nil), s.Required...)
		sort.Strings(required)
		if !reflect.DeepEqual(required, tt.required) {
			t.Errorf("%s: required = %v, want %v", tt.tool, required, tt.required)
		}
		a := tool.Annotations
		if a == nil || a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint != tt.destructive {
			t.Errorf("%s: annotations %+v, want readOnlyHint false and destructiveHint %v", tt.tool, a, tt.destructive)
		}
	}
}

// checkThingDelete fails the test unless thing_delete over session refuses
// to delete the thing a without confirm and with confirm false, deleting
// nothing, and deletes it with confirm true, the audit log then holding its
// create and its delete.
func checkThingDelete(t *testing.T, svc *fleetdtest.Service, th *things, session *mcp.ClientSession) {
	t.Helper()
	for _, arguments := range []map[string]any{{"name": "a"}, {"name": "a", "confirm": false}} {
		e := toolError(t, callTool(t, session, "thing_delete", arguments))
		if e.Error.Code != http.StatusBadRequest || e.Error.ErrorType != "confirm-required" {
			t.Errorf("%v: error = %+v, want code 400 and error_type confirm-required", arguments, e.Error)
		}
		if !th.has("a") {
			t.Fatalf("%v: thing a was deleted", arguments)
		}
	}
	got := resultJSON(t, callTool(t, session, "thing_delete", map[string]any{"name": "a", "confirm": true}))
	if !jsonEqual(t, got, []byte("{}")) {
		t.Errorf("result %s, want {}", got)
	}
	if th.has("a") {
		t.Error("thing a is still there after the delete")
	}
	if n := len(entriesOn(t, svc, "things/a")); n != 2 {
		t.Errorf("%d audit entries on things/a, want 2: the create and the delete", n)
	}
}

func TestBuildingTheMCPServerFailsOnAToolThatCannotBeOfferedOrSent(t *testing.T) {
	withThings := append(mcpserver.FleetctlCommands(), "thing_create", "thing_delete", "thing_list", "thing_show")
	forcedDelete := thingDelete
	forcedDelete.Args = append([]mcpserver.Arg{thingArg("force", mcpserver.KindBoolean)}, thingDelete.Args...)
	twoBodies := thingCreate
	twoBodies.Args = []mcpserver.Arg{
		{Name: "thing", Kind: mcpserver.KindStringMap, Body: true, Required: true, Description: "The thing."},
		{Name: "note", Kind: mcpserver.KindString, Description: "A note."},
	}
	requiredName := mcpserver.Arg{Name: "name", Kind: mcpserver.KindString, Required: true, Description: "The thing's name."}
	optionalName := requiredName
	optionalName.Required = false
	numberName := requiredName
	numberName.Kind = mcpserver.KindInteger
	// A tool over two endpoints: a thing is put on a shelf or into a box.
	withBoxes := append(slices.Clone(withThings), "thing_put")
	requiredBox := thingArg("box", mcpserver.KindString)
	requiredBox.Required = true
	thingPut := func(args ...mcpserver.Arg) mcpserver.Action {
		return mcpserver.Action{
			Name: "thing_put", Description: "Put a thing on a shelf or into a box.", Method: http.MethodPut,
			Path: "/shelves/:shelf/things/:name", OrPath: "/boxes/:box/things/:name",
			Args: append([]mcpserver.Arg{thingArg("shelf", mcpserver.KindString)}, args...),
		}
	}
	thingPutTwice := thingPut(requiredName)
	thingPutTwice.OrPath = "/racks/:shelf/things/:name"
	tests := []struct {
		name     string
		actions  []mcpserver.Action
		commands []string
		tool     string
	}{
		{"the same name twice", []mcpserver.Action{thingCreate, thingCreate}, withThings, "thing_create"},
		{"the name of one of the package's own tools", []mcpserver.Action{{
			Name: "device_type_list", Description: "List device types again.", Method: http.MethodGet, Path: "/device-types",
		}}, withThings, "device_type_list"},
		{"a name with no matching command", []mcpserver.Action{thingCreate}, nil, "thing_create"},
		{"a name with no matching command among commands given", []mcpserver.Action{thingDelete}, append(mcpserver.FleetctlCommands(), "thing_create"), "thing_delete"},
		{"a delete with an argument outside its path", []mcpserver.Action{forcedDelete}, withThings, "thing_delete"},
		{"a read with a boolean argument", []mcpserver.Action{thingList(thingArg("all", mcpserver.KindBoolean))}, withThings, "thing_list"},
		{"a read with a nullable string argument", []mcpserver.Action{thingList(thingArg("owner", mcpserver.KindNullableString))}, withThings, "thing_list"},
		{"a read with an object argument", []mcpserver.Action{thingList(thingArg("selector", mcpserver.KindStringMap))}, withThings, "thing_list"},
		{"a read with an object argument of nullable strings", []mcpserver.Action{thingList(thingArg("changes", mcpserver.KindNullableStringMap))}, withThings, "thing_list"},
		{"a read with a list of objects argument", []mcpserver.Action{thingList(thingArg("filters", mcpserver.KindObjectList))}, withThings, "thing_list"},
		{"a path segment no argument names", []mcpserver.Action{thingShow()}, withThings, "thing_show"},
		{"a path argument that is optional", []mcpserver.Action{thingShow(optionalName)}, withThings, "thing_show"},
		{"a path argument that is not a string", []mcpserver.Action{thingShow(numberName)}, withThings, "thing_show"},
		{"a whole body beside another argument of the body", []mcpserver.Action{twoBodies}, withThings, "thing_create"},
		{"a second path with a segment the first has too, as an optional argument", []mcpserver.Action{thingPut(optionalName, thingArg("box", mcpserver.KindString))}, withBoxes, "thing_put"},
		{"a second path whose own segment is a required argument", []mcpserver.Action{thingPut(requiredName, requiredBox)}, withBoxes, "thing_put"},
		{"a second path whose own segment is not a string", []mcpserver.Action{thingPut(requiredName, thingArg("box", mcpserver.KindInteger))}, withBoxes, "thing_put"},
		{"a second path whose own segment no argument names", []mcpserver.Action{thingPut(requiredName)}, withBoxes, "thing_put"},
		{"a second path with the segments of the first", []mcpserver.Action{thingPutTwice}, withBoxes, "thing_put"},
		{"a method a tool does not send", []mcpserver.Action{{
			Name: "thing_list", Description: "Check for things.", Method: http.MethodHead, Path: "/things",
		}}, withThings, "thing_list"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := mcpserver.NewHandler(mcpserver.Config{Actions: tt.actions, Commands: tt.commands})
			if err == nil {
				t.Fatal("NewHandler returned no error")
			}
			if !strings.Contains(err.Error(), tt.tool) {
				t.Errorf("error %q does not name the tool %s", err, tt.tool)
			}
		})
	}

	t.Run("tools with one name each, a command each and arguments that can be sent build", func(t *testing.T) {
		sendable := []mcpserver.Action{thingCreate, thingDelete, thingShow(requiredName), thingList(
			thingArg("owner", mcpserver.KindString), thingArg("limit", mcpserver.KindInteger), thingArg("tag", mcpserver.KindStringList),
		), thingPut(requiredName, thingArg("box", mcpserver.KindString), thingArg("fragile", mcpserver.KindBoolean))}
		if _, err := mcpserver.NewHandler(mcpserver.Config{Actions: sendable, Commands: withBoxes}); err != nil {
			t.Errorf("NewHandler: %v", err)
		}
		if _, err := mcpserver.NewHandler(mcpserver.Config{}); err != nil {
			t.Errorf("NewHandler with the package's own tools and fleetctl's commands: %v", err)
		}
	})
}

func TestFleetctlCommandsNameTheToolOfEveryCommandOfFleetctlsOwnOnce(t *testing.T) {
	var want []string
	for name := range commandsByTool() {
		want = append(want, name)
	}
	sort.Strings(want)
	got := append([]string(nil), mcpserver.FleetctlCommands()...)
	if len(got) == 0 || !reflect.DeepEqual(got, want) {
		t.Errorf("FleetctlCommands() = %v, want %v, sorted and each once", got, want)
	}
	// The commands that name the tool they are offered as are known by
	// that name alone.
	for _, name := range []string{"metrics_set", "metrics_clear"} {
		if !slices.Contains(got, name) {
			t.Errorf("FleetctlCommands() = %v, want it to name %s", got, name)
		}
	}
	for _, name := range []string{"fleet_metrics_enable", "device_metrics_clear"} {
		if slices.Contains(got, name) {
			t.Errorf("FleetctlCommands() = %v, want no %s: its command names its tool", got, name)
		}
	}
}

func TestTheFleetServiceDoesNotStartWithAToolWithoutAFleetctlCommand(t *testing.T) {
	svc := fleetdtest.Start(t)
	svc.Stop(t)

	srv, err := fleetd.New(fleetd.Options{
		DBPath:     filepath.Join(svc.Dir, "fleetd.db"),
		Addr:       "127.0.0.1:0",
		Extensions: []fleetd.Extension{{Actions: []mcpserver.Action{thingCreate}}},
	})
	if err == nil {
		_ = srv.Shutdown(t.Context())
		t.Fatal("fleetd.New returned a fleet service, want an error")
	}
	if !strings.Contains(err.Error(), "thing_create") {
		t.Errorf("error %q does not name the tool thing_create", err)
	}
}

func TestAnActionOverTwoPathsThatDoNotDifferIsAnErrorAndNoPanic(t *testing.T) {
	t.Parallel()
	// An action the registry would refuse: its second path has no segment
	// the first lacks.
	same := mcpserver.Action{
		Name: "thing_put", Description: "Put a thing on a shelf.", Method: http.MethodPut,
		Path: "/shelves/:shelf/things/:name", OrPath: "/racks/:shelf/things/:name",
	}
	chosen, err := mcpserver.Chosen(same, nil)
	if err == nil || !strings.Contains(err.Error(), "thing_put") {
		t.Errorf("the action is chosen as %+v (%v), want an error naming thing_put", chosen, err)
	}
}
