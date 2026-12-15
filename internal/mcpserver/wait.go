package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rhadp/fleetctl/internal/devicestate"
)

// waitSecondsName is the name of the argument that makes a tool wait, and
// for how many seconds at most.
const waitSecondsName = "wait_seconds"

// The fewest and the most seconds a tool waits: an MCP call should not
// outlive its client's timeout.
const (
	minWaitSeconds int64 = 1
	maxWaitSeconds int64 = 300
)

// waitSecondsArg is the argument wait_seconds of a tool that can wait for a
// fleet's members.
var waitSecondsArg = Arg{
	Name:    waitSecondsName,
	Kind:    KindInteger,
	Minimum: func() *int64 { n := minWaitSeconds; return &n }(),
	Maximum: func() *int64 { n := maxWaitSeconds; return &n }(),
	Description: fmt.Sprintf("With release: wait at most this many seconds, %d to %d, until every member of the fleet "+
		"shows a desired state that has taken the change in and rests: the member never reported, or is offline and was "+
		"not activating an OS image when it last reported (such a member is away for the reboot), or its "+
		"report names the change of its desired state, every app's update in it is updated, rolled-back, failed, "+
		"blocked, awaiting-approval or denied, and its OS update is one of these but blocked. Returns the fleet with each "+
		"member's did, state, desired_release, done and updates, the updates of its OS image, as the target os, and "+
		"of its apps as {target, state, reason}; when the seconds run out first, the timeout error with "+
		"the members as reached so far, the change staying accepted. Not sent to the fleet service; without release, or "+
		"with the release the fleet already has, the call does not wait.",
		minWaitSeconds, maxWaitSeconds),
}

// metricsWaitSecondsArg is the argument wait_seconds of a tool that changes
// a metrics setting.
var metricsWaitSecondsArg = Arg{
	Name:    waitSecondsName,
	Kind:    KindInteger,
	Minimum: func() *int64 { n := minWaitSeconds; return &n }(),
	Maximum: func() *int64 { n := maxWaitSeconds; return &n }(),
	Description: fmt.Sprintf("Wait at most this many seconds, %d to %d, until every device the change concerns, the fleet's "+
		"members or the one device, is done: its desired state shows the change, and it never reported or is offline, or its "+
		"last report names the change of its desired state and its metrics collection in QM, metrics.qm, as active, inactive "+
		"or failed; the updates of its apps and of its OS image are not looked at. Returns the fleet or the device with each "+
		"device's did, state, done and metrics, the metrics.qm of its last report or null; when the seconds run out first, "+
		"the timeout error with the devices as last read, the change staying accepted. Not sent to the fleet service.",
		minWaitSeconds, maxWaitSeconds),
}

// pollInterval is how long a wait pauses between two passes over the
// members, so that it lists them at most once a second.
const pollInterval = time.Second

// waitPageLimit is the page size a wait lists the members with: the most a
// list gives, so that a pass takes as few requests as it can.
const waitPageLimit = 1000

// errorTypeTimeout is the error_type of a wait whose seconds ran out before
// every member had taken the change in and come to rest. The change itself
// stays accepted.
const errorTypeTimeout = "timeout"

// timeoutCode is the code of the timeout envelope. fleetctl's --wait prints
// 1 there, its exit code; a tool error's code is an HTTP status, as every
// other refusal of a tool has, and 504 is the one of a server that waited in
// vain for something else to be done.
const timeoutCode = http.StatusGatewayTimeout

// waitDevice is one member of a fleet as a wait returns it: its DID, its
// state, the release of its desired state (null for none), whether the wait
// is done with it (listedDevice.waited), and the update of the OS image and
// of each app of its last report that has one, never null.
type waitDevice struct {
	DID            string       `json:"did"`
	State          string       `json:"state"`
	DesiredRelease *string      `json:"desired_release"`
	Done           bool         `json:"done"`
	Updates        []waitUpdate `json:"updates"`
}

// waitUpdate is the update of the OS image or of one app of a member as a
// wait returns it: targetOS or the app's name, the state of the update, and
// why it failed or waits, null when the device gives no reason.
type waitUpdate struct {
	Target string  `json:"target"`
	State  string  `json:"state"`
	Reason *string `json:"reason"`
}

// The states of a device that reports nothing a wait could wait for: one
// that never reported, and one that is away.
const (
	stateEnrolled = "enrolled"
	stateOffline  = "offline"
)

