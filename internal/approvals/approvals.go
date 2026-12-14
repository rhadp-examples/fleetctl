package approvals

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"

	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/rhadp/fleetctl/internal/catalog"
)

// The error types of the refusals this package answers.
const (
	errorTypeInvalidRequest = "invalid-request"
	errorTypeUnknownDevice  = "unknown-device"
	errorTypeUnknownChange  = "unknown-change"
	errorTypeWrongState     = "wrong-state"
	errorTypeUnavailable    = "unavailable"
	errorTypeInternal       = "internal"
)

// approvalList names the list of held changes. A cursor carries the name of
// the list that issued it.
const approvalList = "approvals"

// adminTokenUser is who decided a change with the admin token, which
// belongs to no user; the audit log names it so too.
const adminTokenUser = "admin-token"

// Register adds the held changes and the decisions on them to the
// authenticated API group: GET /approvals, POST
// /approvals/:did/:change/approve and POST /approvals/:did/:change/deny.
// nudge tells the device did that a decision on one of its changes was
// stored, so that it fetches its desired state; nil when nothing reaches
// the devices.
func Register(api *echo.Group, store *Store, nudge func(did string)) {
	h := &handlers{store: store, nudge: nudge}
	api.GET("/approvals", h.list)
	api.POST("/approvals/:did/:change/approve", h.decide(Approved, "approval.approve"))
	api.POST("/approvals/:did/:change/deny", h.decide(Denied, "approval.deny"))
}

// handlers serves the held changes from their store.
type handlers struct {
	store *Store
	nudge func(did string)
}

// page is the answer of GET /approvals: a page of the held changes, with
// the cursor of the next page when more remain.
type page struct {
	Approvals  []Entry `json:"approvals"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

// list serves GET /approvals for credentials with approvals:read: a page of
// the pending changes of the devices' last reports, those of the device did
// alone when the query names one, in the order of their DIDs and then their
// ids, as limit and cursor ask.
func (h *handlers) list(c echo.Context) error {
	if err := apikit.RequirePermission(c, "approvals", "read"); err != nil {
		return err
	}
	params := c.QueryParams()
	q, err := catalog.ParseListQuery(params, approvalList)
	if err != nil {
		return invalidRequest(c, err)
	}
	// A cursor names the change the page before ended with, <did>/<id>;
	// neither part holds a slash.
	var afterDID, afterID string
	if q.After != "" {
		var ok bool
		if afterDID, afterID, ok = strings.Cut(q.After, "/"); !ok || afterDID == "" || afterID == "" {
			return invalidRequest(c, errors.New("invalid cursor: not a cursor the fleet service issued for this list"))
		}
	}
	entries, err := h.store.List(c.Request().Context(), params.Get("did"), afterDID, afterID, q.Limit+1)
	if err != nil {
		return failed(c, http.StatusInternalServerError, errorTypeInternal, "held changes read failed", err)
	}
	p := catalog.NewPage(approvalList, q, entries, func(e Entry) string { return e.DID + "/" + e.ID })
	return c.JSON(http.StatusOK, page{Approvals: p.Items, NextCursor: p.NextCursor})
}

// decide serves POST /approvals/:did/:change/approve and .../deny for
// credentials with approvals:write: it stores decision on the pending
// change with the caller as who made it, names the audit entry action on
// approvals/<did>/<change>, nudges the device, and answers the change as
// GET /approvals lists it. The request takes no body, or an empty object.
// The permission is checked before anything is read, so that a refusal
// tells nothing of the devices and their changes.
func (h *handlers) decide(decision, action string) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "approvals", "write"); err != nil {
			return err
		}
		if err := noBody(c); err != nil {
			return invalidRequest(c, err)
		}
		did, change := c.Param("did"), c.Param("change")
		by := adminTokenUser
		if info := apikit.GetAuthInfo(c); info != nil && info.UserID != "" {
			by = info.UserID
		}
		entry, err := h.store.Decide(c.Request().Context(), did, change, decision, by)
		switch {
		case errors.Is(err, ErrUnknownDevice):
			return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
				fmt.Sprintf("unknown device %q", did), errorTypeUnknownDevice)
		case errors.Is(err, ErrUnknownChange):
			return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
				fmt.Sprintf("unknown change %q: the device %s never listed a change of this id", change, did), errorTypeUnknownChange)
		case errors.Is(err, ErrNotPending):
			return apikit.WriteAPIErrorWithType(c, http.StatusConflict,
				fmt.Sprintf("the change %s of the device %s is over: the device's last report no longer lists it", change, did),
				errorTypeWrongState)
		case err != nil:
			return failed(c, http.StatusServiceUnavailable, errorTypeUnavailable, "decision not stored", err)
		}
		audit.Name(c, action, approvalList+"/"+entry.DID+"/"+entry.ID)
		if h.nudge != nil {
			h.nudge(entry.DID)
		}
		return c.JSON(http.StatusOK, entry)
	}
}

// noBody reads the body of a decision, which is empty or an empty JSON
// object. Its error names what it cannot use.
func noBody(c echo.Context) error {
	raw, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return fmt.Errorf("invalid body: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return catalog.DecodeBody(bytes.NewReader(raw), &struct{}{})
}

// invalidRequest answers 400 invalid-request with err's message.
func invalidRequest(c echo.Context, err error) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), errorTypeInvalidRequest)
}

// failed logs err under message and answers status with errorType, without
// the error's text.
func failed(c echo.Context, status int, errorType, message string, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error(message)
	text := "internal server error"
	if status == http.StatusServiceUnavailable {
		text = "the decision could not be stored; try again later"
	}
	return apikit.WriteAPIErrorWithType(c, status, text, errorType)
}
