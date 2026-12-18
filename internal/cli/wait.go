package cli

import (
	"context"
	"encoding/json"
	"errors"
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

// waitForDevices asks for the devices filter selects (the query of GET
// /devices), every page of them, once a second until each shows a desired
// state worked out under change or a later change and rests
// (devicestate.Listed.Waited), or until deadline. It returns the devices of the
// last whole pass, never nil, and whether every one of them was done.
//
// Every request is bounded by deadline as well as by the client's own cap, so
// the wait never outlasts deadline: a request it cuts short ends the wait as
// not done, with the devices of the pass before. A request that gets no answer
// does not end the wait (pollUntil), and is returned, unreachable, when
// deadline came before a pass got through again. Any other failure of a
// request ends the wait with that error.
func waitForDevices(ctx context.Context, client *Client, filter url.Values, change int64, deadline time.Time) (devices []devicestate.WaitDevice, done bool, unreachable *ClientError, err error) {
	seen := []devicestate.WaitDevice{}
	done, unreachable, err = pollUntil(ctx, deadline, func(ctx context.Context) (bool, error) {
		listed, err := listDevices(ctx, client, filter)
		if err != nil {
			return false, err
		}
		devices := make([]devicestate.WaitDevice, 0, len(listed))
		for _, d := range listed {
			devices = append(devices, d.Waited(change))
		}
		seen = devices
		return devicestate.CountDone(devices) == len(devices), nil
	})
	return seen, done, unreachable, err
}

// pollUntil runs pass once a second until it returns true, or until
// deadline, and returns whether it did. Each pass is given a context that
// ends at deadline: a pass that fails because deadline cut it short ends the
// wait as not done. A pass that fails because the fleet service could not be
// reached (ErrorTypeUnreachable) does not end it: a load balancer that
// refuses connections for a while, or a fleet service that restarts, is not
// the end of the rollout, whose change was accepted. The next pass comes a
// second later, and when deadline comes before one got through again,
// pollUntil returns that failure, unreachable, beside not done. Any other
// failure of a pass ends the wait with that error.
func pollUntil(ctx context.Context, deadline time.Time, pass func(context.Context) (bool, error)) (done bool, unreachable *ClientError, err error) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		done, err := pass(ctx)
		var clientErr *ClientError
		switch {
		case err == nil:
			unreachable = nil
			if done {
				return true, nil, nil
			}
		case ctx.Err() != nil:
			return false, unreachable, nil
		case errors.As(err, &clientErr) && clientErr.ErrorType == ErrorTypeUnreachable:
			unreachable = clientErr
		default:
			return false, nil, err
		}
		pause := time.NewTimer(devicestate.PollInterval)
		select {
		case <-ctx.Done():
			pause.Stop()
			return false, unreachable, nil
		case <-pause.C:
		}
	}
}

// ranOutWhile is what a wait's timeout message says, before "the change
// stays accepted", of a fleet service that could not be reached when the
// time ran out: nothing when the last pass got through.
func ranOutWhile(unreachable *ClientError) string {
	if unreachable == nil {
		return ""
	}
	return "; by then the fleet service could not be reached (" + unreachable.Message + ")"
}

// listDevices returns the devices filter selects, page after page.
func listDevices(ctx context.Context, client *Client, filter url.Values) ([]devicestate.Listed, error) {
	devices := []devicestate.Listed{}
	cursor := ""
	for {
		q := url.Values{}
		for k, v := range filter {
			q[k] = append([]string(nil), v...)
		}
		q.Set("limit", strconv.Itoa(devicestate.WaitPageLimit))
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		answer, err := client.Do(ctx, http.MethodGet, "/devices", q, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Items      []devicestate.Listed `json:"items"`
			NextCursor string               `json:"next_cursor"`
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
func readDevice(ctx context.Context, client *Client, did string) ([]devicestate.Listed, error) {
	answer, err := client.Do(ctx, http.MethodGet, "/devices/"+url.PathEscape(did), nil, nil)
	if err != nil {
		return nil, err
	}
	var d devicestate.Listed
	if err := remarshal(answer, &d); err != nil {
		return nil, &APIError{Code: http.StatusInternalServerError, ErrorType: apierr.TypeFor(http.StatusInternalServerError),
			Message: fmt.Sprintf("the answer to GET /devices/%s is not a device: %v", did, err)}
	}
	return []devicestate.Listed{d}, nil
}

// waitForMetrics reads the devices a change of a metrics setting concerns
// with read once a second until each one is done by the rule of
// devicestate.Listed.MetricsWaited for change, or until deadline, as
// waitForDevices does. It returns the devices of the last whole pass, never
// nil, whether every one of them was done, and, as waitForDevices does, the
// failure of a fleet service that could not be reached when deadline came.
func waitForMetrics(ctx context.Context, read func(context.Context) ([]devicestate.Listed, error), change int64, deadline time.Time) (devices []devicestate.MetricsDevice, done bool, unreachable *ClientError, err error) {
	seen := []devicestate.MetricsDevice{}
	done, unreachable, err = pollUntil(ctx, deadline, func(ctx context.Context) (bool, error) {
		listed, err := read(ctx)
		if err != nil {
			return false, err
		}
		devices := make([]devicestate.MetricsDevice, 0, len(listed))
		all := true
		for _, d := range listed {
			m := d.MetricsWaited(change)
			all = all && m.Done
			devices = append(devices, m)
		}
		seen = devices
		return all, nil
	})
	return seen, done, unreachable, err
}

// remarshal decodes v, a decoded JSON value, into out.
func remarshal(v any, out any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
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