// restingStates are the states of an app's update in which nothing more
// happens to the app until the desired state changes or somebody acts.
// AwaitingApproval and Denied are the two of a change held back in safe
// mode: it waits for an approval, or the operator denied it.
var restingStates = map[string]bool{
	"updated": true, "rolled-back": true, "failed": true, "blocked": true, "awaiting-approval": true, "denied": true,
}

// restingOSStates are the states of the OS update in which nothing more
// happens to the OS image until the desired state changes or somebody acts.
// Blocked is not one of them: only an app waits for a newer OS image.
var restingOSStates = map[string]bool{
	"updated": true, "rolled-back": true, "failed": true, "awaiting-approval": true, "denied": true,
}

// activatingState is the state of an OS update whose device reboots into the
// image, or checks it after the reboot: a device that is Offline with it is
// away for the update and comes back with its end, so it does not rest.
const activatingState = "activating"

// targetOS is the target of the OS update among a device's updates; no app
// has that name on a device that names its OS update.
const targetOS = "os"

// listedDevice is what a wait reads of a device as GET /devices lists it.
// Actual is the device's last report as the device sent it, null before the
// first.
type listedDevice struct {
	DID     string `json:"did"`
	State   string `json:"state"`
	Desired struct {
		Release *string `json:"release"`
		Change  int64   `json:"change"`
	} `json:"desired"`
	Actual json.RawMessage `json:"actual"`
}

// waited returns the device as a wait for change returns it, by the rule of
// fleetctl's --wait. The device is done when its desired state was worked
// out under change or a later change and the device rests: it is Enrolled,
// or Offline with a last report whose OS update is not activatingState, or
// its report names the change of its desired state, or a later
// one, its OS update is null or in one of restingOSStates, and every app's
// update in it is null or in one of restingStates. The OS update is the
// first of the updates. A
// report that is not of the shape of an inventory, as the fleet service
// keeps whatever a device sends, lists no updates and does not rest.
func (d listedDevice) waited(change int64) waitDevice {
	out := waitDevice{DID: d.DID, State: d.State, DesiredRelease: d.Desired.Release, Updates: []waitUpdate{}}
	var report struct {
		DesiredChange int64 `json:"desired_change"`
		OSUpdate      *struct {
			State  string  `json:"state"`
			Reason *string `json:"reason"`
		} `json:"os_update"`
		Apps []struct {
			Name   string `json:"name"`
			Update *struct {
				State  string  `json:"state"`
				Reason *string `json:"reason"`
			} `json:"update"`
		} `json:"apps"`
	}
	reported := len(d.Actual) != 0 && string(d.Actual) != "null"
	readable := reported && json.Unmarshal(d.Actual, &report) == nil
	rests := readable && report.DesiredChange >= d.Desired.Change
	rebooting := false
	if readable {
		if os := report.OSUpdate; os != nil {
			os.State = devicestate.Normalize(os.State)
			out.Updates = append(out.Updates, waitUpdate{Target: targetOS, State: os.State, Reason: os.Reason})
			rests = rests && restingOSStates[os.State]
			rebooting = os.State == activatingState
		}
		for _, app := range report.Apps {
			if app.Update == nil {
				continue
			}
			app.Update.State = devicestate.Normalize(app.Update.State)
			out.Updates = append(out.Updates, waitUpdate{Target: app.Name, State: app.Update.State, Reason: app.Update.Reason})
			rests = rests && restingStates[app.Update.State]
		}
	}
	away := d.State == stateEnrolled || (d.State == stateOffline && !rebooting)
	out.Done = d.Desired.Change >= change && (away || rests)
	return out
}

// deviceList, deviceShow, fleetList and fleetShow are the actions of
// device_list, device_show, fleet_list and fleet_show, whose REST requests a
// wait sends to list a fleet's members, to read a device, to check that the
// caller may read fleets, and to read the fleet.
var (
	deviceList = readAction("device_list")
	deviceShow = readAction("device_show")
	fleetList  = readAction("fleet_list")
	fleetShow  = readAction("fleet_show")
)

// readAction returns the action of readActions named name, which the package
// defines; it panics when there is none.
func readAction(name string) Action {
	for _, a := range readActions() {
		if a.Name == name {
			return a
		}
	}
	panic("mcpserver: no action " + name + " for a wait to send")
}

