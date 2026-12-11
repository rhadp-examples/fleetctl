// Package apierr holds the error envelope of the fleet service's answers and
// the error_type an error answer gets from its status, shared by the fleet
// service, the TLS proxy in front of it and fleetctl.
package apierr

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// TypeFor is the error_type an error answer without one gets from its status.
func TypeFor(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid-request"
	case http.StatusUnauthorized:
		return "unauthenticated"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not-found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusRequestEntityTooLarge:
		return "too-large"
	case http.StatusTooManyRequests:
		return "rate-limited"
	case http.StatusServiceUnavailable:
		return "unavailable"
	}
	if status >= 500 {
		return "internal"
	}
	return "invalid-request"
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
