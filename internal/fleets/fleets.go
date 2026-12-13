package fleets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/labstack/echo/v4"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/audit"
	"github.com/txsvc/fleetctl/internal/catalog"
)

// The error types the fleets' handlers name themselves; the fleet service
// gives every other refusal one from its status.
const (
	errorTypeInvalidRequest    = "invalid-request"
	errorTypeAlreadyExists     = "already-exists"
	errorTypeUnknownFleet      = "unknown-fleet"
	errorTypeNotFound          = "not-found"
	errorTypeUnknownDeviceType = "unknown-device-type"
	errorTypeUnknownRelease    = "unknown-release"
	errorTypeTypeMismatch      = "type-mismatch"
	errorTypeUnavailable       = "unavailable"
	errorTypeInternal          = "internal"
)

// maxPairLength is how many characters a key or a value of a selector or of
// config values may have at most.
const maxPairLength = 63

// Register adds the routes of the fleets and of the devices to api, the
// fleet service's API group, whose routes run behind apikit's
// authentication. Every change they answer is already worked into the
// fleet, the conditions and the desired state of each device it can affect,
// which the device object shows.
func Register(api *echo.Group, store *Store) {
	h := &handlers{store: store}
	api.GET("/fleets", h.listFleets)
	api.POST("/fleets", h.createFleet)
	api.GET("/fleets/:name", h.showFleet)
	api.PATCH("/fleets/:name", h.setFleet)
	api.DELETE("/fleets/:name", h.deleteFleet)
	api.PUT("/fleets/:name/metrics", h.setFleetMetrics)
	registerDevices(api, h)
}

// handlers serves the fleets and the devices from their store.
type handlers struct {
	store *Store
}

// fleetBody is the body of POST /fleets. A field that is nil was not given;
// the raw ones are checked by fleet, which tells a field given as null from
// one left out.
type fleetBody struct {
	Name         *string         `json:"name"`
	DeviceType   *string         `json:"device_type"`
	Selector     json.RawMessage `json:"selector"`
	Release      json.RawMessage `json:"release"`
	UpdateMode   json.RawMessage `json:"update_mode"`
	ConfigValues json.RawMessage `json:"config_values"`
}

// fleetChangeBody is the body of PATCH /fleets/:name: the parts of a fleet
// to replace, each nil when it was not given. Name and DeviceType are there
// to be refused by name.
type fleetChangeBody struct {
	Name         json.RawMessage `json:"name"`
	DeviceType   json.RawMessage `json:"device_type"`
	Selector     json.RawMessage `json:"selector"`
	Release      json.RawMessage `json:"release"`
	UpdateMode   json.RawMessage `json:"update_mode"`
	ConfigValues json.RawMessage `json:"config_values"`
}

// metricsBody is the body of PUT /fleets/:name/metrics and of PUT
// /devices/:did/metrics, a metrics setting: each field nil when it was not
// given and "null" when it was given as null.
type metricsBody struct {
	Enabled         json.RawMessage `json:"enabled"`
	IntervalSeconds json.RawMessage `json:"interval_seconds"`
}

// createFleet serves POST /fleets for credentials with fleets:write: it
// creates the fleet the body describes and answers it with 201.
func (h *handlers) createFleet(c echo.Context) error {
	if err := apikit.RequirePermission(c, "fleets", "write"); err != nil {
		return err
	}
	var body fleetBody
	if err := catalog.DecodeBody(c.Request().Body, &body); err != nil {
		return invalidRequest(c, err)
	}
	f, err := body.fleet()
	if err != nil {
		return invalidRequest(c, err)
	}

	created, err := h.store.CreateFleet(c.Request().Context(), f)
	var mismatch *catalog.TypeMismatchError
	switch {
	case errors.Is(err, catalog.ErrUnknownDeviceType):
		return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
			fmt.Sprintf("unknown device type %q", f.DeviceType), errorTypeUnknownDeviceType)
	case errors.Is(err, catalog.ErrUnknownRelease):
		return unknownRelease(c, *f.Release)
	case errors.As(err, &mismatch):
		return typeMismatch(c, mismatch)
	case errors.Is(err, ErrFleetExists):
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict,
			fmt.Sprintf("fleet %q exists already", f.Name), errorTypeAlreadyExists)
	case err != nil:
		return writeFailed(c, err)
	}
	audit.Name(c, "fleet.create", fleetResource(created.Name))
	return c.JSON(http.StatusCreated, created)
}

