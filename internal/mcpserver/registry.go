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
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"github.com/rhadp/fleetctl/internal/cli"
)

// apiPrefix is where the REST API's routes are, in front of every action's
// path.
const apiPrefix = "/api/v1"

// ArgKind is the JSON type of an argument.
type ArgKind int

const (
	// KindString is a JSON string.
	KindString ArgKind = iota
	// KindInteger is a JSON number without a fraction.
	KindInteger
	// KindStringList is a JSON array of strings; in a query, each string is
	// one more parameter of the argument's name.
	KindStringList
	// KindBoolean is true or false.
	KindBoolean
	// KindNullableString is a JSON string or null; null clears what the
	// argument names.
	KindNullableString
	// KindStringMap is a JSON object whose values are strings, such as a
	// selector or config values.
	KindStringMap
	// KindNullableStringMap is a JSON object whose values are strings or
	// null, such as label changes, where null removes a label.
	KindNullableStringMap
	// KindObjectList is a JSON array of objects, such as a release's apps;
	// the fleet service checks the objects themselves.
	KindObjectList
)

// confirmName is the name of the boolean argument a tool that deletes an
// object needs, set to true, before it deletes anything.
const confirmName = "confirm"

// nowName is the name of the boolean argument a tool that acts only at once
// needs, set to true, before it sends anything.
const nowName = "now"

// Arg is one argument of an action, as its tool's input schema names it. An
// argument whose name is a segment ":name" of the action's path goes into the
// path; the others go into the query of a GET and into the JSON body of a
// POST, PUT or PATCH.
type Arg struct {
	// Name is the argument's name in the tool's input schema, and the name
	// of the path segment, query parameter or body field it fills.
	Name string
	// Kind is the argument's JSON type, which a call is checked against
	// before any REST request is made.
	Kind ArgKind
	// Description says what the argument is, for the agent that calls the
	// tool.
	Description string
	// Required is set for an argument every call must carry.
	Required bool
	// Body is set for the argument whose value is the request's whole JSON
	// body, rather than one field of it.
	Body bool
	// Items is the JSON schema of each object of a KindObjectList argument;
	// any object when nil.
	Items map[string]any
	// Minimum and Maximum, when not nil, are the least and the greatest value
	// of a KindInteger argument; the schema names them, and a call with a
	// value outside them is refused.
	Minimum, Maximum *int64
}

// Action is one action of the fleet service, described once: the name and
// description of its tool, the REST method and path it sends, and its
// arguments. The tool of an action does what the action's REST request does,
// sent to the fleet service's own handlers with the caller's credential, so
// that authentication, permissions, refusals and the audit log are the REST
// API's. A part of the fleet service registers its actions in Config.Actions.
type Action struct {
	// Name is the tool's name: the words of the fleetctl command of the
	// action joined with underscores, a hyphen becoming an underscore, such
	// as device_type_set for "fleetctl device-type set"; or, for an action
	// several commands do, the name their annotation "tool" gives, such as
	// metrics_set for "fleet metrics enable" and "device metrics disable".
	Name string
	// Description says what the action does and the permission it needs; the
	// tool's description adds whether it only reads, changes or deletes.
	Description string
	// Method is the REST request's method, which also gives the tool's
	// annotations: GET only reads, DELETE destroys, any other changes.
	Method string
	// Path is the action's path below /api/v1, such as /devices/:did.
	Path string
	// OrPath, when not empty, is the path of the action's other endpoint,
	// for an action that is one tool over two endpoints, as its fleetctl
	// command is one command over them: such as /devices/:device/features/:feature
	// beside the Path /fleets/:fleet/features/:feature. Each of the two
	// paths has exactly one segment the other lacks, an optional string
	// argument; a call carries exactly one of the two, which chooses the
	// endpoint.
	OrPath string
	// Args are the action's arguments.
	Args []Arg
	// Confirms is the kind of object the action deletes, such as "device
	// type", when its tool deletes only with the argument confirm set to
	// true; empty for an action that needs no confirmation.
	Confirms string

	// waitsForRelease is set for the action that changes the fleet its
	// argument name names: its tool also takes wait_seconds, and a call that
	// carries wait_seconds and release waits until every member of the fleet
	// has taken the change in (waitForFleet).
	waitsForRelease bool
	// waitsForMetrics is set for an action that changes the metrics setting
	// of a fleet or of a device: its tool also takes wait_seconds, and a call
	// that carries it waits until every device the change concerns says
	// where its metrics collection stands (waitForMetrics).
	waitsForMetrics bool
	// sendsNow is set for an action that only does something at once, as its
	// fleetctl command does only with --now: its tool also takes now, and
	// sends the action's REST request only when now is true.
	sendsNow bool
}

