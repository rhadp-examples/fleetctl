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
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"

	"github.com/txsvc/fleetctl/internal/approvals"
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
//
// An update with force also tells each device to activate, without waiting
// for an approval, every change of its current desired state that disturbs
// it: the fleet service stores the change number of that desired state, and
// the desired state the device fetches carries force while it has that
// number (answerDesired). A change an operator denied stays denied. Forcing
// takes the permission approvals:force beside the update's own.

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

// The audit entry of a force: one for each device a forced update tells,
// on approvals/<did>/<id>,<id>,… with the ids of the changes that waited
// for an approval when the command came, approvals/<did> when none did.
const (
	auditForce         = "approval.force"
	auditForceResource = "approvals"
)

// updateMembersPage is how many members of a fleet an update reads at a
// time.
const updateMembersPage = 1000

// updateBody is the body of an update on demand: each part nil when the
// body does not name it.
type updateBody struct {
	TTLSeconds  json.RawMessage `json:"ttl_seconds"`
	WaitSeconds json.RawMessage `json:"wait_seconds"`
	Force       json.RawMessage `json:"force"`
}

// update is what the body of an update on demand asks for: the time-to-live
// of its nudges, how long it waits at most, and whether it forces.
type update struct {
	ttl, wait time.Duration
	force     bool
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
	// approvals keeps the desired states an operator forced, and audit takes
	// the entry of each force.
	approvals *approvals.Store
	audit     *auditRecorder
}

// registerUpdates adds POST /devices/:did/update, for credentials with
// devices:write, and POST /fleets/:name/update, for credentials with
// fleets:write, to the authenticated API group. Either takes approvals:force
// too when it forces.
func registerUpdates(api *echo.Group, fl *fleets.Store, broker *brokerClient, appr *approvals.Store, recorder *auditRecorder) {
	u := &updates{fleets: fl, broker: broker, approvals: appr, audit: recorder}
	api.POST("/devices/:did/update", u.updateDevice)
	api.POST("/fleets/:name/update", u.updateFleet)
}

// updateDevice serves POST /devices/:did/update: it nudges the device and
// answers what became of the nudge. With force it first stores the force of
// the device's desired state.
func (u *updates) updateDevice(c echo.Context) error {
	if err := apikit.RequirePermission(c, "devices", "write"); err != nil {
		return err
	}
	asked, err := parseUpdate(c)
	if err != nil {
		return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), errorTypeInvalidRequest)
	}
	if err := mayForce(c, asked); err != nil {
		return err
	}
	did := c.Param("did")
	_, err = u.fleets.Device(c.Request().Context(), did)
	switch {
	case errors.Is(err, fleets.ErrUnknownDevice):
		return apikit.WriteAPIErrorWithType(c, http.StatusNotFound, fmt.Sprintf("unknown device %q", did), errorTypeUnknownDevice)
	case err != nil:
		return updateReadFailed(c, err)
	}
	if asked.force {
		if err := u.force(c, []string{did}); err != nil {
			return updateReadFailed(c, err)
		}
	}
	answer := updateAnswer{Nudges: u.nudge(c.Request().Context(), []string{did}, asked.ttl, asked.wait)}
	audit.Name(c, "device.update", "devices/"+did)
	return c.JSON(http.StatusOK, answer)
}

// updateFleet serves POST /fleets/:name/update: it nudges every member of
// the fleet and answers what became of each nudge, in the order of the DIDs.
// With force it first stores the force of each member's desired state. It
// reads the members' DIDs and the change numbers of their desired states,
// not their reports.
func (u *updates) updateFleet(c echo.Context) error {
	if err := apikit.RequirePermission(c, "fleets", "write"); err != nil {
		return err
	}
	asked, err := parseUpdate(c)
	if err != nil {
		return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), errorTypeInvalidRequest)
	}
	if err := mayForce(c, asked); err != nil {
		return err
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
		page, err := u.fleets.ListDIDs(ctx, fleets.DeviceFilter{Fleet: name}, after, updateMembersPage)
		if err != nil {
			return updateReadFailed(c, err)
		}
		dids = append(dids, page...)
		if len(page) < updateMembersPage {
			break
		}
		after = page[len(page)-1]
	}
	if asked.force {
		if err := u.force(c, dids); err != nil {
			return updateReadFailed(c, err)
		}
	}
	answer := updateAnswer{Nudges: u.nudge(ctx, dids, asked.ttl, asked.wait)}
	audit.Name(c, "fleet.update", "fleets/"+name)
	return c.JSON(http.StatusOK, answer)
}

