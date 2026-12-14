package enrollment

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
)

// The error types of an operator's decisions.
const (
	errorTypeUnknownEnrollment = "unknown-enrollment"
	errorTypeUnknownDeviceType = "unknown-device-type"
)

// requestList is the name of the list of enrollment requests, which its
// cursors carry.
const requestList = "enrollments"

// RegisterDecisions adds the operator's routes of the enrollment requests to
// api, the fleet service's API group, whose routes run behind apikit's
// authentication: the list, and the approval, denial and reopening of one
// request.
func RegisterDecisions(api *echo.Group, store *Store) {
	h := &handlers{store: store}
	api.GET("/enrollments", h.listRequests)
	api.POST("/enrollments/:did/approve", h.approve)
	api.POST("/enrollments/:did/deny", h.deny)
	api.POST("/enrollments/:did/reopen", h.reopen)
}

// approveBody is the body of POST /enrollments/:did/approve, which may be
// left out: the labels the device is added with.
type approveBody struct {
	Labels map[string]string `json:"labels"`
}

// denyBody is the body of POST /enrollments/:did/deny: why the request is
// rejected.
type denyBody struct {
	Reason string `json:"reason"`
}

// listRequests serves GET /enrollments for credentials with
// enrollments:read: a page of the enrollment requests newest first, as limit
// and cursor ask, only those in the state the query parameter state names
// when it is given.
func (h *handlers) listRequests(c echo.Context) error {
	if err := apikit.RequirePermission(c, "enrollments", "read"); err != nil {
		return err
	}
	q, err := catalog.ParseListQuery(c.QueryParams(), requestList)
	if err != nil {
		return invalidRequest(c, err)
	}
	state := c.QueryParam("state")
	if c.QueryParams().Has("state") && state != StatePending && state != StateApproved && state != StateRejected {
		return invalidRequest(c, fmt.Errorf("invalid state: %q is not %s, %s or %s", state, StatePending, StateApproved, StateRejected))
	}
	requests, err := h.store.ListRequests(c.Request().Context(), state, q.After, q.Limit+1)
	if errors.Is(err, ErrInvalidCursor) {
		return invalidRequest(c, err)
	}
	if err != nil {
		return readFailed(c, err)
	}
	return c.JSON(http.StatusOK, catalog.NewPage(requestList, q, requests, RequestListKey))
}

// approve serves POST /enrollments/:did/approve for credentials with
// enrollments:write: it has the device's certificate issued, adds the device
// with the labels of the body and sets the request Approved, and answers 200
// with the DID and the state.
func (h *handlers) approve(c echo.Context) error {
	if err := apikit.RequirePermission(c, "enrollments", "write"); err != nil {
		return err
	}
	var body approveBody
	if err := decodeOptionalBody(c, &body); err != nil {
		return invalidRequest(c, err)
	}
	did := c.Param("did")
	r, err := h.store.Approve(c.Request().Context(), did, body.Labels)
	switch {
	case errors.Is(err, fleets.ErrInvalidDevice):
		return invalidRequest(c, err)
	case errors.Is(err, catalog.ErrUnknownDeviceType):
		return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
			fmt.Sprintf("unknown device type %q: create it, then approve the enrollment request of %s again", h.requestType(c, did), did),
			errorTypeUnknownDeviceType)
	case errors.Is(err, ErrSignerUnavailable):
		return signerUnavailable(c, err)
	case errors.Is(err, fleets.ErrDeviceExists):
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict,
			fmt.Sprintf("did %s has a device already", did), errorTypeDIDInUse)
	case err != nil:
		return decisionFailed(c, did, "approved", StatePending, err)
	}
	audit.Name(c, "enrollment.approve", requestList+"/"+did)
	return c.JSON(http.StatusOK, decisionAnswer{DID: r.DID, State: r.State})
}

