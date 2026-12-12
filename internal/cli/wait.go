package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/apierr"
)

// ErrorTypeTimeout is a --wait whose seconds ran out before every device it
// waited for had taken the change in and come to rest. The change itself
// stays accepted.
const ErrorTypeTimeout = "timeout"

// timeoutCode is the code of the timeout envelope, and fleetctl's exit code
// for it.
const timeoutCode = 1

// pollInterval is how long a wait pauses between two passes over the devices.
const pollInterval = time.Second

// waitPageLimit is the page size a wait asks for: the most a list gives, so
// that a pass takes as few requests as it can.
const waitPageLimit = 1000

// waitDevice is one device as a wait prints it: its DID, its state, the
// release of its desired state (null for none), whether the wait is done with
// it (listedDevice.waited), and the update of the OS image and of each app
// of its last report that has one, never null.
type waitDevice struct {
	DID            string       `json:"did"`
	State          string       `json:"state"`
	DesiredRelease *string      `json:"desired_release"`
	Done           bool         `json:"done"`
	Updates        []waitUpdate `json:"updates"`
}

// waitUpdate is the update of the OS image or of one app of a device as a
// wait prints it: targetOS or the app's name, the state of the update, and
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

// waited returns the device as a wait for change prints it. The device is
// done when its desired state was worked out under change or a later change
// and the device rests: it is Enrolled, or Offline with a last report whose
// OS update is not activatingState, or its report names the change of its
// desired state, or a later one, its OS update is null or in one of
// restingOSStates, and every app's update in it is null or in one of
// restingStates. The OS update is the first of the updates. A report that is
// not of the shape of an inventory, as the fleet service keeps whatever a
// device sends, lists no updates and does not rest.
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

// waitForDevices asks for the devices filter selects (the query of GET
// /devices), every page of them, once a second until each shows a desired
// state worked out under change or a later change and rests
// (listedDevice.waited), or until deadline. It returns the devices of the
// last whole pass, never nil, and whether every one of them was done.
//
// Every request is bounded by deadline as well as by the client's own cap, so
// the wait never outlasts deadline: a request it cuts short ends the wait as
// not done, with the devices of the pass before. Any other failure of a
// request ends the wait with that error.
func waitForDevices(ctx context.Context, client *Client, filter url.Values, change int64, deadline time.Time) ([]waitDevice, bool, error) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	seen := []waitDevice{}
	for {
		devices, err := listWaitDevices(ctx, client, filter, change)
		if err != nil {
			if ctx.Err() != nil {
				return seen, false, nil
			}
			return seen, false, err
		}
		seen = devices
		if countDone(devices) == len(devices) {
			return devices, true, nil
		}
		pause := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			pause.Stop()
			return seen, false, nil
		case <-pause.C:
		}
	}
}

// listWaitDevices returns the devices filter selects, page after page, each as
// a wait for change prints it (listedDevice.waited).
func listWaitDevices(ctx context.Context, client *Client, filter url.Values, change int64) ([]waitDevice, error) {
	devices := []waitDevice{}
	cursor := ""
	for {
		q := url.Values{}
		for k, v := range filter {
			q[k] = append([]string(nil), v...)
		}
		q.Set("limit", strconv.Itoa(waitPageLimit))
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		answer, err := client.Do(ctx, http.MethodGet, "/devices", q, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Items      []listedDevice `json:"items"`
			NextCursor string         `json:"next_cursor"`
		}
		if err := remarshal(answer, &page); err != nil {
			return nil, &APIError{Code: http.StatusInternalServerError, ErrorType: apierr.TypeFor(http.StatusInternalServerError),
				Message: fmt.Sprintf("the answer to GET /devices is not a page of devices: %v", err)}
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

// remarshal decodes v, a decoded JSON value, into out.
func remarshal(v any, out any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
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

// printWaitTimeout prints the timeout envelope of a wait whose time ran out,
// with message and the devices reached so far beside the error, as one JSON
// value on cmd's stdout. It returns an error whose exit code is 1 and which
// apikit's error printer does not print a second time.
func printWaitTimeout(cmd *cobra.Command, message string, devices []waitDevice) error {
	envelope := map[string]any{
		"error": map[string]any{
			"code":       timeoutCode,
			"message":    message,
			"error_type": ErrorTypeTimeout,
		},
		"devices": devices,
	}
	if err := apikit.CLIPrintResult(cmd, envelope); err != nil {
		return err
	}
	return markPrinted(apikit.NewCLIError(timeoutCode, message))
}

// markPrinted returns err marked as printed, so that apikit's error printer
// skips it. apikit marks an error only while printing its own envelope for it,
// so the envelope goes to a command whose output is discarded.
func markPrinted(err error) error {
	quiet := &cobra.Command{}
	quiet.SetOut(io.Discard)
	return apikit.CLIHandleError(quiet, err)
}