// mayForce refuses an update that forces from a credential without the
// permission approvals:force, before anything of a device is read, stored
// or sent: the refusal is of the whole update, and tells nothing.
func mayForce(c echo.Context, asked update) error {
	if !asked.force {
		return nil
	}
	return apikit.RequirePermission(c, "approvals", "force")
}

// force stores, for each of the devices dids, that the request c forces the
// desired state the device has now, all of them or none, and then records
// one audit entry for each device, beside the request's own: approval.force
// on the device and the ids of its changes that waited for an approval. A
// device that was deleted since dids were read is left out. The devices are
// not told here: the nudge that follows has each fetch its desired state,
// which carries the force.
func (u *updates) force(c echo.Context, dids []string) error {
	ctx := c.Request().Context()
	forcing := make([]approvals.Forcing, 0, len(dids))
	for _, did := range dids {
		change, err := u.fleets.DesiredChange(ctx, did)
		if errors.Is(err, fleets.ErrUnknownDevice) {
			continue
		}
		if err != nil {
			return err
		}
		forcing = append(forcing, approvals.Forcing{DID: did, Change: change})
	}
	forced, err := u.approvals.Force(ctx, forcing)
	if err != nil {
		return err
	}
	for i, ids := range forced {
		if ids == nil {
			continue
		}
		resource := auditForceResource + "/" + forcing[i].DID
		if len(ids) > 0 {
			resource += "/" + strings.Join(ids, ",")
		}
		u.audit.recordBeside(c, auditForce, resource)
	}
	return nil
}

// updateReadFailed logs err, a read or a write of the database that failed,
// and answers 500 internal.
func updateReadFailed(c echo.Context, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error("update read failed")
	return apikit.WriteAPIErrorWithType(c, http.StatusInternalServerError, "internal server error", "internal")
}

// parseUpdate reads the body of an update on demand: the time-to-live of its
// nudges, how long it waits at most, and whether it forces. A request
// without a body, or with a body that names none of them, gets the defaults
// and does not force. Its error names the field it cannot use: a time that
// is no whole number of seconds within its range, a force that is neither
// true nor false, or a field an update does not have.
func parseUpdate(c echo.Context) (update, error) {
	raw, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return update{}, fmt.Errorf("invalid body: %w", err)
	}
	var body updateBody
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := catalog.DecodeBody(bytes.NewReader(raw), &body); err != nil {
			return update{}, err
		}
	}
	ttlSeconds, err := parseSeconds("ttl_seconds", body.TTLSeconds, defaultUpdateTTLSeconds, minUpdateTTLSeconds, maxUpdateTTLSeconds)
	if err != nil {
		return update{}, err
	}
	waitSeconds, err := parseSeconds("wait_seconds", body.WaitSeconds, defaultUpdateWaitSeconds, minUpdateWaitSeconds, maxUpdateWaitSeconds)
	if err != nil {
		return update{}, err
	}
	force, err := parseForce(body.Force)
	if err != nil {
		return update{}, err
	}
	return update{
		ttl:   time.Duration(ttlSeconds) * time.Second,
		wait:  time.Duration(waitSeconds) * time.Second,
		force: force,
	}, nil
}

// maxShownValue is how many bytes of a value a refusal shows.
const maxShownValue = 64

// parseForce returns what raw holds, the value of force: false when raw is
// nil, else the JSON literal true or false as it is written. Anything else,
// null and the strings "true" and "false" included, is an error that names
// the field.
func parseForce(raw json.RawMessage) (bool, error) {
	if raw == nil {
		return false, nil
	}
	switch value := string(bytes.TrimSpace(raw)); value {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		if len(value) > maxShownValue {
			value = value[:maxShownValue] + "…"
		}
		return false, fmt.Errorf("invalid force: %s, want true or false", value)
	}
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