// showFleet serves GET /fleets/:name for credentials with fleets:read.
func (h *handlers) showFleet(c echo.Context) error {
	if err := apikit.RequirePermission(c, "fleets", "read"); err != nil {
		return err
	}
	name := c.Param("name")
	f, err := h.store.Fleet(c.Request().Context(), name)
	if errors.Is(err, ErrUnknownFleet) {
		return unknownFleet(c, name)
	}
	if err != nil {
		return readFailed(c, err)
	}
	return c.JSON(http.StatusOK, f)
}

// setFleet serves PATCH /fleets/:name for credentials with fleets:write: it
// replaces the parts of the fleet the body carries, leaves the others as they
// are, and answers the fleet with 200 and the number of the change.
func (h *handlers) setFleet(c echo.Context) error {
	if err := apikit.RequirePermission(c, "fleets", "write"); err != nil {
		return err
	}
	var body fleetChangeBody
	if err := catalog.DecodeBody(c.Request().Body, &body); err != nil {
		return invalidRequest(c, err)
	}
	ch, err := body.change()
	if err != nil {
		return invalidRequest(c, err)
	}

	name := c.Param("name")
	f, err := h.store.SetFleet(c.Request().Context(), name, ch)
	var mismatch *catalog.TypeMismatchError
	switch {
	case errors.Is(err, ErrUnknownFleet):
		return unknownFleet(c, name)
	case errors.Is(err, catalog.ErrUnknownRelease):
		return unknownRelease(c, *ch.Release)
	case errors.As(err, &mismatch):
		return typeMismatch(c, mismatch)
	case err != nil:
		return writeFailed(c, err)
	}
	audit.Name(c, "fleet.set", fleetResource(name))
	return c.JSON(http.StatusOK, f)
}

// setFleetMetrics serves PUT /fleets/:name/metrics for credentials with
// fleets:write: it replaces the fleet's metrics setting with the one the
// body gives, under a new change number also when that changes nothing, and
// answers the fleet with 200 and the number of the change. A fleet that does
// not exist is answered 404 not-found.
func (h *handlers) setFleetMetrics(c echo.Context) error {
	if err := apikit.RequirePermission(c, "fleets", "write"); err != nil {
		return err
	}
	var body metricsBody
	if err := catalog.DecodeBody(c.Request().Body, &body); err != nil {
		return invalidRequest(c, err)
	}
	m, err := body.metrics()
	if err != nil {
		return invalidRequest(c, err)
	}

	name := c.Param("name")
	f, err := h.store.SetFleet(c.Request().Context(), name, FleetChange{Metrics: &m})
	switch {
	case errors.Is(err, ErrUnknownFleet):
		return notFound(c, fmt.Sprintf("unknown fleet %q", name))
	case errors.Is(err, ErrInvalidMetrics):
		return invalidRequest(c, err)
	case err != nil:
		return writeFailed(c, err)
	}
	audit.Name(c, "fleet.metrics-set", fleetResource(name))
	return c.JSON(http.StatusOK, f)
}

// deleteFleet serves DELETE /fleets/:name for credentials with fleets:write,
// and answers 204 with no body.
func (h *handlers) deleteFleet(c echo.Context) error {
	if err := apikit.RequirePermission(c, "fleets", "write"); err != nil {
		return err
	}
	name := c.Param("name")
	err := h.store.DeleteFleet(c.Request().Context(), name)
	if errors.Is(err, ErrUnknownFleet) {
		return unknownFleet(c, name)
	}
	if err != nil {
		return writeFailed(c, err)
	}
	audit.Name(c, "fleet.delete", fleetResource(name))
	return c.NoContent(http.StatusNoContent)
}

