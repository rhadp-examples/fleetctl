package fleetd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime/debug"
	"strconv"

	"github.com/labstack/echo/v4"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
)

// errorTypeFor is the error_type an error answer without one gets from its
// status.
func errorTypeFor(status int) string {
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

// errorTypeMiddleware gives every error answer whose error envelope has no
// error_type one from its status, keeping code, message and an error_type a
// handler set. Answers below 400 and bodies that are not an error envelope
// pass byte for byte; only error answers are held back until complete.
//
// A returned error is answered here, through Echo's error handler, and a
// panic as apikit answers it, so that both answers pass through this
// middleware too.
func errorTypeMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			res := c.Response()
			orig := res.Writer
			w := &errorTypeWriter{ResponseWriter: orig}
			res.Writer = w
			defer func() {
				if p := recover(); p != nil {
					if p == http.ErrAbortHandler {
						panic(p)
					}
					requestID, _ := c.Get("request_id").(string)
					logrus.WithFields(logrus.Fields{
						"request_id":  requestID,
						"panic":       fmt.Sprintf("%v", p),
						"stack_trace": string(debug.Stack()),
					}).Error("panic recovered")
					if !res.Committed {
						_ = apikit.WriteAPIError(c, http.StatusInternalServerError, "internal server error")
					}
				}
				res.Writer = orig
				w.finish()
			}()

			if err := next(c); err != nil {
				c.Error(err)
			}
			return nil
		}
	}
}

// errorTypeWriter passes answers below 400 through and holds an error answer
// back until finish, which adds the error_type.
type errorTypeWriter struct {
	http.ResponseWriter
	status int // the held-back status of an error answer; 0 while passing through
	body   bytes.Buffer
}

func (w *errorTypeWriter) WriteHeader(code int) {
	if code >= http.StatusBadRequest && w.status == 0 {
		w.status = code
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *errorTypeWriter) Write(b []byte) (int, error) {
	if w.status != 0 {
		return w.body.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

// Flush flushes an answer that passes through; an error answer is sent whole
// by finish.
func (w *errorTypeWriter) Flush() {
	if w.status != 0 {
		return
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *errorTypeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// finish sends a held-back error answer with its error_type.
func (w *errorTypeWriter) finish() {
	if w.status == 0 {
		return
	}
	body := withErrorType(w.body.Bytes(), w.status)
	if w.Header().Get("Content-Length") != "" {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.ResponseWriter.WriteHeader(w.status)
	_, _ = w.ResponseWriter.Write(body)
}

// withErrorType returns body with an error_type from status when body is an
// error envelope, {"error": {"code": …, …}}, without a non-empty one, and
// body unchanged otherwise.
func withErrorType(body []byte, status int) []byte {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return body
	}
	var detail map[string]json.RawMessage
	if err := json.Unmarshal(envelope["error"], &detail); err != nil || detail == nil {
		return body
	}
	if _, ok := detail["code"]; !ok {
		return body
	}
	var existing string
	if raw, ok := detail["error_type"]; ok && json.Unmarshal(raw, &existing) == nil && existing != "" {
		return body
	}

	errorType, err := json.Marshal(errorTypeFor(status))
	if err != nil {
		return body
	}
	detail["error_type"] = errorType
	if envelope["error"], err = json.Marshal(detail); err != nil {
		return body
	}
	out, err := json.Marshal(envelope)
	if err != nil {
		return body
	}
	if bytes.HasSuffix(body, []byte("\n")) {
		out = append(out, '\n')
	}
	return out
}
