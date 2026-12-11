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
		"shows a desired state that has taken the change in, and return the fleet with each member's did, state, "+
		"desired_release and done; when the seconds run out first, the timeout error with the members as reached so "+
		"far, the change staying accepted. Not sent to the fleet service; without release, the call does not wait.",
		minWaitSeconds, maxWaitSeconds),
}

// pollInterval is how long a wait pauses between two passes over the
// members, so that it lists them at most once a second.
const pollInterval = time.Second

// waitPageLimit is the page size a wait lists the members with: the most a
// list gives, so that a pass takes as few requests as it can.
const waitPageLimit = 1000

// errorTypeTimeout is the error_type of a wait whose seconds ran out before
// every member had taken the change in. The change itself stays accepted.
const errorTypeTimeout = "timeout"

// timeoutCode is the code of the timeout envelope. fleetctl's --wait prints
// 1 there, its exit code; a tool error's code is an HTTP status, as every
// other refusal of a tool has, and 504 is the one of a server that waited in
// vain for something else to be done.
const timeoutCode = http.StatusGatewayTimeout

// waitDevice is one member of a fleet as a wait returns it: its DID, its
// state, the release of its desired state (null for none), and whether its
// desired state has taken the change in.
type waitDevice struct {
	DID            string  `json:"did"`
	State          string  `json:"state"`
	DesiredRelease *string `json:"desired_release"`
	Done           bool    `json:"done"`
}

// deviceList is the action of device_list, whose REST request a wait sends
// to list a fleet's members.
var deviceList = func() Action {
	for _, a := range readActions() {
		if a.Name == "device_list" {
			return a
		}
	}
	panic("mcpserver: no action device_list to list a fleet's members with")
}()

// waitFor returns the seconds a call of the action with args, checked by
// checkArguments, waits, and whether it waits at all: only an action that
// waits for a fleet's members does, and only when the call carries both
// release and wait_seconds.
func (a Action) waitFor(args map[string]json.RawMessage) (int64, bool) {
	if !a.waitsForRelease {
		return 0, false
	}
	raw, ok := args[waitSecondsName]
	if _, changesRelease := args["release"]; !ok || !changesRelease {
		return 0, false
	}
	var seconds int64
	return seconds, json.Unmarshal(raw, &seconds) == nil
}

// waitForFleet waits until every member of the fleet of answer, the fleet
// that a change of it answered, shows a desired state worked out under the
// change of answer or a later change; it lists the members with device_list's
// REST request to api, with authorization, at most once a second, for at
// most seconds. It returns the fleet and the members, each done, or, when the
// seconds run out or the call ends first, the timeout tool error with the
// members of the last whole pass; a refusal of the listing is returned as it
// is.
func waitForFleet(ctx context.Context, api http.Handler, authorization string, answer []byte, seconds int64) *mcp.CallToolResult {
	var fleet struct {
		Name   string `json:"name"`
		Change int64  `json:"change"`
	}
	if err := json.Unmarshal(answer, &fleet); err != nil || fleet.Name == "" || fleet.Change == 0 {
		return toolError(http.StatusInternalServerError, "the answer to the change of the fleet names no fleet and change to wait for", "internal")
	}

	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()
	seen := []waitDevice{}
	ran := func() *mcp.CallToolResult {
		ended := fmt.Sprintf("when %d s ran out", seconds)
		if ctx.Err() != nil {
			ended = "when the call ended"
		}
		return timedOut(fmt.Sprintf("%d of %d members of fleet %q, as last listed, had taken change %d in %s; the change stays accepted",
			countDone(seen), len(seen), fleet.Name, fleet.Change, ended), seen)
	}
	for {
		devices, refusal := listMembers(waitCtx, api, authorization, fleet.Name, fleet.Change)
		if refusal != nil {
			if waitCtx.Err() != nil {
				return ran()
			}
			return refusal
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
// device_list's REST request to api with authorization, each as a wait
// returns it, done when its desired state's change has reached change. A
// refusal of the listing is returned as the tool error to return.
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
			Items []struct {
				DID     string `json:"did"`
				State   string `json:"state"`
				Desired struct {
					Release *string `json:"release"`
					Change  int64   `json:"change"`
				} `json:"desired"`
			} `json:"items"`
			NextCursor string `json:"next_cursor"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, toolError(http.StatusInternalServerError,
				fmt.Sprintf("the answer to GET /devices is not a page of devices: %v", err), "internal")
		}
		for _, d := range page.Items {
			devices = append(devices, waitDevice{
				DID: d.DID, State: d.State, DesiredRelease: d.Desired.Release, Done: d.Desired.Change >= change,
			})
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

// timedOut is the tool error of a wait that ended before every member had
// taken the change in: the timeout envelope with message, and the members
// reached so far beside the error.
func timedOut(message string, devices []waitDevice) *mcp.CallToolResult {
	type envelopeError struct {
		Code      int    `json:"code"`
		Message   string `json:"message"`
		ErrorType string `json:"error_type"`
	}
	body, err := json.Marshal(struct {
		Error   envelopeError `json:"error"`
		Devices []waitDevice  `json:"devices"`
	}{envelopeError{timeoutCode, message, errorTypeTimeout}, devices})
	if err != nil {
		return toolError(http.StatusInternalServerError, fmt.Sprintf("encoding the timeout of the wait: %v", err), "internal")
	}
	return toolResult(timeoutCode, body)
}