// waitFor returns the seconds a call of the action with args, checked by
// checkArguments, waits, and whether it waits at all: an action that waits
// for a fleet's members does when the call carries both release and
// wait_seconds, and one that waits for the devices a metrics setting
// concerns does when the call carries wait_seconds. checkArguments leaves
// wait_seconds a canonical integer, so an error is a fault of the server,
// not of the call.
func (a Action) waitFor(args map[string]json.RawMessage) (seconds int64, wait bool, err error) {
	raw, ok := args[waitSecondsName]
	switch {
	case !ok:
		return 0, false, nil
	case a.waitsForRelease:
		if _, changesRelease := args["release"]; !changesRelease {
			return 0, false, nil
		}
	case !a.waitsForMetrics:
		return 0, false, nil
	}
	if err := json.Unmarshal(raw, &seconds); err != nil {
		return 0, false, fmt.Errorf("the checked argument %s, %s, is not an integer: %w", waitSecondsName, raw, err)
	}
	return seconds, true, nil
}

// watchFleet reads, before a change of the fleet args name that would wait,
// what the wait reads, with the REST requests sent to api with
// authorization: the fleet, with fleet_show's, and, when the call's release
// differs from the fleet's, null and null being the same, its members, with
// device_list's for one of them. A refusal of either is returned as the
// tool's result, as the REST API gives it, before anything changes: a call
// that waits needs fleets:read and devices:read beside the permission of the
// change. It returns whether the call waits: one that leaves the release as
// it is does not.
func watchFleet(ctx context.Context, api http.Handler, authorization string, args map[string]json.RawMessage) (waits bool, refusal *mcp.CallToolResult) {
	status, body, err := fleetShow.send(ctx, api, map[string]json.RawMessage{"name": args["name"]}, authorization)
	if err != nil {
		return false, toolError(http.StatusInternalServerError, err.Error(), "internal")
	}
	if status >= http.StatusBadRequest {
		return false, toolResult(status, body)
	}
	var current struct {
		Release *string `json:"release"`
	}
	if err := json.Unmarshal(body, &current); err != nil {
		return false, toolError(http.StatusInternalServerError,
			fmt.Sprintf("the answer to GET /fleets is not a fleet: %v", err), "internal")
	}
	var requested *string
	if err := json.Unmarshal(args["release"], &requested); err != nil {
		return false, toolError(http.StatusInternalServerError,
			fmt.Sprintf("the checked argument release, %s, is not a string or null: %v", args["release"], err), "internal")
	}
	if (requested == nil && current.Release == nil) || (requested != nil && current.Release != nil && *requested == *current.Release) {
		return false, nil
	}

	status, body, err = deviceList.send(ctx, api, map[string]json.RawMessage{
		"fleet": args["name"], "limit": json.RawMessage("1"),
	}, authorization)
	if err != nil {
		return false, toolError(http.StatusInternalServerError, err.Error(), "internal")
	}
	if status >= http.StatusBadRequest {
		return false, toolResult(status, body)
	}
	return true, nil
}

// waitForFleet waits until every member of the fleet of answer, the fleet
// that a change of it answered, shows a desired state worked out under the
// change of answer or a later change and rests (listedDevice.waited); it
// lists the members with device_list's
// REST request to api, with authorization, at most once a second, for at
// most seconds. It returns the fleet and the members, each done, or, when the
// seconds run out or the call ends first, the timeout tool error with the
// members of the last whole pass. A refusal of the listing, such as of a
// credential revoked meanwhile, is returned with the fleet of answer beside
// it, and says that the change was accepted (unwatched).
func waitForFleet(ctx context.Context, api http.Handler, authorization string, answer []byte, seconds int64) *mcp.CallToolResult {
	var fleet struct {
		Name   string `json:"name"`
		Change int64  `json:"change"`
	}
	if err := json.Unmarshal(answer, &fleet); err != nil || fleet.Name == "" || fleet.Change == 0 {
		return toolError(http.StatusInternalServerError,
			"the change of the fleet was accepted, but its answer names no fleet and change to wait for", "internal")
	}

	seen := []waitDevice{}
	done, refusal := pollUntil(ctx, seconds, func(ctx context.Context) (bool, *mcp.CallToolResult) {
		devices, refusal := listMembers(ctx, api, authorization, fleet.Name, fleet.Change)
		if refusal != nil {
			return false, refusal
		}
		seen = devices
		return countDone(devices) == len(devices), nil
	})
	switch {
	case done:
		return waited("fleet", answer, seen)
	case refusal != nil:
		return unwatched("fleet", answer, refusal,
			fmt.Sprintf("change %d of fleet %q was accepted and stays, but the wait could not list the fleet's members", fleet.Change, fleet.Name))
	}
	return timedOut(fmt.Sprintf("%d of %d members of fleet %q, as last listed, had taken change %d in and come to rest %s; the change stays accepted",
		countDone(seen), len(seen), fleet.Name, fleet.Change, ended(ctx, seconds)), seen)
}

