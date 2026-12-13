package fleets

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/audit"
	"github.com/txsvc/fleetctl/internal/catalog"
)

// errorTypeUnknownDevice is the error type of a request under a DID no
// device has, or under a value that is not a DID.
const errorTypeUnknownDevice = "unknown-device"

// registerDevices adds the devices' routes to api. No route adds a device:
// AddDevice does, when an enrollment is approved.
func registerDevices(api *echo.Group, h *handlers) {
	api.GET("/devices", h.listDevices)
	api.GET("/devices/:did", h.showDevice)
	api.PATCH("/devices/:did/labels", h.labelDevice)
	api.PUT("/devices/:did/override", h.setOverride)
	api.DELETE("/devices/:did/override", h.clearOverride)
	api.PUT("/devices/:did/metrics", h.setMetricsOverride)
	api.DELETE("/devices/:did/metrics", h.clearMetricsOverride)
	api.DELETE("/devices/:did", h.deleteDevice)
}

// overrideBody is the body of PUT /devices/:did/override: the release and
// the update mode of the override, each nil when it was not given and
// "null" when it was given as null, which sets no such part.
type overrideBody struct {
	Release    json.RawMessage `json:"release"`
	UpdateMode json.RawMessage `json:"update_mode"`
}

// showDevice serves GET /devices/:did for credentials with devices:read.
func (h *handlers) showDevice(c echo.Context) error {
	if err := apikit.RequirePermission(c, "devices", "read"); err != nil {
		return err
	}
	did := c.Param("did")
	if !validDID(did) {
		return unknownDevice(c, did)
	}
	d, err := h.store.Device(c.Request().Context(), did)
	if errors.Is(err, ErrUnknownDevice) {
		return unknownDevice(c, did)
	}
	if err != nil {
		return readFailed(c, err)
	}
	return c.JSON(http.StatusOK, d)
}

// labelDevice serves PATCH /devices/:did/labels for credentials with
// devices:write: the body is a JSON object whose keys are labels, each with
// a string to set it to or null to remove it. It changes the labels the body
// names, all or none, and answers the device with 200 and the number of the
// change.
func (h *handlers) labelDevice(c echo.Context) error {
	if err := apikit.RequirePermission(c, "devices", "write"); err != nil {
		return err
	}
	did := c.Param("did")
	if !validDID(did) {
		return unknownDevice(c, did)
	}
	var body map[string]json.RawMessage
	if err := catalog.DecodeBody(c.Request().Body, &body); err != nil {
		return invalidRequest(c, err)
	}
	labels, err := parseLabelChange(body)
	if err != nil {
		return invalidRequest(c, err)
	}
	d, err := h.store.LabelDevice(c.Request().Context(), did, labels)
	return h.answerDevice(c, "device.label", did, d, err)
}

// setOverride serves PUT /devices/:did/override for credentials with
// devices:write: it replaces the device's override with the release and the
// update mode the body gives, and answers the device with 200 and the
// number of the change.
func (h *handlers) setOverride(c echo.Context) error {
	if err := apikit.RequirePermission(c, "devices", "write"); err != nil {
		return err
	}
	did := c.Param("did")
	if !validDID(did) {
		return unknownDevice(c, did)
	}
	var body overrideBody
	if err := catalog.DecodeBody(c.Request().Body, &body); err != nil {
		return invalidRequest(c, err)
	}
	o, err := body.override()
	if err != nil {
		return invalidRequest(c, err)
	}
	d, err := h.store.SetOverride(c.Request().Context(), did, o)
	var mismatch *catalog.TypeMismatchError
	switch {
	case errors.Is(err, catalog.ErrUnknownRelease):
		return unknownRelease(c, *o.Release)
	case errors.As(err, &mismatch):
		return typeMismatch(c, mismatch)
	}
	return h.answerDevice(c, "device.override-set", did, d, err)
}

// clearOverride serves DELETE /devices/:did/override for credentials with
// devices:write: it removes the device's override, if it has one, and
// answers the device with 200 and the number of the change.
func (h *handlers) clearOverride(c echo.Context) error {
	if err := apikit.RequirePermission(c, "devices", "write"); err != nil {
		return err
	}
	did := c.Param("did")
	if !validDID(did) {
		return unknownDevice(c, did)
	}
	d, err := h.store.ClearOverride(c.Request().Context(), did)
	return h.answerDevice(c, "device.override-clear", did, d, err)
}

