package fleetd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"

	"github.com/txsvc/fleetctl/internal/audit"
	"github.com/txsvc/fleetctl/internal/catalog"
	"github.com/txsvc/fleetctl/internal/fleets"
	"github.com/txsvc/fleetctl/internal/uplink"
)

// An update on demand: an operator has the fleet service nudge one device,
// or every member of a fleet, now, and is answered what became of each
// nudge. The nudge is the one a change of a device's desired state sends,
// with the time-to-live the operator gives, and the device's response to it
// is the acknowledgement. Nothing of a device is changed by it.

// The time-to-live of an update's nudges and the longest an update waits for
// their responses, in seconds: what a request gets that does not say, and
// the least and the most it may say.
const (
	defaultUpdateTTLSeconds  = 300
	minUpdateTTLSeconds      = 1
	maxUpdateTTLSeconds      = 86400
	defaultUpdateWaitSeconds = 10
	minUpdateWaitSeconds     = 1
	maxUpdateWaitSeconds     = 300
)

// What became of a nudge when the update that sent it answers.
const (
	// nudgeAcknowledged: the device's response arrived within the nudge's
	// time-to-live.
	nudgeAcknowledged = "Acknowledged"
	// nudgeSent: the wait ended first; the nudge is on its way, or with the
	// device, and may still be acknowledged.
	nudgeSent = "Sent"
	// nudgeExpired: the time-to-live ended without a response, or the nudge
	// never left: the fleet service is not connected to the broker, or the
	// broker did not take it.
	nudgeExpired = "Expired"
)

// The error types of an update's refusals, which are those of the fleets'
// and the devices' own routes in internal/fleets.
const (
	errorTypeInvalidRequest = "invalid-request"
	errorTypeUnknownDevice  = "unknown-device"
	errorTypeUnknownFleet   = "unknown-fleet"
)

// updateMembersPage is how many members of a fleet an update reads at a
// time.
const updateMembersPage = 1000

// updateBody is the body of an update on demand: each part nil when the
// body does not name it.
type updateBody struct {
	TTLSeconds  json.RawMessage `json:"ttl_seconds"`
	WaitSeconds json.RawMessage `json:"wait_seconds"`
}

// nudgeOutcome is one device of an update's answer, with what became of its
// nudge.
type nudgeOutcome struct {
	DID   string `json:"did"`
	State string `json:"state"`
}

// updateAnswer is the answer of an update on demand: the devices it nudged,
// in the order of their DIDs.
type updateAnswer struct {
	Nudges []nudgeOutcome `json:"nudges"`
}

// updates serves the updates on demand. broker is the connection to the
// broker, nil for a fleet service without one, which is as far from its
// devices as one whose broker is away: every nudge is expired at once.
type updates struct {
	fleets *fleets.Store
	broker *brokerClient
}

// registerUpdates adds POST /devices/:did/update, for credentials with
// devices:write, and POST /fleets/:name/update, for credentials with
// fleets:write, to the authenticated API group.
func registerUpdates(api *echo.Group, fl *fleets.Store, broker *brokerClient) {
	u := &updates{fleets: fl, broker: broker}
	api.POST("/devices/:did/update", u.updateDevice)
	api.POST("/fleets/:name/update", u.updateFleet)
}

// updateDevice serves POST /devices/:did/update: it nudges the device and
// answers what became of the nudge.
func (u *updates) updateDevice(c echo.Context) error {
	if err := apikit.RequirePermission(c, "devices", "write"); err != nil {
		return err
	}
	ttl, wait, err := parseUpdate(c)
	if err != nil {
		return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), errorTypeInvalidRequest)
	}
	did := c.Param("did")
	_, err = u.fleets.Device(c.Request().Context(), did)
	switch {
	case errors.Is(err, fleets.ErrUnknownDevice):
		return apikit.WriteAPIErrorWithType(c, http.StatusNotFound, fmt.Sprintf("unknown device %q", did), errorTypeUnknownDevice)
	case err != nil:
		return updateReadFailed(c, err)
	}
	answer := updateAnswer{Nudges: u.nudge(c.Request().Context(), []string{did}, ttl, wait)}
	audit.Name(c, "device.update", "devices/"+did)
	return c.JSON(http.StatusOK, answer)
}

// updateFleet serves POST /fleets/:name/update: it nudges every member of
// the fleet and answers what became of each nudge, in the order of the DIDs.
func (u *updates) updateFleet(c echo.Context) error {
	if err := apikit.RequirePermission(c, "fleets", "write"); err != nil {
		return err
	}
	ttl, wait, err := parseUpdate(c)
	if err != nil {
		return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), errorTypeInvalidRequest)
	}
	name := c.Param("name")
	ctx := c.Request().Context()
	_, err = u.fleets.Fleet(ctx, name)
	switch {
	case errors.Is(err, fleets.ErrUnknownFleet):
		return apikit.WriteAPIErrorWithType(c, http.StatusNotFound, fmt.Sprintf("unknown fleet %q", name), errorTypeUnknownFleet)
	case err != nil:
		return updateReadFailed(c, err)
	}
	dids := []string{}
	for after := ""; ; {
		page, err := u.fleets.ListDevices(ctx, fleets.DeviceFilter{Fleet: name}, after, updateMembersPage)
		if err != nil {
			return updateReadFailed(c, err)
		}
		for _, d := range page {
			dids = append(dids, d.DID)
		}
		if len(page) < updateMembersPage {
			break
		}
		after = page[len(page)-1].DID
	}
	answer := updateAnswer{Nudges: u.nudge(ctx, dids, ttl, wait)}
	audit.Name(c, "fleet.update", "fleets/"+name)
	return c.JSON(http.StatusOK, answer)
}

