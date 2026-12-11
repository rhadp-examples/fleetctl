// Package mcpserver is the fleet service's MCP server: one tool for each
// action of the REST API, served over streamable HTTP at /mcp. A tool does
// its action by sending the REST request to the fleet service's own handlers
// with the caller's credential, so that it gets the same data, the same
// permission checks, the same refusals and the same audit entries as the
// REST API.
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// apiPrefix is where the REST API's routes are, in front of every action's
// path.
const apiPrefix = "/api/v1"

// argKind is the JSON type of an argument.
type argKind int

const (
	// kindString is a JSON string.
	kindString argKind = iota
	// kindInteger is a JSON number without a fraction.
	kindInteger
	// kindStringList is a JSON array of strings; in a query, each string is
	// one more parameter of the argument's name.
	kindStringList
)

// arg is one argument of an action, as its tool's input schema names it.
type arg struct {
	name        string
	kind        argKind
	description string
	required    bool
}

// action is one action of the fleet service, described once: the name and
// description of its tool, the REST method and path it sends, and its
// arguments. An argument whose name is a segment ":name" of the path goes
// into the path; the others go into the query of a GET and into the JSON
// body of a POST, PUT or PATCH.
type action struct {
	name        string
	description string
	method      string
	// path is the action's path below /api/v1, such as /devices/:did.
	path string
	args []arg
}

// actions are the actions the MCP server offers a tool for.
func actions() []action {
	return readActions()
}

// Tools returns the tools the MCP server offers, as tools/list answers them,
// in the order of their names.
func Tools() []*mcp.Tool {
	var tools []*mcp.Tool
	for _, a := range actions() {
		tools = append(tools, a.tool())
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	return tools
}

// tool is the action's tool: its name, its description with what the action
// does to the fleet service, its input schema and its annotations.
func (a action) tool() *mcp.Tool {
	return &mcp.Tool{
		Name:        a.name,
		Description: a.description + " " + effect(a.method),
		InputSchema: a.inputSchema(),
		Annotations: annotations(a.method),
	}
}

// effect is the sentence a tool's description ends with, saying what an
// action of method does to the fleet service.
func effect(method string) string {
	switch method {
	case http.MethodGet:
		return "It only reads."
	case http.MethodDelete:
		return "It deletes what it names."
	default:
		return "It changes the fleet service's state."
	}
}

// annotations are the hints of a tool whose action sends method: a GET only
// reads, a DELETE destroys, and any other method changes without destroying.
// Every action acts on the fleet service alone, so no tool is open-world.
func annotations(method string) *mcp.ToolAnnotations {
	closedWorld := false
	switch method {
	case http.MethodGet:
		return &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closedWorld}
	case http.MethodDelete:
		destructive := true
		return &mcp.ToolAnnotations{DestructiveHint: &destructive, IdempotentHint: true, OpenWorldHint: &closedWorld}
	default:
		destructive := false
		return &mcp.ToolAnnotations{DestructiveHint: &destructive, OpenWorldHint: &closedWorld}
	}
}

