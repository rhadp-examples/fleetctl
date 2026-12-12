package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/audit"
)

// The error types the catalog's handlers name themselves; the fleet service
// gives every other refusal one from its status.
const (
	errorTypeInvalidRequest    = "invalid-request"
	errorTypeAlreadyExists     = "already-exists"
	errorTypeUnknownDeviceType = "unknown-device-type"
	errorTypeUnknownRelease    = "unknown-release"
	errorTypeNotPinned         = "not-pinned"
	errorTypeTypeMismatch      = "type-mismatch"
	errorTypeInUse             = "in-use"
	errorTypeUnavailable       = "unavailable"
	errorTypeInternal          = "internal"
)

// The architectures a device type may have.
const (
	ArchitectureAArch64 = "aarch64"
	ArchitectureX86_64  = "x86_64"
)

// namePattern is what a name of the catalog is: 1 to 63 characters of a-z,
// 0-9, '.', '_' and '-', starting with a letter or a digit.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// Register adds the catalog's routes to api, the fleet service's API group,
// whose routes run behind apikit's authentication.
func Register(api *echo.Group, store *Store) {
	h := &handlers{store: store}
	api.POST("/device-types", h.createDeviceType)
	api.GET("/device-types", h.listDeviceTypes)
	api.GET("/device-types/:name", h.showDeviceType)
	api.PATCH("/device-types/:name", h.setDeviceType)
	api.DELETE("/device-types/:name", h.deleteDeviceType)
	// A release is never changed, so it has no PUT or PATCH.
	api.POST("/releases", h.createRelease)
	api.GET("/releases", h.listReleases)
	api.GET("/releases/:name", h.showRelease)
	api.DELETE("/releases/:name", h.deleteRelease)
}

// handlers serves the catalog from its store.
type handlers struct {
	store *Store
}

// deviceTypeBody is the body of POST /device-types; a field that is nil was
// not given.
type deviceTypeBody struct {
	Name              *string `json:"name"`
	OSImageRepository *string `json:"os_image_repository"`
	Architecture      *string `json:"architecture"`
}

// deviceTypeChange is the body of PATCH /device-types/:name: the one field a
// device type's change may carry. DefaultRelease is nil when the field was
// not given, and the JSON null when it clears the default.
type deviceTypeChange struct {
	DefaultRelease json.RawMessage `json:"default_release"`
}

// createDeviceType serves POST /device-types for credentials with
// device_types:write: it creates the device type the body describes and
// answers it with 201.
func (h *handlers) createDeviceType(c echo.Context) error {
	if err := apikit.RequirePermission(c, "device_types", "write"); err != nil {
		return err
	}
	var body deviceTypeBody
	if err := DecodeBody(c.Request().Body, &body); err != nil {
		return invalidRequest(c, err)
	}
	dt, err := body.deviceType()
	if err != nil {
		return invalidRequest(c, err)
	}

	created, err := h.store.CreateDeviceType(c.Request().Context(), dt)
	if errors.Is(err, ErrDeviceTypeExists) {
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict,
			fmt.Sprintf("device type %q exists already", dt.Name), errorTypeAlreadyExists)
	}
	if err != nil {
		return writeFailed(c, err)
	}
	audit.Name(c, "device-type.create", deviceTypeResource(created.Name))
	return c.JSON(http.StatusCreated, created)
}

// listDeviceTypes serves GET /device-types for credentials with
// device_types:read: a page of the device types in the order of their names,
// as limit and cursor ask.
func (h *handlers) listDeviceTypes(c echo.Context) error {
	if err := apikit.RequirePermission(c, "device_types", "read"); err != nil {
		return err
	}
	q, err := ParseListQuery(c.QueryParams(), deviceTypeList)
	if err != nil {
		return invalidRequest(c, err)
	}
	dts, err := h.store.ListDeviceTypes(c.Request().Context(), q.After, q.Limit+1)
	if err != nil {
		return readFailed(c, err)
	}
	return c.JSON(http.StatusOK, NewPage(deviceTypeList, q, dts, func(dt DeviceType) string { return dt.Name }))
}

// showDeviceType serves GET /device-types/:name for credentials with
// device_types:read.
func (h *handlers) showDeviceType(c echo.Context) error {
	if err := apikit.RequirePermission(c, "device_types", "read"); err != nil {
		return err
	}
	name := c.Param("name")
	dt, err := h.store.DeviceType(c.Request().Context(), name)
	if errors.Is(err, ErrUnknownDeviceType) {
		return unknownDeviceType(c, name)
	}
	if err != nil {
		return readFailed(c, err)
	}
	return c.JSON(http.StatusOK, dt)
}