// actions are the actions the MCP server offers a tool for.
func actions() []Action {
	return append(readActions(), writeActions()...)
}

// apikitCommands are the commands of fleetctl's root that apikit or cobra
// add. Their actions are apikit's own, and no tool stands for them.
var apikitCommands = map[string]bool{
	"login": true, "user": true, "keys": true, "tokens": true, "admin": true,
	"version": true, "help": true, "completion": true,
}

// FleetctlCommands returns the name of the tool of every command this
// repository adds to fleetctl, each name once, sorted. A command's tool is
// the one its annotation "tool" names, for a command that is one of several
// offered as one tool, such as "fleet metrics enable" and "device metrics
// disable", which are metrics_set; without the annotation it is the words of
// the command below the root joined with underscores, a hyphen becoming an
// underscore, such as device_type_set for "fleetctl device-type set".
// apikit's commands are not among them.
func FleetctlCommands() []string {
	seen := map[string]bool{}
	var walk func(cmd *cobra.Command, words []string)
	walk = func(cmd *cobra.Command, words []string) {
		if !cmd.HasSubCommands() {
			name := cmd.Annotations["tool"]
			if name == "" {
				name = strings.ReplaceAll(strings.Join(words, "_"), "-", "_")
			}
			seen[name] = true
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
	return slices.Sorted(maps.Keys(seen))
}

// checkActions reports an error naming every tool of actions that cannot be
// offered: one whose name another action has too, one whose name is not
// among commands, the names of the tools of fleetctl's commands as
// FleetctlCommands gives them, and one whose arguments its REST request
// cannot carry (checkSendable). A tool is, for an agent, the command of its
// name, or the commands that name it as their tool, so one without a
// command, or two of one name, would be a fleet service whose agents and
// operators disagree; and a tool whose arguments cannot all be sent would
// fail, or drop one, on a call.
func checkActions(actions []Action, commands []string) error {
	isCommand := map[string]bool{}
	for _, name := range commands {
		isCommand[name] = true
	}
	var errs []error
	first := map[string]Action{}
	for _, a := range actions {
		if earlier, ok := first[a.Name]; ok {
			errs = append(errs, fmt.Errorf("tool %q is registered twice: for %s %s and for %s %s",
				a.Name, earlier.Method, earlier.Path, a.Method, a.Path))
			continue
		}
		first[a.Name] = a
		if !isCommand[a.Name] {
			errs = append(errs, fmt.Errorf("tool %q, for %s %s, has no fleetctl command of its name", a.Name, a.Method, a.Path))
		}
		if err := a.checkSendable(); err != nil {
			errs = append(errs, fmt.Errorf("tool %q, for %s %s: %w", a.Name, a.Method, a.Path, err))
		}
	}
	return errors.Join(errs...)
}

// checkSendable reports an error when the action's REST request cannot carry
// its arguments as request sends them: a segment ":name" of its path needs a
// required string argument of that name, and of an action over two paths
// each needs one segment of its own, an optional string argument, beside
// those they share; a GET carries its other arguments
// in the query, which holds strings, integers and lists of strings alone; a
// DELETE carries none but those of its path; a POST, PUT or PATCH carries
// them in its JSON body, where an argument that is the whole body leaves no
// room for another; and no other method is sent.
func (a Action) checkSendable() error {
	switch a.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return fmt.Errorf("the method %q is not one a tool sends: GET, POST, PUT, PATCH or DELETE", a.Method)
	}
	inPath := map[string]bool{}
	for _, name := range append(segments(a.Path), segments(a.OrPath)...) {
		inPath[name] = true
	}
	byName := map[string]Arg{}
	for _, ar := range a.Args {
		byName[ar.Name] = ar
	}
	var errs []error
	// own are the segments only one of the two paths of the action has,
	// which choose between them.
	own := map[string]bool{}
	if a.OrPath != "" {
		first, second := a.ownSegments()
		if len(first) != 1 || len(second) != 1 {
			errs = append(errs, fmt.Errorf("the paths %s and %s must each have exactly one segment the other lacks", a.Path, a.OrPath))
		}
		for _, name := range append(first, second...) {
			own[name] = true
		}
	}
	for name := range inPath {
		ar, ok := byName[name]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("no argument names the path segment :%s", name))
		case own[name] && (ar.Required || ar.Kind != KindString):
			errs = append(errs, fmt.Errorf("the path argument %q, of one of the two paths, must be an optional string", name))
		case !own[name] && (!ar.Required || ar.Kind != KindString):
			errs = append(errs, fmt.Errorf("the path argument %q must be a required string", name))
		}
	}
	var inBody, wholeBody []string
	for _, ar := range a.Args {
		if inPath[ar.Name] {
			continue
		}
		switch a.Method {
		case http.MethodGet:
			if ar.Kind != KindString && ar.Kind != KindInteger && ar.Kind != KindStringList {
				errs = append(errs, fmt.Errorf("the argument %q cannot be a query parameter: only strings, integers and lists of strings can", ar.Name))
			}
		case http.MethodDelete:
			errs = append(errs, fmt.Errorf("the argument %q is not in the path, and a DELETE sends nothing else", ar.Name))
		default:
			inBody = append(inBody, ar.Name)
			if ar.Body {
				wholeBody = append(wholeBody, ar.Name)
			}
		}
	}
	if len(wholeBody) > 0 && len(inBody) > 1 {
		errs = append(errs, fmt.Errorf("the argument %q is the whole body, beside the arguments %q of the body", wholeBody[0], inBody))
	}
	sort.Slice(errs, func(i, j int) bool { return errs[i].Error() < errs[j].Error() })
	return errors.Join(errs...)
}

