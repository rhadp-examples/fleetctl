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

	"github.com/rhadp/fleetctl/internal/apierr"
	"github.com/rhadp/fleetctl/internal/devicestate"
	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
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
	seen := []waitDevice{}
	done, err := pollUntil(ctx, deadline, func(ctx context.Context) (bool, error) {
		listed, err := listDevices(ctx, client, filter)
		if err != nil {
			return false, err
		}
		devices := make([]waitDevice, 0, len(listed))
		for _, d := range listed {
			devices = append(devices, d.waited(change))
		}
		seen = devices
		return countDone(devices) == len(devices), nil
	})
	return seen, done, err
}

// pollUntil runs pass once a second until it returns true, or until
// deadline, and returns whether it did. Each pass is given a context that
// ends at deadline: a pass that fails because deadline cut it short ends the
// wait as not done, and any other failure of a pass ends it with that error.
func pollUntil(ctx context.Context, deadline time.Time, pass func(context.Context) (bool, error)) (bool, error) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		done, err := pass(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return false, nil
			}
			return false, err
		}
		if done {
			return true, nil
		}
		pause := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			pause.Stop()
			return false, nil
		case <-pause.C:
		}
	}
}

// listDevices returns the devices filter selects, page after page.
func listDevices(ctx context.Context, client *Client, filter url.Values) ([]listedDevice, error) {
	devices := []listedDevice{}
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
		devices = append(devices, page.Items...)
		if page.NextCursor == "" {
			return devices, nil
		}
		cursor = page.NextCursor
	}
}

// readDevice returns the device did, the one device a wait for a change of
// it reads.
func readDevice(ctx context.Context, client *Client, did string) ([]listedDevice, error) {
	answer, err := client.Do(ctx, http.MethodGet, "/devices/"+url.PathEscape(did), nil, nil)
	if err != nil {
		return nil, err
	}
	var d listedDevice
	if err := remarshal(answer, &d); err != nil {
		return nil, &APIError{Code: http.StatusInternalServerError, ErrorType: apierr.TypeFor(http.StatusInternalServerError),
			Message: fmt.Sprintf("the answer to GET /devices/%s is not a device: %v", did, err)}
	}
	return []listedDevice{d}, nil
}

// metricsDevice is one device as the wait of a metrics command prints it:
// its DID, its state, whether the wait is done with it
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

// metricsWaited returns the device as the wait for change of a metrics
// command prints it. The device is done when its desired state was worked
// out under change or a later change and it is Enrolled or Offline, as it
// cannot report, or its last report names the change of its desired state,
// or a later one, and carries metrics.qm with a state of collectionStates.
// The updates of its apps and of its OS image are not looked at: switching
// the collection restarts nothing. A report that is not an object, or has no
// metrics.qm, as one of an agent that does not report its collection, is not
// done and is printed with the metrics null.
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

// waitForMetrics reads the devices a change of a metrics setting concerns
// with read once a second until each one is done by the rule of
// listedDevice.metricsWaited for change, or until deadline, as
// waitForDevices does. It returns the devices of the last whole pass, never
// nil, and whether every one of them was done.
func waitForMetrics(ctx context.Context, read func(context.Context) ([]listedDevice, error), change int64, deadline time.Time) ([]metricsDevice, bool, error) {
	seen := []metricsDevice{}
	done, err := pollUntil(ctx, deadline, func(ctx context.Context) (bool, error) {
		listed, err := read(ctx)
		if err != nil {
			return false, err
		}
		devices := make([]metricsDevice, 0, len(listed))
		all := true
		for _, d := range listed {
			m := d.metricsWaited(change)
			all = all && m.Done
			devices = append(devices, m)
		}
		seen = devices
		return all, nil
	})
	return seen, done, err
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
func printWaitTimeout(cmd *cobra.Command, message string, devices any) error {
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

// waitFlag returns the seconds of cmd's --wait, 0 when it is not given. A
// --wait that is not from 1 to 3600 is a usage error.
func waitFlag(cmd *cobra.Command) (int, error) {
	if !cmd.Flags().Changed("wait") {
		return 0, nil
	}
	seconds, _ := cmd.Flags().GetInt("wait")
	if seconds < minWaitSeconds || seconds > maxWaitSeconds {
		return 0, newClientError(ErrorTypeUsage,
			fmt.Sprintf("invalid --wait %d: want whole seconds from %d to %d", seconds, minWaitSeconds, maxWaitSeconds), nil)
	}
	return seconds, nil
}

// markPrinted returns err marked as printed, so that apikit's error printer
// skips it. apikit marks an error only while printing its own envelope for it,
// so the envelope goes to a command whose output is discarded.
func markPrinted(err error) error {
	quiet := &cobra.Command{}
	quiet.SetOut(io.Discard)
	return apikit.CLIHandleError(quiet, err)
}