// fleet checks every field of b and returns the fleet it describes. Its
// error names the first field it cannot use.
func (b fleetBody) fleet() (Fleet, error) {
	if b.Name == nil {
		return Fleet{}, errors.New("missing name: a fleet needs a name")
	}
	if err := catalog.ValidateName("name", *b.Name); err != nil {
		return Fleet{}, err
	}
	if b.DeviceType == nil {
		return Fleet{}, errors.New("missing device_type: a fleet needs the device type of its devices")
	}
	if err := catalog.ValidateName("device_type", *b.DeviceType); err != nil {
		return Fleet{}, err
	}
	f := Fleet{Name: *b.Name, DeviceType: *b.DeviceType, UpdateMode: UpdateModeAutomatic}
	var err error
	if b.Selector != nil {
		if f.Selector, err = parsePairs("selector", b.Selector); err != nil {
			return Fleet{}, err
		}
	}
	if b.Release != nil {
		if f.Release, err = parseRelease(b.Release); err != nil {
			return Fleet{}, err
		}
	}
	if b.UpdateMode != nil {
		if f.UpdateMode, err = parseUpdateMode(b.UpdateMode); err != nil {
			return Fleet{}, err
		}
	}
	if b.ConfigValues != nil {
		if f.ConfigValues, err = parsePairs("config_values", b.ConfigValues); err != nil {
			return Fleet{}, err
		}
	}
	return f, nil
}

// change checks every field of b and returns the change it describes. Its
// error names the first field it cannot use, the name or the device type
// when b carries either, and every part a change may carry when it carries
// none.
func (b fleetChangeBody) change() (FleetChange, error) {
	if b.Name != nil {
		return FleetChange{}, errors.New("invalid name: the name of a fleet cannot be changed")
	}
	if b.DeviceType != nil {
		return FleetChange{}, errors.New("invalid device_type: the device type of a fleet cannot be changed; create a fleet for the other device type")
	}
	if b.Release == nil && b.Selector == nil && b.UpdateMode == nil && b.ConfigValues == nil {
		return FleetChange{}, errors.New("missing change: give one or more of release, selector, update_mode and config_values")
	}
	var (
		ch  FleetChange
		err error
	)
	if b.Release != nil {
		ch.SetRelease = true
		if ch.Release, err = parseRelease(b.Release); err != nil {
			return FleetChange{}, err
		}
	}
	if b.Selector != nil {
		if ch.Selector, err = parsePairs("selector", b.Selector); err != nil {
			return FleetChange{}, err
		}
	}
	if b.UpdateMode != nil {
		mode, err := parseUpdateMode(b.UpdateMode)
		if err != nil {
			return FleetChange{}, err
		}
		ch.UpdateMode = &mode
	}
	if b.ConfigValues != nil {
		if ch.ConfigValues, err = parsePairs("config_values", b.ConfigValues); err != nil {
			return FleetChange{}, err
		}
	}
	return ch, nil
}

// metrics checks the fields of b and returns the setting it describes: the
// boolean enabled, which it must have, and the interval, a whole number of
// seconds from MinMetricsInterval to MaxMetricsInterval, which is
// DefaultMetricsInterval when b names none. Its error names the first field
// it cannot use.
func (b metricsBody) metrics() (Metrics, error) {
	m := DefaultMetrics()
	switch enabled := string(bytes.TrimSpace(b.Enabled)); enabled {
	case "true":
		m.Enabled = true
	case "false":
	case "":
		return Metrics{}, errors.New("missing enabled: a metrics setting needs enabled, true or false")
	default:
		return Metrics{}, fmt.Errorf("invalid enabled: %s, want true or false", shown(enabled))
	}
	if b.IntervalSeconds != nil {
		raw := string(bytes.TrimSpace(b.IntervalSeconds))
		seconds, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || seconds < MinMetricsInterval || seconds > MaxMetricsInterval {
			return Metrics{}, fmt.Errorf("invalid interval_seconds: %s, want a whole number of seconds from %d to %d",
				shown(raw), MinMetricsInterval, MaxMetricsInterval)
		}
		m.IntervalSeconds = seconds
	}
	return m, nil
}

// maxShownValue is how many bytes of a value a refusal shows at most.
const maxShownValue = 40

// shown is value as a refusal shows it: cut after at most maxShownValue
// bytes, before the character that would go past them, so that no
// character is split.
func shown(value string) string {
	if len(value) <= maxShownValue {
		return value
	}
	cut := maxShownValue
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + "…"
}