// segments returns the names of the segments ":name" of path, in their
// order.
func segments(path string) []string {
	var names []string
	for _, seg := range strings.Split(path, "/") {
		if name, ok := strings.CutPrefix(seg, ":"); ok {
			names = append(names, name)
		}
	}
	return names
}

// ownSegments returns the segments of the action's Path that its OrPath
// lacks, and those of its OrPath that its Path lacks.
func (a Action) ownSegments() (first, second []string) {
	inFirst, inSecond := segments(a.Path), segments(a.OrPath)
	for _, name := range inFirst {
		if !slices.Contains(inSecond, name) {
			first = append(first, name)
		}
	}
	for _, name := range inSecond {
		if !slices.Contains(inFirst, name) {
			second = append(second, name)
		}
	}
	return first, second
}

// chosen returns the action as args, checked by checkArguments, send it: an
// action over one path as it is, and an action over two with the path whose
// own argument args carry as its only one. Neither or both of the two
// arguments is an *argumentError naming them. An action whose two paths do
// not each have exactly one segment of their own, which the registry refuses,
// is an error that is none of the caller's.
func (a Action) chosen(args map[string]json.RawMessage) (Action, error) {
	if a.OrPath == "" {
		return a, nil
	}
	first, second := a.ownSegments()
	if len(first) != 1 || len(second) != 1 {
		return Action{}, fmt.Errorf("%s: the paths %s and %s do not each have exactly one segment the other lacks", a.Name, a.Path, a.OrPath)
	}
	_, hasFirst := args[first[0]]
	_, hasSecond := args[second[0]]
	if hasFirst == hasSecond {
		return Action{}, &argumentError{fmt.Sprintf("%s needs exactly one of the arguments %q and %q; nothing was sent", a.Name, first[0], second[0])}
	}
	if hasSecond {
		a.Path = a.OrPath
	}
	a.OrPath = ""
	return a, nil
}