// setMetricsOverride serves PUT /devices/:did/metrics for credentials with
// devices:write: it replaces the device's own metrics setting, which holds in
// place of its fleet's, with the one the body gives, under a new change
// number also when that changes nothing, and answers the device with 200 and
// the number of the change. A device that does not exist is answered 404
// not-found.
func (h *handlers) setMetricsOverride(c echo.Context) error {
	if err := apikit.RequirePermission(c, "devices", "write"); err != nil {
		return err
	}
	did := c.Param("did")
	if !validDID(did) {
		return unknownMetricsDevice(c, did)
	}
	var body metricsBody
	if err := catalog.DecodeBody(c.Request().Body, &body); err != nil {
		return invalidRequest(c, err)
	}
	m, err := body.metrics()
	if err != nil {
		return invalidRequest(c, err)
	}
	d, err := h.store.SetMetricsOverride(c.Request().Context(), did, m)
	if errors.Is(err, ErrUnknownDevice) {
		return unknownMetricsDevice(c, did)
	}
	return h.answerDevice(c, "device.metrics-set", did, d, err)
}

// clearMetricsOverride serves DELETE /devices/:did/metrics for credentials
// with devices:write: it removes the device's own metrics setting, if it has
// one, so that it follows its fleet's again, and answers the device with 200
// and the number of the change. A device that does not exist is answered
// 404 not-found.
func (h *handlers) clearMetricsOverride(c echo.Context) error {
	if err := apikit.RequirePermission(c, "devices", "write"); err != nil {
		return err
	}
	did := c.Param("did")
	if !validDID(did) {
		return unknownMetricsDevice(c, did)
	}
	d, err := h.store.ClearMetricsOverride(c.Request().Context(), did)
	if errors.Is(err, ErrUnknownDevice) {
		return unknownMetricsDevice(c, did)
	}
	return h.answerDevice(c, "device.metrics-clear", did, d, err)
}

// unknownMetricsDevice answers 404 not-found naming did, which the metrics
// routes answer for a device that does not exist.
func unknownMetricsDevice(c echo.Context, did string) error {
	return notFound(c, fmt.Sprintf("unknown device %q", did))
}

// deleteDevice serves DELETE /devices/:did for credentials with
// devices:write, and answers 204 with no body.
func (h *handlers) deleteDevice(c echo.Context) error {
	if err := apikit.RequirePermission(c, "devices", "write"); err != nil {
		return err
	}
	did := c.Param("did")
	if !validDID(did) {
		return unknownDevice(c, did)
	}
	err := h.store.DeleteDevice(c.Request().Context(), did)
	if errors.Is(err, ErrUnknownDevice) {
		return unknownDevice(c, did)
	}
	if err != nil {
		return writeFailed(c, err)
	}
	audit.Name(c, "device.delete", deviceResource(did))
	return c.NoContent(http.StatusNoContent)
}

// answerDevice answers a change of the device did: d with 200 when err is
// nil, named action for the audit log, else the refusal err stands for, the
// device being unknown or the change invalid, and 503 for a change the
// database did not take.
func (h *handlers) answerDevice(c echo.Context, action, did string, d Device, err error) error {
	switch {
	case err == nil:
		audit.Name(c, action, deviceResource(did))
		return c.JSON(http.StatusOK, d)
	case errors.Is(err, ErrUnknownDevice):
		return unknownDevice(c, did)
	case errors.Is(err, ErrInvalidDevice):
		return invalidRequest(c, err)
	default:
		return writeFailed(c, err)
	}
}

// parseLabelChange returns the label change body holds: each key with the
// value to set it to, or nil to remove it. Its error names the first key, in
// their order, whose value is neither a string nor null.
func parseLabelChange(body map[string]json.RawMessage) (map[string]*string, error) {
	labels := make(map[string]*string, len(body))
	for _, k := range slices.Sorted(maps.Keys(body)) {
		raw := body[k]
		if string(raw) == "null" {
			labels[k] = nil
			continue
		}
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("invalid labels: the value of %q is %s, want a string or null", k, raw)
		}
		labels[k] = &v
	}
	return labels, nil
}

// override checks the fields of b and returns the override it describes.
// Its error names the first field it cannot use.
func (b overrideBody) override() (Override, error) {
	var (
		o   Override
		err error
	)
	if b.Release != nil {
		if o.Release, err = parseRelease(b.Release); err != nil {
			return Override{}, err
		}
	}
	if b.UpdateMode != nil && string(b.UpdateMode) != "null" {
		mode, err := parseUpdateMode(b.UpdateMode)
		if err != nil {
			return Override{}, err
		}
		o.UpdateMode = &mode
	}
	return o, nil
}

// unknownDevice answers 404 unknown-device naming did.
func unknownDevice(c echo.Context, did string) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
		fmt.Sprintf("unknown device %q", did), errorTypeUnknownDevice)
}