// setDeviceType serves PATCH /device-types/:name for credentials with
// device_types:write: it sets the device type's default release to the
// release default_release names, of that device type, or clears it for
// null, and answers the device type with 200.
func (h *handlers) setDeviceType(c echo.Context) error {
	if err := apikit.RequirePermission(c, "device_types", "write"); err != nil {
		return err
	}
	var body deviceTypeChange
	if err := DecodeBody(c.Request().Body, &body); err != nil {
		return invalidRequest(c, err)
	}
	release, err := body.defaultRelease()
	if err != nil {
		return invalidRequest(c, err)
	}

	name := c.Param("name")
	dt, err := h.store.SetDefaultRelease(c.Request().Context(), name, release)
	var mismatch *TypeMismatchError
	switch {
	case errors.Is(err, ErrUnknownDeviceType):
		return unknownDeviceType(c, name)
	case errors.Is(err, ErrUnknownRelease):
		return unknownRelease(c, *release)
	case errors.As(err, &mismatch):
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict,
			"invalid default_release: "+mismatch.Error(), errorTypeTypeMismatch)
	case err != nil:
		return writeFailed(c, err)
	}
	audit.Name(c, "device-type.set", deviceTypeResource(name))
	return c.JSON(http.StatusOK, dt)
}

// DefaultReleaseHook is told that the default release of the device type
// deviceType was set or cleared. It is called inside the transaction of the
// change, after the change is written and before it is committed, and reads
// and writes through tx; an error it returns undoes the change, which
// SetDefaultRelease then returns.
type DefaultReleaseHook func(ctx context.Context, tx *sql.Tx, deviceType string) error

// OnDefaultReleaseChange adds fn to what SetDefaultRelease tells of every
// default release it sets or clears. The resources whose state rests on a
// device type's default release register here, as their references do with
// RegisterReferences.
func (s *Store) OnDefaultReleaseChange(fn DefaultReleaseHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaultHooks = append(s.defaultHooks, fn)
}

// DefaultReleaseDoneHook is told how the transaction tx of a change of a
// default release ended, once it has: committed, or undone. It is told of
// every transaction a DefaultReleaseHook was called in, so that a hook that
// kept something for the time after the commit learns when that is. tx only
// names the transaction by then: nothing can be read or written through it.
// The hook must not block.
type DefaultReleaseDoneHook func(tx *sql.Tx, committed bool)

// OnDefaultReleaseDone adds fn to what SetDefaultRelease tells once the
// transaction of a change has ended.
func (s *Store) OnDefaultReleaseDone(fn DefaultReleaseDoneHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.doneHooks = append(s.doneHooks, fn)
}

// defaultReleaseDone tells every hook registered with OnDefaultReleaseDone
// how the transaction tx ended.
func (s *Store) defaultReleaseDone(tx *sql.Tx, committed bool) {
	s.mu.RLock()
	hooks := slices.Clone(s.doneHooks)
	s.mu.RUnlock()
	for _, fn := range hooks {
		fn(tx, committed)
	}
}

// defaultReleaseChanged tells every hook registered with
// OnDefaultReleaseChange, inside tx, that the default release of deviceType
// changed, and returns the first error one returns.
func (s *Store) defaultReleaseChanged(ctx context.Context, tx *sql.Tx, deviceType string) error {
	s.mu.RLock()
	hooks := slices.Clone(s.defaultHooks)
	s.mu.RUnlock()
	for _, fn := range hooks {
		if err := fn(ctx, tx, deviceType); err != nil {
			return err
		}
	}
	return nil
}

// defaultRelease returns the release b names, or nil when it clears the
// default. Its error names default_release when b does not carry it or it
// is neither a name nor null.
func (b deviceTypeChange) defaultRelease() (*string, error) {
	if b.DefaultRelease == nil {
		return nil, errors.New("missing default_release: give the name of a release, or null to clear it")
	}
	if string(b.DefaultRelease) == "null" {
		return nil, nil
	}
	var name string
	if err := json.Unmarshal(b.DefaultRelease, &name); err != nil {
		return nil, fmt.Errorf("invalid default_release: %s is not the name of a release or null", b.DefaultRelease)
	}
	if err := ValidateName("default_release", name); err != nil {
		return nil, err
	}
	return &name, nil
}