// parseRelease returns the release raw names, the field release of a body,
// or nil when it is null.
func parseRelease(raw json.RawMessage) (*string, error) {
	if string(raw) == "null" {
		return nil, nil
	}
	var name string
	if err := json.Unmarshal(raw, &name); err != nil {
		return nil, fmt.Errorf("invalid release: %s is not the name of a release or null", raw)
	}
	if err := catalog.ValidateName("release", name); err != nil {
		return nil, err
	}
	return &name, nil
}

// parseUpdateMode returns the update mode raw, the field update_mode of a
// body, names.
func parseUpdateMode(raw json.RawMessage) (string, error) {
	var mode string
	if err := json.Unmarshal(raw, &mode); err != nil || string(raw) == "null" {
		return "", fmt.Errorf("invalid update_mode: %s is not %s or %s", raw, UpdateModeAutomatic, UpdateModeSafe)
	}
	if mode != UpdateModeAutomatic && mode != UpdateModeSafe {
		return "", fmt.Errorf("invalid update_mode: %q is not %s or %s", mode, UpdateModeAutomatic, UpdateModeSafe)
	}
	return mode, nil
}

// parsePairs returns the pairs raw holds, the field field of a body, which
// must be a JSON object whose keys and values are strings of 1 to 63
// characters; {} is no pairs. Its error names field and the first key, in
// their order, it cannot use.
func parsePairs(field string, raw json.RawMessage) (map[string]string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("invalid %s: %s is not a JSON object of strings ({} for none)", field, raw)
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	pairs := make(map[string]string, len(obj))
	for _, k := range keys {
		var v string
		if err := json.Unmarshal(obj[k], &v); err != nil || string(obj[k]) == "null" {
			return nil, fmt.Errorf("invalid %s: the value of %q is %s, want a string", field, k, obj[k])
		}
		if err := checkPair(field, k, v); err != nil {
			return nil, err
		}
		pairs[k] = v
	}
	return pairs, nil
}

// checkPair returns nil when k and v can be a key and its value in the pairs
// of field (a selector, config values or labels): each 1 to 63 characters.
// Its error names field and the key.
func checkPair(field, k, v string) error {
	if err := checkKey(field, k); err != nil {
		return err
	}
	switch {
	case v == "":
		return fmt.Errorf("invalid %s: the value of %q is empty", field, k)
	case utf8.RuneCountInString(v) > maxPairLength:
		return fmt.Errorf("invalid %s: the value of %q is longer than %d characters", field, k, maxPairLength)
	}
	return nil
}

// checkKey returns nil when k can be a key in the pairs of field: 1 to 63
// characters. Its error names field and the key.
func checkKey(field, k string) error {
	switch {
	case k == "":
		return fmt.Errorf(`invalid %s: key "" is empty`, field)
	case utf8.RuneCountInString(k) > maxPairLength:
		return fmt.Errorf("invalid %s: key %q is longer than %d characters", field, k, maxPairLength)
	}
	return nil
}

// invalidRequest answers 400 invalid-request with err's message.
func invalidRequest(c echo.Context, err error) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), errorTypeInvalidRequest)
}

// unknownFleet answers 404 unknown-fleet naming name.
func unknownFleet(c echo.Context, name string) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
		fmt.Sprintf("unknown fleet %q", name), errorTypeUnknownFleet)
}

// notFound answers 404 not-found with message.
func notFound(c echo.Context, message string) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusNotFound, message, errorTypeNotFound)
}

// unknownRelease answers 404 unknown-release naming name.
func unknownRelease(c echo.Context, name string) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
		fmt.Sprintf("unknown release %q", name), errorTypeUnknownRelease)
}

// typeMismatch answers 409 type-mismatch for a release of another device type
// than the fleet's.
func typeMismatch(c echo.Context, err *catalog.TypeMismatchError) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusConflict, "invalid release: "+err.Error(), errorTypeTypeMismatch)
}

// writeFailed logs err, a change the database did not take, and answers 503
// unavailable.
func writeFailed(c echo.Context, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error("fleet change not written")
	return apikit.WriteAPIErrorWithType(c, http.StatusServiceUnavailable,
		"the change could not be written to the database; try again later", errorTypeUnavailable)
}

// readFailed logs err, a read of the database that failed, and answers 500
// internal.
func readFailed(c echo.Context, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error("fleet read failed")
	return apikit.WriteAPIErrorWithType(c, http.StatusInternalServerError, "internal server error", errorTypeInternal)
}