// deny serves POST /enrollments/:did/deny for credentials with
// enrollments:write: it rejects the request with the reason of the body and
// answers 200 with the DID, the state and the reason.
func (h *handlers) deny(c echo.Context) error {
	if err := apikit.RequirePermission(c, "enrollments", "write"); err != nil {
		return err
	}
	var body denyBody
	if err := decodeOptionalBody(c, &body); err != nil {
		return invalidRequest(c, err)
	}
	did := c.Param("did")
	r, err := h.store.Deny(c.Request().Context(), did, body.Reason)
	if errors.Is(err, ErrInvalidReason) {
		return invalidRequest(c, err)
	}
	if err != nil {
		return decisionFailed(c, did, "denied", StatePending, err)
	}
	audit.Name(c, "enrollment.deny", requestList+"/"+did)
	return c.JSON(http.StatusOK, decisionAnswer{DID: r.DID, State: r.State, Reason: r.Reason})
}

// reopen serves POST /enrollments/:did/reopen for credentials with
// enrollments:write: it sets a Rejected request back to Pending and answers
// 200 with the DID and the state. A body is not read.
func (h *handlers) reopen(c echo.Context) error {
	if err := apikit.RequirePermission(c, "enrollments", "write"); err != nil {
		return err
	}
	did := c.Param("did")
	r, err := h.store.Reopen(c.Request().Context(), did)
	if err != nil {
		return decisionFailed(c, did, "reopened", StateRejected, err)
	}
	audit.Name(c, "enrollment.reopen", requestList+"/"+did)
	return c.JSON(http.StatusOK, decisionAnswer{DID: r.DID, State: r.State})
}

// decisionAnswer is the answer to a decision: the DID, the state the request
// is in now, and the reason when it is Rejected.
type decisionAnswer struct {
	DID    string  `json:"did"`
	State  string  `json:"state"`
	Reason *string `json:"reason,omitempty"`
}

// requestType returns the device type the enrollment request of did names,
// for a message, or the empty string when it cannot be read.
func (h *handlers) requestType(c echo.Context, did string) string {
	r, err := h.store.Request(c.Request().Context(), did)
	if err != nil {
		return ""
	}
	return r.DeviceType
}

// decodeOptionalBody decodes the request's body into v as catalog.DecodeBody
// does, and leaves v as it is when the body is empty. Its error names the
// field it cannot use.
func decodeOptionalBody(c echo.Context, v any) error {
	raw, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return fmt.Errorf("invalid body: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return catalog.DecodeBody(bytes.NewReader(raw), v)
}

// decisionFailed answers the error err of a decision on the request of did,
// which a request in state want can take: 404 unknown-enrollment for a DID
// with no request, 409 wrong-state naming the state the request is in, and
// 503 unavailable for a change that could not be written.
func decisionFailed(c echo.Context, did, verb, want string, err error) error {
	var wrong *RequestStateError
	switch {
	case errors.Is(err, ErrUnknownRequest):
		return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
			fmt.Sprintf("unknown enrollment request %q: no enrollment request has this did", did), errorTypeUnknownEnrollment)
	case errors.As(err, &wrong):
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict,
			fmt.Sprintf("the enrollment request of %s is %s; only a %s request can be %s", did, wrong.State, want, verb),
			errorTypeWrongState)
	}
	return writeFailed(c, err)
}

// signerUnavailable logs err, a signer that could not issue, and answers 503
// unavailable, with the signer's reason when it refused with one.
func signerUnavailable(c echo.Context, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error("device certificate not issued")
	why := "the signer is not configured, cannot read the CA or did not answer in time"
	var refused *SignerRefusedError
	if errors.As(err, &refused) && refused.Reason != "" {
		why = refused.Reason
	}
	return apikit.WriteAPIErrorWithType(c, http.StatusServiceUnavailable,
		"the device certificate could not be issued: "+why+"; the request stays Pending, try again later",
		errorTypeUnavailable)
}
