package catalog

import (
	"fmt"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"

	"github.com/rhadp/fleetctl/internal/apierr"
)

// The error answers below are the ones the handlers of every resource give
// the same way, so that a client reads one status, error_type and message
// for one kind of failure wherever it meets it.

// InvalidRequest answers 400 invalid-request with err's message.
func InvalidRequest(c echo.Context, err error) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), apierr.TypeInvalidRequest)
}

// UnknownFleet answers 404 unknown-fleet naming name.
func UnknownFleet(c echo.Context, name string) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
		fmt.Sprintf("unknown fleet %q", name), apierr.TypeUnknownFleet)
}

// UnknownDevice answers 404 unknown-device naming did.
func UnknownDevice(c echo.Context, did string) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
		fmt.Sprintf("unknown device %q", did), apierr.TypeUnknownDevice)
}

// UnknownRelease answers 404 unknown-release naming name.
func UnknownRelease(c echo.Context, name string) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
		fmt.Sprintf("unknown release %q", name), apierr.TypeUnknownRelease)
}

// WriteFailed logs err under message, a change the database did not take,
// and answers 503 unavailable without the error's text.
func WriteFailed(c echo.Context, message string, err error) error {
	logFailed(c, message, err)
	return apikit.WriteAPIErrorWithType(c, http.StatusServiceUnavailable,
		"the change could not be written to the database; try again later", apierr.TypeUnavailable)
}

// ReadFailed logs err under message, a read of the database that failed, and
// answers 500 internal without the error's text.
func ReadFailed(c echo.Context, message string, err error) error {
	logFailed(c, message, err)
	return apikit.WriteAPIErrorWithType(c, http.StatusInternalServerError, "internal server error", apierr.TypeInternal)
}

// logFailed logs err under message with the id of the request c.
func logFailed(c echo.Context, message string, err error) {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error(message)
}
