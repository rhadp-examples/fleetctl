package fleetd

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
)

// serveWithErrorTypes answers one request to handler on a bare Echo with the
// error-type middleware and apikit's error handler, as the fleet service
// wires them.
func serveWithErrorTypes(handler echo.HandlerFunc) *httptest.ResponseRecorder {
	e := echo.New()
	e.HTTPErrorHandler = apikit.HTTPErrorHandler
	e.Use(errorTypeMiddleware())
	e.GET("/", handler)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	return rec
}

func TestErrorAnswerGetsErrorTypeFromStatus(t *testing.T) {
	tests := []struct {
		status int
		want   string
	}{
		{400, "invalid-request"},
		{401, "unauthenticated"},
		{403, "forbidden"},
		{404, "not-found"},
		{409, "conflict"},
		{413, "too-large"},
		{418, "invalid-request"},
		{429, "rate-limited"},
		{500, "internal"},
		{502, "internal"},
		{503, "unavailable"},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.status), func(t *testing.T) {
			rec := serveWithErrorTypes(func(c echo.Context) error {
				return apikit.WriteAPIError(c, tt.status, "m")
			})

			if rec.Code != tt.status {
				t.Errorf("status %d, want %d", rec.Code, tt.status)
			}
			var e errorBody
			decode(t, rec.Body.Bytes(), &e)
			if e.Error.Code != tt.status || e.Error.Message != "m" || e.Error.ErrorType != tt.want {
				t.Errorf("error %+v, want code %d, message m, error_type %s", e.Error, tt.status, tt.want)
			}
			if cl := rec.Header().Get("Content-Length"); cl != "" && cl != strconv.Itoa(rec.Body.Len()) {
				t.Errorf("Content-Length %s, body has %d bytes", cl, rec.Body.Len())
			}
		})
	}
}

func TestReturnedErrorGetsErrorType(t *testing.T) {
	tests := []struct {
		name    string
		handler echo.HandlerFunc
		status  int
		message string
		want    string
	}{
		{
			name:    "permission check refused",
			handler: func(c echo.Context) error { return echo.NewHTTPError(http.StatusForbidden, "forbidden") },
			status:  http.StatusForbidden,
			message: "forbidden",
			want:    "forbidden",
		},
		{
			name:    "plain error",
			handler: func(c echo.Context) error { return errors.New("broken") },
			status:  http.StatusInternalServerError,
			message: "internal server error",
			want:    "internal",
		},
		{
			name:    "handler panicked",
			handler: func(c echo.Context) error { panic("boom") },
			status:  http.StatusInternalServerError,
			message: "internal server error",
			want:    "internal",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := serveWithErrorTypes(tt.handler)

			if rec.Code != tt.status {
				t.Errorf("status %d, want %d", rec.Code, tt.status)
			}
			var e errorBody
			decode(t, rec.Body.Bytes(), &e)
			if e.Error.Code != tt.status || e.Error.Message != tt.message || e.Error.ErrorType != tt.want {
				t.Errorf("error %+v, want code %d, message %q, error_type %s", e.Error, tt.status, tt.message, tt.want)
			}
		})
	}
}

func TestErrorTypeSetByHandlerIsKept(t *testing.T) {
	rec := serveWithErrorTypes(func(c echo.Context) error {
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict, "m", "in-use")
	})

	var e errorBody
	decode(t, rec.Body.Bytes(), &e)
	if rec.Code != http.StatusConflict || e.Error.Code != http.StatusConflict || e.Error.Message != "m" || e.Error.ErrorType != "in-use" {
		t.Errorf("status %d, error %+v, want 409 with code 409, message m, error_type in-use", rec.Code, e.Error)
	}
}

func TestAnswersOtherThanErrorEnvelopesPassUnchanged(t *testing.T) {
	tests := []struct {
		name    string
		handler echo.HandlerFunc
	}{
		{
			name: "success",
			handler: func(c echo.Context) error {
				return c.JSON(http.StatusOK, map[string]any{"z": 1, "a": []string{"x"}, "error": "not an envelope"})
			},
		},
		{
			name: "health body",
			handler: func(c echo.Context) error {
				return c.JSON(http.StatusServiceUnavailable, map[string]string{"status": "not ready"})
			},
		},
		{
			name: "plain text error",
			handler: func(c echo.Context) error {
				return c.String(http.StatusBadGateway, "upstream gone")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := echo.New()
			e.GET("/", tt.handler)
			want := httptest.NewRecorder()
			e.ServeHTTP(want, httptest.NewRequest(http.MethodGet, "/", nil))

			got := serveWithErrorTypes(tt.handler)

			if got.Code != want.Code {
				t.Errorf("status %d, want %d", got.Code, want.Code)
			}
			if !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
				t.Errorf("body %q, want %q", got.Body.Bytes(), want.Body.Bytes())
			}
		})
	}
}

func TestEveryRefusalOfTheServerCarriesAnErrorType(t *testing.T) {
	ts := newTestServer(t)
	userID := ts.createLocalUser(t, "agent")
	pat := ts.mustCreateToken(t, userID, "devices:read")

	tests := []struct {
		name   string
		method string
		path   string
		token  string
		body   any
		status int
		want   string
	}{
		{name: "no credential", method: http.MethodGet, path: "/api/v1/users", status: 401, want: "unauthenticated"},
		{name: "unknown credential", method: http.MethodGet, path: "/api/v1/users", token: "ak_admin_nonsense", status: 401, want: "unauthenticated"},
		{name: "token without the permission", method: http.MethodGet, path: "/api/v1/user", token: pat, status: 403, want: "forbidden"},
		{name: "unknown route", method: http.MethodGet, path: "/api/v1/nothing-here", token: ts.adminToken, status: 404, want: "not-found"},
		{name: "duplicate user", method: http.MethodPost, path: "/api/v1/users", token: ts.adminToken,
			body: map[string]string{"username": "agent", "email": "other@example.com"}, status: 409, want: "conflict"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, raw := do(t, tt.method, ts.url+tt.path, tt.token, tt.body)

			if status != tt.status {
				t.Fatalf("status %d, want %d: %s", status, tt.status, raw)
			}
			var e errorBody
			decode(t, raw, &e)
			if e.Error.Code != tt.status || e.Error.Message == "" || e.Error.ErrorType != tt.want {
				t.Errorf("error %+v, want code %d, a message and error_type %s", e.Error, tt.status, tt.want)
			}
		})
	}
}
