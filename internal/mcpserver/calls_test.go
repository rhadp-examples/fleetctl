package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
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
		{"a list argument given a string", "device_list", map[string]any{"label": "env=prod"}, "label"},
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

func TestAReadingToolReturnsWhatItsEndpointReturns(t *testing.T) {
	svc := fleetdtest.Start(t)
	if status, raw := svc.Do(t, http.MethodPost, "/api/v1/device-types", svc.AdminToken, map[string]any{
		"name": "demo-a", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
	}); status != http.StatusCreated {
		t.Fatalf("create device type: status %d: %s", status, raw)
	}
	session := connect(t, svc, svc.AdminToken)

	tests := []struct {
		tool      string
		arguments map[string]any
		path      string
	}{
		{"device_type_show", map[string]any{"name": "demo-a"}, "/api/v1/device-types/demo-a"},
		{"device_type_list", map[string]any{"limit": 1}, "/api/v1/device-types?limit=1"},
		{"device_list", map[string]any{"label": []string{"env=prod"}}, "/api/v1/devices?label=env%3Dprod"},
	}
	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			status, want := svc.Do(t, http.MethodGet, tt.path, svc.AdminToken, nil)
			if status != http.StatusOK {
				t.Fatalf("GET %s: status %d: %s", tt.path, status, want)
			}
			res := callTool(t, session, tt.tool, tt.arguments)
			text := resultText(t, res)
			if res.IsError {
				t.Fatalf("result is a tool error: %s", text)
			}
			if !jsonEqual(t, []byte(text), want) {
				t.Errorf("text = %s, want %s", text, want)
			}
			structured, err := json.Marshal(res.StructuredContent)
			if err != nil {
				t.Fatalf("marshal structured content: %v", err)
			}
			if !jsonEqual(t, structured, want) {
				t.Errorf("structured content = %s, want %s", structured, want)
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