// pollUntil runs pass at most once a second, for at most seconds, until it
// returns true, and returns whether it did. Each pass is given a context
// that ends with the seconds or with ctx. A pass that is refused returns
// its refusal, which ends the wait with it, unless the seconds or ctx ended
// first: then the wait ended as one that is not done, and the refusal is
// nil.
func pollUntil(ctx context.Context, seconds int64, pass func(context.Context) (bool, *mcp.CallToolResult)) (bool, *mcp.CallToolResult) {
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()
	for {
		done, refusal := pass(waitCtx)
		if refusal != nil {
			if waitCtx.Err() != nil {
				return false, nil
			}
			return false, refusal
		}
		if done {
			return true, nil
		}
		pause := time.NewTimer(pollInterval)
		select {
		case <-waitCtx.Done():
			pause.Stop()
			return false, nil
		case <-pause.C:
		}
	}
}

// ended says when a wait of seconds within the call of ctx ended without
// being done: when the seconds ran out, or when the call ended first.
func ended(ctx context.Context, seconds int64) string {
	if ctx.Err() != nil {
		return "when the call ended"
	}
	return fmt.Sprintf("when %d s ran out", seconds)
}

// listMembers lists the members of the fleet name, every page, with
// device_list's REST request to api with authorization, each as a wait for
// change returns it (listedDevice.waited). A refusal of the listing is
// returned as the tool error to return.
func listMembers(ctx context.Context, api http.Handler, authorization, name string, change int64) ([]waitDevice, *mcp.CallToolResult) {
	listed, refusal := listFleet(ctx, api, authorization, name)
	if refusal != nil {
		return nil, refusal
	}
	devices := make([]waitDevice, 0, len(listed))
	for _, d := range listed {
		devices = append(devices, d.waited(change))
	}
	return devices, nil
}