// inputSchema is the JSON schema of the action's arguments: an object that
// names each argument with its type and description, lists the required ones
// and allows no other.
func (a action) inputSchema() map[string]any {
	properties := map[string]any{}
	required := []string{}
	for _, ar := range a.args {
		properties[ar.name] = ar.schema()
		if ar.required {
			required = append(required, ar.name)
		}
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// schema is the JSON schema of one argument.
func (ar arg) schema() map[string]any {
	switch ar.kind {
	case kindInteger:
		return map[string]any{"type": "integer", "description": ar.description}
	case kindStringList:
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": ar.description}
	default:
		return map[string]any{"type": "string", "description": ar.description}
	}
}

// argumentError is a call's arguments not matching the tool's schema; its
// message names the argument.
type argumentError struct {
	message string
}

func (e *argumentError) Error() string { return e.message }

// checkArguments decodes a call's arguments and checks them against the
// action's: every argument is one the schema names, every required one is
// there, and each has its type. It returns the arguments by name, or an
// *argumentError naming the first argument that does not match.
func (a action) checkArguments(raw json.RawMessage) (map[string]json.RawMessage, error) {
	args := map[string]json.RawMessage{}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if trimmed[0] != '{' || json.Unmarshal(trimmed, &args) != nil {
			return nil, &argumentError{"the arguments must be a JSON object"}
		}
	}

	known := map[string]bool{}
	for _, ar := range a.args {
		known[ar.name] = true
	}
	var unknown []string
	for name := range args {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, &argumentError{fmt.Sprintf("unknown argument %q: %s takes no such argument", unknown[0], a.name)}
	}

	for _, ar := range a.args {
		value, ok := args[ar.name]
		if !ok {
			if ar.required {
				return nil, &argumentError{fmt.Sprintf("missing required argument %q", ar.name)}
			}
			continue
		}
		if err := ar.check(value); err != nil {
			return nil, err
		}
	}
	return args, nil
}

// check reports an *argumentError when value is not of the argument's type.
func (ar arg) check(value json.RawMessage) error {
	switch ar.kind {
	case kindInteger:
		var n json.Number
		dec := json.NewDecoder(bytes.NewReader(value))
		dec.UseNumber()
		if dec.Decode(&n) != nil {
			return &argumentError{fmt.Sprintf("argument %q must be an integer", ar.name)}
		}
		if _, err := n.Int64(); err != nil {
			return &argumentError{fmt.Sprintf("argument %q must be an integer", ar.name)}
		}
	case kindStringList:
		var list []string
		if !startsWith(value, '[') || json.Unmarshal(value, &list) != nil {
			return &argumentError{fmt.Sprintf("argument %q must be an array of strings", ar.name)}
		}
	default:
		var s string
		if !startsWith(value, '"') || json.Unmarshal(value, &s) != nil {
			return &argumentError{fmt.Sprintf("argument %q must be a string", ar.name)}
		}
	}
	return nil
}

// startsWith reports whether the JSON value raw begins with c.
func startsWith(raw json.RawMessage, c byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == c
}

// request is the REST request of the action with args, checked by
// checkArguments, sent with authorization as its Authorization header.
func (a action) request(ctx context.Context, args map[string]json.RawMessage, authorization string) (*http.Request, error) {
	inPath := map[string]bool{}
	segments := strings.Split(a.path, "/")
	for i, seg := range segments {
		name, ok := strings.CutPrefix(seg, ":")
		if !ok {
			continue
		}
		var value string
		if err := json.Unmarshal(args[name], &value); err != nil {
			return nil, fmt.Errorf("path argument %q: %w", name, err)
		}
		segments[i] = url.PathEscape(value)
		inPath[name] = true
	}
	target := apiPrefix + strings.Join(segments, "/")

	hasBody := a.method == http.MethodPost || a.method == http.MethodPut || a.method == http.MethodPatch
	var body io.Reader
	query := url.Values{}
	fields := map[string]json.RawMessage{}
	for _, ar := range a.args {
		value, ok := args[ar.name]
		switch {
		case !ok || inPath[ar.name]:
		case hasBody:
			fields[ar.name] = value
		case a.method == http.MethodGet:
			if err := ar.addTo(query, value); err != nil {
				return nil, err
			}
		}
	}
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	if hasBody {
		raw, err := json.Marshal(fields)
		if err != nil {
			return nil, fmt.Errorf("encoding the body of %s: %w", a.name, err)
		}
		body = bytes.NewReader(raw)
	}

	r, err := http.NewRequestWithContext(ctx, a.method, target, body)
	if err != nil {
		return nil, fmt.Errorf("making the request of %s: %w", a.name, err)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	return r, nil
}

// addTo adds the argument's value to a query: a string or an integer as one
// parameter of the argument's name, a list of strings as one parameter for
// each string.
func (ar arg) addTo(query url.Values, value json.RawMessage) error {
	switch ar.kind {
	case kindInteger:
		var n json.Number
		if err := json.Unmarshal(value, &n); err != nil {
			return fmt.Errorf("argument %q: %w", ar.name, err)
		}
		query.Set(ar.name, n.String())
	case kindStringList:
		var list []string
		if err := json.Unmarshal(value, &list); err != nil {
			return fmt.Errorf("argument %q: %w", ar.name, err)
		}
		query[ar.name] = list
	default:
		var s string
		if err := json.Unmarshal(value, &s); err != nil {
			return fmt.Errorf("argument %q: %w", ar.name, err)
		}
		query.Set(ar.name, s)
	}
	return nil
}
