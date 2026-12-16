// Package apierr holds the error envelope of the fleet service's answers and
// the error_type an error answer gets from its status, shared by the fleet
// service, the TLS proxy in front of it and fleetctl.
package apierr

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// The error_type values that more than one part of the fleet service answers
// with. A value only one package answers with is declared there.
const (
	TypeInvalidRequest    = "invalid-request"
	TypeUnauthenticated   = "unauthenticated"
	TypeForbidden         = "forbidden"
	TypeNotFound          = "not-found"
	TypeConflict          = "conflict"
	TypeTooLarge          = "too-large"
	TypeRateLimited       = "rate-limited"
	TypeUnavailable       = "unavailable"
	TypeInternal          = "internal"
	TypeAlreadyExists     = "already-exists"
	TypeTypeMismatch      = "type-mismatch"
	TypeWrongState        = "wrong-state"
	TypeUnknownDevice     = "unknown-device"
	TypeUnknownDeviceType = "unknown-device-type"
	TypeUnknownFleet      = "unknown-fleet"
	TypeUnknownRelease    = "unknown-release"
)

// TypeFor is the error_type an error answer without one gets from its status.
func TypeFor(status int) string {
	switch status {
	case http.StatusBadRequest:
		return TypeInvalidRequest
	case http.StatusUnauthorized:
		return TypeUnauthenticated
	case http.StatusForbidden:
		return TypeForbidden
	case http.StatusNotFound:
		return TypeNotFound
	case http.StatusConflict:
		return TypeConflict
	case http.StatusRequestEntityTooLarge:
		return TypeTooLarge
	case http.StatusTooManyRequests:
		return TypeRateLimited
	case http.StatusServiceUnavailable:
		return TypeUnavailable
	}
	if status >= 500 {
		return TypeInternal
	}
	return TypeInvalidRequest
}

// Write answers status with the error envelope {"error": {code, message,
// error_type}}.
func Write(w http.ResponseWriter, status int, message, errorType string) {
	var env struct {
		Error struct {
			Code      int    `json:"code"`
			Message   string `json:"message"`
			ErrorType string `json:"error_type"`
		} `json:"error"`
	}
	env.Error.Code, env.Error.Message, env.Error.ErrorType = status, message, errorType
	body, _ := json.Marshal(env)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