// listFleet lists the members of the fleet name, every page, with
// device_list's REST request to api with authorization. A refusal of the
// listing is returned as the tool error to return.
func listFleet(ctx context.Context, api http.Handler, authorization, name string) ([]listedDevice, *mcp.CallToolResult) {
	fleetArg, err := json.Marshal(name)
	if err != nil {
		return nil, toolError(http.StatusInternalServerError, err.Error(), "internal")
	}
	devices := []listedDevice{}
	cursor := ""
	for {
		args := map[string]json.RawMessage{
			"fleet": fleetArg,
			"limit": json.RawMessage(strconv.Itoa(waitPageLimit)),
		}
		if cursor != "" {
			if args["cursor"], err = json.Marshal(cursor); err != nil {
				return nil, toolError(http.StatusInternalServerError, err.Error(), "internal")
			}
		}
		status, body, err := deviceList.send(ctx, api, args, authorization)
		if err != nil {
			return nil, toolError(http.StatusInternalServerError, err.Error(), "internal")
		}
		if status >= http.StatusBadRequest {
			return nil, toolResult(status, body)
		}
		var page struct {
			Items      []listedDevice `json:"items"`
			NextCursor string         `json:"next_cursor"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, toolError(http.StatusInternalServerError,
				fmt.Sprintf("the answer to GET /devices is not a page of devices: %v", err), "internal")
		}
		devices = append(devices, page.Items...)
		if page.NextCursor == "" {
			return devices, nil
		}
		cursor = page.NextCursor
	}
}

// countDone returns how many of devices are done.
func countDone(devices []waitDevice) int {
	n := 0
	for _, d := range devices {
		if d.Done {
			n++
		}
	}
	return n
}

// waited is the result of a wait that every device it waited for reached:
// the fleet or the device (key) the change answered, and the devices.
func waited(key string, answer []byte, devices any) *mcp.CallToolResult {
	body, err := json.Marshal(map[string]any{key: json.RawMessage(answer), "devices": devices})
	if err != nil {
		return toolError(http.StatusInternalServerError, fmt.Sprintf("encoding the result of the wait: %v", err), "internal")
	}
	return toolResult(http.StatusOK, body)
}

// envelopeError is the error of the error envelope, {"error": {…}}.
type envelopeError struct {
	Code      int    `json:"code"`
	Message   string `json:"message"`
	ErrorType string `json:"error_type"`
}

// unwatched is the tool error of a wait whose reading of the devices failed
// after the change was accepted: the error of refusal, its message told
// first, which says that the change was accepted, with the fleet or the
// device (key) of answer, the change's answer, beside the error, so that an
// agent does not take the error for a change refused.
func unwatched(key string, answer []byte, refusal *mcp.CallToolResult, told string) *mcp.CallToolResult {
	var envelope struct {
		Error envelopeError `json:"error"`
	}
	raw, _ := refusal.StructuredContent.(json.RawMessage)
	if json.Unmarshal(raw, &envelope) != nil || envelope.Error.Code == 0 {
		envelope.Error = envelopeError{http.StatusInternalServerError, "the members could not be listed", "internal"}
	}
	envelope.Error.Message = told + ": " + envelope.Error.Message
	body, err := json.Marshal(map[string]any{"error": envelope.Error, key: json.RawMessage(answer)})
	if err != nil {
		return toolError(http.StatusInternalServerError, fmt.Sprintf("encoding the failure of the wait: %v", err), "internal")
	}
	return toolResult(envelope.Error.Code, body)
}

// timedOut is the tool error of a wait that ended before every member had
// taken the change in and come to rest: the timeout envelope with message, and the members
// reached so far beside the error.
func timedOut(message string, devices any) *mcp.CallToolResult {
	body, err := json.Marshal(map[string]any{"error": envelopeError{timeoutCode, message, errorTypeTimeout}, "devices": devices})
	if err != nil {
		return toolError(http.StatusInternalServerError, fmt.Sprintf("encoding the timeout of the wait: %v", err), "internal")
	}
	return toolResult(timeoutCode, body)
}

// metricsDevice is one device as the wait of a metrics tool returns it: its
// DID, its state, whether the wait is done with it
// (listedDevice.metricsWaited), and the entry of the metrics collection in
// QM of its last report, null when the report has none.
type metricsDevice struct {
	DID     string          `json:"did"`
	State   string          `json:"state"`
	Done    bool            `json:"done"`
	Metrics json.RawMessage `json:"metrics"`
}

// collectionStates are the states of the metrics collection in QM in which
// a device says where its collection stands: it records, it records
// nothing, or it could not do what its desired state says.
var collectionStates = map[string]bool{"active": true, "inactive": true, "failed": true}

// metricsWaited returns the device as the wait for change of a metrics tool
// returns it, by the rule of fleetctl's --wait of the metrics commands. The
// device is done when its desired state was worked out under change or a
// later change and it is Enrolled or Offline, as it cannot report, or its
// last report names the change of its desired state, or a later one, and
// carries metrics.qm with a state of collectionStates. The updates of its
// apps and of its OS image are not looked at: switching the collection
// restarts nothing. A report that is not an object, or has no metrics.qm, as
// one of an agent that does not report its collection, is not done and is
// returned with the metrics null.
func (d listedDevice) metricsWaited(change int64) metricsDevice {
	out := metricsDevice{DID: d.DID, State: d.State, Metrics: json.RawMessage("null")}
	var report struct {
		DesiredChange int64 `json:"desired_change"`
		Metrics       *struct {
			QM json.RawMessage `json:"qm"`
		} `json:"metrics"`
	}
	stands := false
	if json.Unmarshal(d.Actual, &report) == nil && report.Metrics != nil && len(report.Metrics.QM) != 0 && string(report.Metrics.QM) != "null" {
		out.Metrics = report.Metrics.QM
		var qm struct {
			State string `json:"state"`
		}
		stands = json.Unmarshal(report.Metrics.QM, &qm) == nil && collectionStates[devicestate.Normalize(qm.State)] && report.DesiredChange >= d.Desired.Change
	}
	away := d.State == stateEnrolled || d.State == stateOffline
	out.Done = d.Desired.Change >= change && (away || stands)
	return out
}

// watchMetrics checks, before a change of a metrics setting that would
// wait, that the caller may read what the wait reads, with the REST
// requests sent to api with authorization: devices, with device_list's for
// one device, and, for a fleet's setting, fleets, with fleet_list's for one
// fleet. A refusal of either is returned as the tool's result, as the REST
// API gives it, before anything changes: a call that waits needs
// devices:read, and fleets:read for a fleet, beside the permission of the
// change. Neither request names the fleet or the device of the change, so
// that the change itself answers one that does not exist.
func watchMetrics(ctx context.Context, api http.Handler, authorization string, args map[string]json.RawMessage) *mcp.CallToolResult {
	reads := []Action{deviceList}
	if _, ok := args["fleet"]; ok {
		reads = append(reads, fleetList)
	}
	for _, read := range reads {
		status, body, err := read.send(ctx, api, map[string]json.RawMessage{"limit": json.RawMessage("1")}, authorization)
		if err != nil {
			return toolError(http.StatusInternalServerError, err.Error(), "internal")
		}
		if status >= http.StatusBadRequest {
			return toolResult(status, body)
		}
	}
	return nil
}

// waitForMetrics waits until every device a change of a metrics setting
// concerns is done (listedDevice.metricsWaited) under the change of answer,
// the fleet or the device the change answered, as the call's args say: the
// members of the fleet, listed with device_list's REST request, or the one
// device, read with device_show's, sent to api with authorization at most
// once a second, for at most seconds. It returns the fleet or the device and
// the devices, each done, or, when the seconds run out or the call ends
// first, the timeout tool error with the devices of the last whole pass. A
// refusal of a reading, such as of a credential revoked meanwhile, is
// returned with the fleet or the device of answer beside it, and says that
// the change was accepted (unwatched).
func waitForMetrics(ctx context.Context, api http.Handler, authorization string, args map[string]json.RawMessage, answer []byte, seconds int64) *mcp.CallToolResult {
	var changed struct {
		Name   string `json:"name"`
		DID    string `json:"did"`
		Change int64  `json:"change"`
	}
	key, name := "device", &changed.DID
	if _, ok := args["fleet"]; ok {
		key, name = "fleet", &changed.Name
	}
	if err := json.Unmarshal(answer, &changed); err != nil || *name == "" || changed.Change == 0 {
		return toolError(http.StatusInternalServerError,
			fmt.Sprintf("the change of the metrics of the %s was accepted, but its answer names no %s and change to wait for", key, key), "internal")
	}
	read := func(ctx context.Context) ([]listedDevice, *mcp.CallToolResult) {
		if key == "fleet" {
			return listFleet(ctx, api, authorization, *name)
		}
		return readDevice(ctx, api, authorization, *name)
	}

	seen := []metricsDevice{}
	done, refusal := pollUntil(ctx, seconds, func(ctx context.Context) (bool, *mcp.CallToolResult) {
		listed, refusal := read(ctx)
		if refusal != nil {
			return false, refusal
		}
		devices := make([]metricsDevice, 0, len(listed))
		all := true
		for _, d := range listed {
			m := d.metricsWaited(changed.Change)
			all = all && m.Done
			devices = append(devices, m)
		}
		seen = devices
		return all, nil
	})
	switch {
	case done:
		return waited(key, answer, seen)
	case refusal != nil:
		return unwatched(key, answer, refusal,
			fmt.Sprintf("change %d of the metrics of %s %q was accepted and stays, but the wait could not read the devices it concerns", changed.Change, key, *name))
	}
	n := 0
	for _, d := range seen {
		if d.Done {
			n++
		}
	}
	return timedOut(fmt.Sprintf("%d of %d devices of %s %q, as last read, had said where their metrics collection stands under change %d %s; the change stays accepted",
		n, len(seen), key, *name, changed.Change, ended(ctx, seconds)), seen)
}

// readDevice reads the device did with device_show's REST request to api
// with authorization, the one device a wait for a change of it reads. A
// refusal is returned as the tool error to return.
func readDevice(ctx context.Context, api http.Handler, authorization, did string) ([]listedDevice, *mcp.CallToolResult) {
	didArg, err := json.Marshal(did)
	if err != nil {
		return nil, toolError(http.StatusInternalServerError, err.Error(), "internal")
	}
	status, body, err := deviceShow.send(ctx, api, map[string]json.RawMessage{"did": didArg}, authorization)
	if err != nil {
		return nil, toolError(http.StatusInternalServerError, err.Error(), "internal")
	}
	if status >= http.StatusBadRequest {
		return nil, toolResult(status, body)
	}
	var d listedDevice
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, toolError(http.StatusInternalServerError,
			fmt.Sprintf("the answer to GET /devices/%s is not a device: %v", did, err), "internal")
	}
	return []listedDevice{d}, nil
}