// updateReadFailed logs err, a read of the database that failed, and answers
// 500 internal.
func updateReadFailed(c echo.Context, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error("update read failed")
	return apikit.WriteAPIErrorWithType(c, http.StatusInternalServerError, "internal server error", "internal")
}

// parseUpdate reads the body of an update on demand: the time-to-live of its
// nudges and how long it waits at most. A request without a body, or with a
// body that names neither, gets the defaults. Its error names the field it
// cannot use: a time that is no whole number of seconds within its range, or
// a field an update does not have.
func parseUpdate(c echo.Context) (ttl, wait time.Duration, err error) {
	raw, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid body: %w", err)
	}
	var body updateBody
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := catalog.DecodeBody(bytes.NewReader(raw), &body); err != nil {
			return 0, 0, err
		}
	}
	ttlSeconds, err := parseSeconds("ttl_seconds", body.TTLSeconds, defaultUpdateTTLSeconds, minUpdateTTLSeconds, maxUpdateTTLSeconds)
	if err != nil {
		return 0, 0, err
	}
	waitSeconds, err := parseSeconds("wait_seconds", body.WaitSeconds, defaultUpdateWaitSeconds, minUpdateWaitSeconds, maxUpdateWaitSeconds)
	if err != nil {
		return 0, 0, err
	}
	return time.Duration(ttlSeconds) * time.Second, time.Duration(waitSeconds) * time.Second, nil
}

// parseSeconds returns the seconds raw holds, the value of field: unset when
// raw is nil, else a JSON number written as an integer from least to most.
func parseSeconds(field string, raw json.RawMessage, unset, least, most int64) (int64, error) {
	if raw == nil {
		return unset, nil
	}
	seconds, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	if err != nil || seconds < least || seconds > most {
		return 0, fmt.Errorf("invalid %s: %s, want a whole number of seconds from %d to %d", field, bytes.TrimSpace(raw), least, most)
	}
	return seconds, nil
}

// nudge sends each of the devices dids a nudge that lives ttl and waits for
// their responses: until every nudge is acknowledged or expired, for wait at
// most, and no longer than ctx lives. It returns what became of each nudge,
// in the order of dids. A nudge that did not leave, because the fleet
// service is not connected to the broker or the broker did not take it, is
// expired at once; one that is neither acknowledged nor expired when the
// wait ends is sent, and its response, which may still come, is taken and
// tells nobody.
func (u *updates) nudge(ctx context.Context, dids []string, ttl, wait time.Duration) []nudgeOutcome {
	outcomes := make([]nudgeOutcome, len(dids))
	// settled tells of a nudge that is acknowledged, or that the broker did
	// not take: its place in dids and which of the two.
	type settled struct {
		at           int
		acknowledged bool
	}
	results := make(chan settled, len(dids))
	stop := make(chan struct{})
	defer close(stop)

	waiting := map[int]uuid.UUID{}
	for i, did := range dids {
		outcomes[i] = nudgeOutcome{DID: did, State: nudgeExpired}
		if u.broker == nil {
			continue
		}
		id, answered, sent := u.broker.nudge(did, ttl, true)
		if !sent {
			continue
		}
		waiting[i] = id
		go func(at int, answered <-chan uplink.Message) {
			select {
			case _, acknowledged := <-answered:
				results <- settled{at, acknowledged}
			case <-stop:
			}
		}(i, answered)
	}
	if len(waiting) == 0 {
		return outcomes
	}

	expired := time.NewTimer(ttl)
	defer expired.Stop()
	// A wait that is no shorter than the time-to-live never ends first: the
	// answer then holds no nudge that is merely sent.
	var waited <-chan time.Time
	if wait < ttl {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		waited = timer.C
	}
	settle := func(s settled) {
		if s.acknowledged {
			outcomes[s.at].State = nudgeAcknowledged
		}
		delete(waiting, s.at)
	}
	// ended gives every nudge that is still waited for the state unsettled,
	// after those whose response arrived with the end itself.
	ended := func(unsettled string) []nudgeOutcome {
		for {
			select {
			case s := <-results:
				settle(s)
				continue
			default:
			}
			break
		}
		for at := range waiting {
			outcomes[at].State = unsettled
		}
		return outcomes
	}
	for len(waiting) > 0 {
		select {
		case s := <-results:
			settle(s)
		case <-expired.C:
			outcomes := ended(nudgeExpired)
			// The responses that come from now on are to nudges that have
			// expired.
			for _, id := range waiting {
				u.broker.nudges.forget(id)
			}
			return outcomes
		case <-waited:
			return ended(nudgeSent)
		case <-ctx.Done():
			// Nobody reads the answer; the nudges stay on their way.
			return ended(nudgeSent)
		}
	}
	return outcomes
}