// arguments are every argument of the action's tool: the action's own,
// confirm for an action that deletes only when confirmed, wait_seconds for
// an action that can wait for a fleet's members or for the devices a
// metrics setting concerns, and now for an action that is sent only at
// once. The tool's own arguments are not sent with the REST request.
func (a Action) arguments() []Arg {
	if a.Confirms == "" && !a.waitsForRelease && !a.waitsForMetrics && !a.sendsNow {
		return a.Args
	}
	args := append([]Arg(nil), a.Args...)
	if a.sendsNow {
		args = append(args, Arg{
			Name:        nowName,
			Kind:        KindBoolean,
			Required:    true,
			Description: "Must be true: the nudges are sent at once, and only then.",
		})
	}
	if a.Confirms != "" {
		args = append(args, Arg{
			Name:        confirmName,
			Kind:        KindBoolean,
			Required:    true,
			Description: "Must be true: the " + a.Confirms + " is deleted only then.",
		})
	}
	if a.waitsForRelease {
		args = append(args, waitSecondsArg)
	}
	if a.waitsForMetrics {
		args = append(args, metricsWaitSecondsArg)
	}
	return args
}

// tool is the action's tool: its name, its description with what the action
// does to the fleet service, its input schema and its annotations.
func (a Action) tool() *mcp.Tool {
	return &mcp.Tool{
		Name:        a.Name,
		Description: a.Description + " " + effect(a.Method),
		InputSchema: a.inputSchema(),
		Annotations: annotations(a.Method),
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
func (a Action) inputSchema() map[string]any {
	properties := map[string]any{}
	required := []string{}
	for _, ar := range a.arguments() {
		properties[ar.Name] = ar.schema()
		if ar.Required {
			required = append(required, ar.Name)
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
func (ar Arg) schema() map[string]any {
	switch ar.Kind {
	case KindInteger:
		schema := map[string]any{"type": "integer", "description": ar.Description}
		if ar.Minimum != nil {
			schema["minimum"] = *ar.Minimum
		}
		if ar.Maximum != nil {
			schema["maximum"] = *ar.Maximum
		}
		return schema
	case KindStringList:
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": ar.Description}
	case KindBoolean:
		return map[string]any{"type": "boolean", "description": ar.Description}
	case KindNullableString:
		return map[string]any{"type": []string{"string", "null"}, "description": ar.Description}
	case KindStringMap:
		return map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": ar.Description}
	case KindNullableStringMap:
		return map[string]any{"type": "object", "additionalProperties": map[string]any{"type": []string{"string", "null"}}, "description": ar.Description}
	case KindObjectList:
		items := ar.Items
		if items == nil {
			items = map[string]any{"type": "object"}
		}
		return map[string]any{"type": "array", "items": items, "description": ar.Description}
	default:
		return map[string]any{"type": "string", "description": ar.Description}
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
// there, and each has its type. It returns the arguments by name, each
// integer in its canonical form, or an *argumentError naming the first
// argument that does not match. A missing confirm is left to the confirm
// rule, and a missing now to the rule of now, each of which refuses it as
// such.
func (a Action) checkArguments(raw json.RawMessage) (map[string]json.RawMessage, error) {
	args := map[string]json.RawMessage{}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if trimmed[0] != '{' || json.Unmarshal(trimmed, &args) != nil {
			return nil, &argumentError{"the arguments must be a JSON object"}
		}
	}

	known := map[string]bool{}
	for _, ar := range a.arguments() {
		known[ar.Name] = true
	}
	var unknown []string
	for name := range args {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, &argumentError{fmt.Sprintf("unknown argument %q: %s takes no such argument", unknown[0], a.Name)}
	}

	for _, ar := range a.arguments() {
		value, ok := args[ar.Name]
		if !ok {
			if ar.Required && ar.Name != confirmName && ar.Name != nowName {
				return nil, &argumentError{fmt.Sprintf("missing required argument %q", ar.Name)}
			}
			continue
		}
		canonical, err := ar.check(value)
		if err != nil {
			return nil, err
		}
		args[ar.Name] = canonical
	}
	return args, nil
}

// confirmed reports whether args, checked by checkArguments, let the action
// do what it does: always for an action that needs no confirmation, and for
// one that does only when confirm is true.
func (a Action) confirmed(args map[string]json.RawMessage) bool {
	if a.Confirms == "" {
		return true
	}
	var confirm bool
	return json.Unmarshal(args[confirmName], &confirm) == nil && confirm
}

// immediate reports whether args, checked by checkArguments, let the action
// be sent: always for an action that needs no now, and for one that does
// only when now is true.
func (a Action) immediate(args map[string]json.RawMessage) bool {
	if !a.sendsNow {
		return true
	}
	var now bool
	return json.Unmarshal(args[nowName], &now) == nil && now
}

// unconfirmed is the message of the refusal of a call of the action without
// confirm set to true: what it would have deleted, and that nothing was.
func (a Action) unconfirmed(args map[string]json.RawMessage) string {
	var object string
	for _, seg := range strings.Split(a.Path, "/") {
		if name, ok := strings.CutPrefix(seg, ":"); ok {
			_ = json.Unmarshal(args[name], &object)
		}
	}
	return fmt.Sprintf("deleting %s %q needs the argument %s set to true; nothing was deleted", a.Confirms, object, confirmName)
}

// check returns value, an integer in its canonical form, or an
// *argumentError when value is not of the argument's type.
func (ar Arg) check(value json.RawMessage) (json.RawMessage, error) {
	switch ar.Kind {
	case KindInteger:
		return ar.checkInteger(value)
	case KindStringList:
		var list []*string
		if !startsWith(value, '[') || json.Unmarshal(value, &list) != nil || slices.Contains(list, nil) {
			return nil, &argumentError{fmt.Sprintf("argument %q must be an array of strings", ar.Name)}
		}
	case KindBoolean:
		var b bool
		if isNull(value) || json.Unmarshal(value, &b) != nil {
			return nil, &argumentError{fmt.Sprintf("argument %q must be true or false", ar.Name)}
		}
	case KindNullableString:
		var s *string
		if !(startsWith(value, '"') || isNull(value)) || json.Unmarshal(value, &s) != nil {
			return nil, &argumentError{fmt.Sprintf("argument %q must be a string or null", ar.Name)}
		}
	case KindStringMap:
		var m map[string]*string
		if !startsWith(value, '{') || json.Unmarshal(value, &m) != nil || slices.Contains(slices.Collect(maps.Values(m)), nil) {
			return nil, &argumentError{fmt.Sprintf("argument %q must be an object whose values are strings", ar.Name)}
		}
	case KindNullableStringMap:
		var m map[string]*string
		if !startsWith(value, '{') || json.Unmarshal(value, &m) != nil {
			return nil, &argumentError{fmt.Sprintf("argument %q must be an object whose values are strings or null", ar.Name)}
		}
	case KindObjectList:
		var list []map[string]json.RawMessage
		if !startsWith(value, '[') || json.Unmarshal(value, &list) != nil {
			return nil, &argumentError{fmt.Sprintf("argument %q must be an array of objects", ar.Name)}
		}
		for i, item := range list {
			if item == nil {
				return nil, &argumentError{fmt.Sprintf("argument %q must be an array of objects: item %d is null", ar.Name, i)}
			}
		}
	default:
		var s string
		if !startsWith(value, '"') || json.Unmarshal(value, &s) != nil {
			return nil, &argumentError{fmt.Sprintf("argument %q must be a string", ar.Name)}
		}
	}
	return value, nil
}

// checkInteger returns value, a JSON number whose value is an integer
// within the argument's Minimum and Maximum, in its canonical form: 1e2 and
// 100.0 are the integer 100, as JSON Schema counts them, and are sent as 100.
// A string, such as "5", is not a number, and a fraction, an integer beyond
// 64 bits or one outside the bounds is refused with an *argumentError.
func (ar Arg) checkInteger(value json.RawMessage) (json.RawMessage, error) {
	refused := &argumentError{fmt.Sprintf("argument %q must be an integer%s", ar.Name, ar.bounds())}
	trimmed := bytes.TrimSpace(value)
	if len(trimmed) == 0 || (trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9')) {
		return nil, refused
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if dec.Decode(&n) != nil {
		return nil, refused
	}
	i, err := n.Int64()
	if err != nil {
		r, ok := new(big.Rat).SetString(n.String())
		if !ok || !r.IsInt() || !r.Num().IsInt64() {
			return nil, refused
		}
		i = r.Num().Int64()
	}
	if (ar.Minimum != nil && i < *ar.Minimum) || (ar.Maximum != nil && i > *ar.Maximum) {
		return nil, refused
	}
	return json.RawMessage(strconv.FormatInt(i, 10)), nil
}

// bounds says, for the refusal of an integer argument, which values the
// argument's Minimum and Maximum allow; empty when it has neither.
func (ar Arg) bounds() string {
	switch {
	case ar.Minimum != nil && ar.Maximum != nil:
		return fmt.Sprintf(" from %d to %d", *ar.Minimum, *ar.Maximum)
	case ar.Minimum != nil:
		return fmt.Sprintf(" of at least %d", *ar.Minimum)
	case ar.Maximum != nil:
		return fmt.Sprintf(" of at most %d", *ar.Maximum)
	}
	return ""
}

// isNull reports whether the JSON value raw is null.
func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// startsWith reports whether the JSON value raw begins with c.
func startsWith(raw json.RawMessage, c byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == c
}

// request is the REST request of the action with args, checked by
// checkArguments, sent with authorization as its Authorization header. The
// tool's own arguments, such as confirm, are not sent.
func (a Action) request(ctx context.Context, args map[string]json.RawMessage, authorization string) (*http.Request, error) {
	inPath := map[string]bool{}
	segments := strings.Split(a.Path, "/")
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

	hasBody := a.Method == http.MethodPost || a.Method == http.MethodPut || a.Method == http.MethodPatch
	var body io.Reader
	query := url.Values{}
	fields := map[string]json.RawMessage{}
	var whole json.RawMessage
	for _, ar := range a.Args {
		value, ok := args[ar.Name]
		switch {
		case !ok || inPath[ar.Name]:
		case hasBody && ar.Body:
			whole = value
		case hasBody:
			fields[ar.Name] = value
		case a.Method == http.MethodGet:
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
			return nil, fmt.Errorf("encoding the body of %s: %w", a.Name, err)
		}
		if whole != nil {
			raw = whole
		}
		body = bytes.NewReader(raw)
	}

	r, err := http.NewRequestWithContext(ctx, a.Method, target, body)
	if err != nil {
		return nil, fmt.Errorf("making the request of %s: %w", a.Name, err)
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
func (ar Arg) addTo(query url.Values, value json.RawMessage) error {
	switch ar.Kind {
	case KindInteger:
		var n json.Number
		if err := json.Unmarshal(value, &n); err != nil {
			return fmt.Errorf("argument %q: %w", ar.Name, err)
		}
		query.Set(ar.Name, n.String())
	case KindStringList:
		var list []string
		if err := json.Unmarshal(value, &list); err != nil {
			return fmt.Errorf("argument %q: %w", ar.Name, err)
		}
		query[ar.Name] = list
	default:
		var s string
		if err := json.Unmarshal(value, &s); err != nil {
			return fmt.Errorf("argument %q: %w", ar.Name, err)
		}
		query.Set(ar.Name, s)
	}
	return nil
}
