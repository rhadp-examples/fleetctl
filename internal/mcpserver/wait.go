package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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
		"shows a desired state that has taken the change in and rests: the member never reported, or is Offline and was "+
		"not Activating an OS image when it last reported (such a member is away for the reboot), or its "+
		"report names the change of its desired state, every app's update in it is Updated, RolledBack, Failed, "+
		"Blocked, AwaitingApproval or Denied, and its OS update is one of these but Blocked. Returns the fleet with each "+
		"member's did, state, desired_release, done and updates, the updates of its OS image, as the target os, and "+
		"of its apps as {target, state, reason}; when the seconds run out first, the timeout error with "+
		"the members as reached so far, the change staying accepted. Not sent to the fleet service; without release, or "+
		"with the release the fleet already has, the call does not wait.",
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
	stateEnrolled = "Enrolled"
	stateOffline  = "Offline"
)

// restingStates are the states of an app's update in which nothing more
// happens to the app until the desired state changes or somebody acts.
// AwaitingApproval and Denied are the two of a change held back in safe
// mode: it waits for an approval, or the operator denied it.
var restingStates = map[string]bool{
	"Updated": true, "RolledBack": true, "Failed": true, "Blocked": true, "AwaitingApproval": true, "Denied": true,
}

// restingOSStates are the states of the OS update in which nothing more
// happens to the OS image until the desired state changes or somebody acts.
// Blocked is not one of them: only an app waits for a newer OS image.
var restingOSStates = map[string]bool{
	"Updated": true, "RolledBack": true, "Failed": true, "AwaitingApproval": true, "Denied": true,
}

// activatingState is the state of an OS update whose device reboots into the
// image, or checks it after the reboot: a device that is Offline with it is
// away for the update and comes back with its end, so it does not rest.
const activatingState = "Activating"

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
			out.Updates = append(out.Updates, waitUpdate{Target: targetOS, State: os.State, Reason: os.Reason})
			rests = rests && restingOSStates[os.State]
			rebooting = os.State == activatingState
		}
		for _, app := range report.Apps {
			if app.Update == nil {
				continue
			}
			out.Updates = append(out.Updates, waitUpdate{Target: app.Name, State: app.Update.State, Reason: app.Update.Reason})
			rests = rests && restingStates[app.Update.State]
		}
	}
	away := d.State == stateEnrolled || (d.State == stateOffline && !rebooting)
	out.Done = d.Desired.Change >= change && (away || rests)
	return out
}

// deviceList and fleetShow are the actions of device_list and fleet_show,
// whose REST requests a wait sends to list a fleet's members and to read the
// fleet.
var (
	deviceList = readAction("device_list")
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
// checkArguments, waits, and whether it waits at all: only an action that
// waits for a fleet's members does, and only when the call carries both
// release and wait_seconds. checkArguments leaves wait_seconds a canonical
// integer, so an error is a fault of the server, not of the call.
func (a Action) waitFor(args map[string]json.RawMessage) (seconds int64, wait bool, err error) {
	if !a.waitsForRelease {
		return 0, false, nil
	}
	raw, ok := args[waitSecondsName]
	if _, changesRelease := args["release"]; !ok || !changesRelease {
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

	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()
	seen := []waitDevice{}
	ran := func() *mcp.CallToolResult {
		ended := fmt.Sprintf("when %d s ran out", seconds)
		if ctx.Err() != nil {
			ended = "when the call ended"
		}
		return timedOut(fmt.Sprintf("%d of %d members of fleet %q, as last listed, had taken change %d in and come to rest %s; the change stays accepted",
			countDone(seen), len(seen), fleet.Name, fleet.Change, ended), seen)
	}
	for {
		devices, refusal := listMembers(waitCtx, api, authorization, fleet.Name, fleet.Change)
		if refusal != nil {
			if waitCtx.Err() != nil {
				return ran()
			}
			return unwatched(answer, refusal, fleet.Name, fleet.Change)
		}
		seen = devices
		if countDone(devices) == len(devices) {
			return waited(answer, devices)
		}
		pause := time.NewTimer(pollInterval)
		select {
		case <-waitCtx.Done():
			pause.Stop()
			return ran()
		case <-pause.C:
		}
	}
}

// listMembers lists the members of the fleet name, every page, with
// device_list's REST request to api with authorization, each as a wait for
// change returns it (listedDevice.waited). A refusal of the listing is
// returned as the tool error to return.
func listMembers(ctx context.Context, api http.Handler, authorization, name string, change int64) ([]waitDevice, *mcp.CallToolResult) {
	fleetArg, err := json.Marshal(name)
	if err != nil {
		return nil, toolError(http.StatusInternalServerError, err.Error(), "internal")
	}
	devices := []waitDevice{}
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
		for _, d := range page.Items {
			devices = append(devices, d.waited(change))
		}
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

// waited is the result of a wait that every member reached: the fleet the
// change answered, and the members.
func waited(fleet []byte, devices []waitDevice) *mcp.CallToolResult {
	body, err := json.Marshal(struct {
		Fleet   json.RawMessage `json:"fleet"`
		Devices []waitDevice    `json:"devices"`
	}{json.RawMessage(fleet), devices})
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

// unwatched is the tool error of a wait whose listing of the members failed
// after the change was accepted: the error of refusal, its message saying
// that change of the fleet name was accepted, with the fleet of answer, the
// change's answer, beside the error, so that an agent does not take the
// error for a change refused.
func unwatched(answer []byte, refusal *mcp.CallToolResult, name string, change int64) *mcp.CallToolResult {
	var envelope struct {
		Error envelopeError `json:"error"`
	}
	raw, _ := refusal.StructuredContent.(json.RawMessage)
	if json.Unmarshal(raw, &envelope) != nil || envelope.Error.Code == 0 {
		envelope.Error = envelopeError{http.StatusInternalServerError, "the members could not be listed", "internal"}
	}
	envelope.Error.Message = fmt.Sprintf("change %d of fleet %q was accepted and stays, but the wait could not list the fleet's members: %s",
		change, name, envelope.Error.Message)
	body, err := json.Marshal(struct {
		Error envelopeError   `json:"error"`
		Fleet json.RawMessage `json:"fleet"`
	}{envelope.Error, json.RawMessage(answer)})
	if err != nil {
		return toolError(http.StatusInternalServerError, fmt.Sprintf("encoding the failure of the wait: %v", err), "internal")
	}
	return toolResult(envelope.Error.Code, body)
}

// timedOut is the tool error of a wait that ended before every member had
// taken the change in and come to rest: the timeout envelope with message, and the members
// reached so far beside the error.
func timedOut(message string, devices []waitDevice) *mcp.CallToolResult {
	body, err := json.Marshal(struct {
		Error   envelopeError `json:"error"`
		Devices []waitDevice  `json:"devices"`
	}{envelopeError{timeoutCode, message, errorTypeTimeout}, devices})
	if err != nil {
		return toolError(http.StatusInternalServerError, fmt.Sprintf("encoding the timeout of the wait: %v", err), "internal")
	}
	return toolResult(timeoutCode, body)
}