// deleteDeviceType serves DELETE /device-types/:name for credentials with
// device_types:write, and answers 204 with no body; a device type something
// refers to is refused with 409 in-use.
func (h *handlers) deleteDeviceType(c echo.Context) error {
	if err := apikit.RequirePermission(c, "device_types", "write"); err != nil {
		return err
	}
	name := c.Param("name")
	err := h.store.DeleteDeviceType(c.Request().Context(), name)
	var inUse *InUseError
	switch {
	case errors.Is(err, ErrUnknownDeviceType):
		return unknownDeviceType(c, name)
	case errors.As(err, &inUse):
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict, inUse.Error(), errorTypeInUse)
	case err != nil:
		return writeFailed(c, err)
	}
	audit.Name(c, "device-type.delete", deviceTypeResource(name))
	return c.NoContent(http.StatusNoContent)
}

// deviceType checks every field of b and returns the device type it
// describes. Its error names the first field it cannot use.
func (b deviceTypeBody) deviceType() (DeviceType, error) {
	if b.Name == nil {
		return DeviceType{}, errors.New("missing name: a device type needs a name")
	}
	if err := ValidateName("name", *b.Name); err != nil {
		return DeviceType{}, err
	}
	if b.OSImageRepository == nil {
		return DeviceType{}, errors.New("missing os_image_repository: a device type needs the repository of its OS image")
	}
	if strings.TrimSpace(*b.OSImageRepository) == "" {
		return DeviceType{}, errors.New("invalid os_image_repository: must not be empty")
	}
	if b.Architecture == nil {
		return DeviceType{}, errors.New("missing architecture: a device type needs an architecture, aarch64 or x86_64")
	}
	if a := *b.Architecture; a != ArchitectureAArch64 && a != ArchitectureX86_64 {
		return DeviceType{}, fmt.Errorf("invalid architecture: %q is not %s or %s", a, ArchitectureAArch64, ArchitectureX86_64)
	}
	return DeviceType{Name: *b.Name, OSImageRepository: *b.OSImageRepository, Architecture: *b.Architecture}, nil
}

// ValidateName checks that value, the field field of a body, is a name of the
// catalog. Resources named by the same rule, such as fleets, check theirs
// with it too.
func ValidateName(field, value string) error {
	if !namePattern.MatchString(value) {
		return fmt.Errorf(`invalid %s: %q is not 1 to 63 characters of a-z, 0-9, ".", "_" and "-", starting with a letter or a digit`, field, value)
	}
	return nil
}

// DecodeBody reads one JSON object from r into v, refusing a field v does not
// have. Its error names the field it cannot use, or "body" when r does not
// hold one JSON object. The handlers of other resources decode their bodies
// with it too, so that every body is refused the same way.
func DecodeBody(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var typeErr *json.UnmarshalTypeError
		switch {
		case errors.Is(err, io.EOF):
			return errors.New("invalid body: empty, want a JSON object")
		case errors.As(err, &typeErr) && typeErr.Field != "":
			return fmt.Errorf("invalid %s: a JSON %s, want a %s", typeErr.Field, typeErr.Value, jsonKind(typeErr.Type))
		case errors.As(err, &typeErr):
			return fmt.Errorf("invalid body: a JSON %s, want a JSON object", typeErr.Value)
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			return fmt.Errorf("invalid body: unknown field %s", strings.TrimPrefix(err.Error(), "json: unknown field "))
		}
		return fmt.Errorf("invalid body: not JSON: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("invalid body: more than one JSON value")
	}
	return nil
}

// jsonKind names the JSON type a value of Go type t is decoded from.
func jsonKind(t reflect.Type) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.Map, reflect.Struct:
		return "object"
	}
	return "number"
}

// deviceTypeResource is the resource the audit log names a device type by.
func deviceTypeResource(name string) string { return "device-types/" + name }

// invalidRequest answers 400 invalid-request with err's message.
func invalidRequest(c echo.Context, err error) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), errorTypeInvalidRequest)
}

// unknownDeviceType answers 404 unknown-device-type naming name.
func unknownDeviceType(c echo.Context, name string) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
		fmt.Sprintf("unknown device type %q", name), errorTypeUnknownDeviceType)
}

// writeFailed logs err, a change the database did not take, and answers 503
// unavailable.
func writeFailed(c echo.Context, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error("catalog change not written")
	return apikit.WriteAPIErrorWithType(c, http.StatusServiceUnavailable,
		"the change could not be written to the database; try again later", errorTypeUnavailable)
}

// readFailed logs err, a read of the database that failed, and answers 500
// internal.
func readFailed(c echo.Context, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error("catalog read failed")
	return apikit.WriteAPIErrorWithType(c, http.StatusInternalServerError, "internal server error", errorTypeInternal)
}
