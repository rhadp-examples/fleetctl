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
// waited for had taken the change in. The change itself stays accepted.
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
// release of its desired state (null for none), and whether its desired state
// has taken the change in.
type waitDevice struct {
	DID            string  `json:"did"`
	State          string  `json:"state"`
	DesiredRelease *string `json:"desired_release"`
	Done           bool    `json:"done"`
}

// waitForDevices asks for the devices filter selects (the query of GET
// /devices), every page of them, once a second until each shows a desired
// state worked out under change or a later change, or until deadline. It
// returns the devices of the last whole pass, never nil, and whether every one
// of them was done.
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
// a wait prints it, done when its desired state's change has reached change.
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
		if err := remarshal(answer, &page); err != nil {
			return nil, &APIError{Code: http.StatusInternalServerError, ErrorType: apierr.TypeFor(http.StatusInternalServerError),
				Message: fmt.Sprintf("the answer to GET /devices is not a page of devices: %v", err)}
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
