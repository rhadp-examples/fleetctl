package enrollment

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
)

// The error types enrollment's handlers name themselves; the fleet service
// gives every other refusal one from its status.
const (
	errorTypeInvalidRequest = "invalid-request"
	errorTypeUnknownToken   = "unknown-enrollment-token"
	errorTypeWrongState     = "wrong-state"
	errorTypeUnavailable    = "unavailable"
	errorTypeInternal       = "internal"
)

// tokenList is the name of the list of enrollment tokens, which its cursors
// carry.
const tokenList = "enrollment-tokens"

// The limits of a creation of enrollment tokens, and what it makes when the
// request leaves them out.
const (
	defaultTokenCount = 1
	maxTokenCount     = 100
	defaultTokenTTL   = 24 * time.Hour
	minTokenTTL       = time.Minute
	maxTokenTTL       = 7 * 24 * time.Hour
)

// dayTTL is a ttl given in whole days, such as 7d.
var dayTTL = regexp.MustCompile(`^([0-9]+)d$`)

// Register adds the routes of the enrollment tokens to api, the fleet
// service's API group, whose routes run behind apikit's authentication.
func Register(api *echo.Group, store *Store) {
	h := &handlers{store: store}
	api.POST("/enrollment-tokens", h.createTokens)
	api.GET("/enrollment-tokens", h.listTokens)
	api.DELETE("/enrollment-tokens/:id", h.revokeToken)
}

// handlers serves enrollment from its store.
type handlers struct {
	store *Store
}

// tokenBody is the body of POST /enrollment-tokens: how many tokens to make
// and how long each is valid, each nil when it was not given.
type tokenBody struct {
	Count *int    `json:"count"`
	TTL   *string `json:"ttl"`
}

// createTokens serves POST /enrollment-tokens for credentials with
// enrollments:write: it makes the tokens the body asks for and answers each
// with its plaintext, which nothing answers again, with 201. Its audit entry
// names the token it made, or the collection when it made several.
func (h *handlers) createTokens(c echo.Context) error {
	if err := apikit.RequirePermission(c, "enrollments", "write"); err != nil {
		return err
	}
	var body tokenBody
	if err := catalog.DecodeBody(c.Request().Body, &body); err != nil {
		return invalidRequest(c, err)
	}
	count, ttl, err := body.parse()
	if err != nil {
		return invalidRequest(c, err)
	}
	tokens, err := h.store.CreateTokens(c.Request().Context(), count, ttl)
	if err != nil {
		return writeFailed(c, err)
	}
	resource := tokenList
	if len(tokens) == 1 {
		resource = tokenList + "/" + tokens[0].ID
	}
	audit.Name(c, "enrollment-token.create", resource)
	return c.JSON(http.StatusCreated, map[string]any{"items": tokens})
}

// listTokens serves GET /enrollment-tokens for credentials with
// enrollments:read: a page of the enrollment tokens newest first, as limit
// and cursor ask, each with its state and none with its plaintext.
func (h *handlers) listTokens(c echo.Context) error {
	if err := apikit.RequirePermission(c, "enrollments", "read"); err != nil {
		return err
	}
	q, err := catalog.ParseListQuery(c.QueryParams(), tokenList)
	if err != nil {
		return invalidRequest(c, err)
	}
	tokens, err := h.store.ListTokens(c.Request().Context(), q.After, q.Limit+1)
	if errors.Is(err, ErrInvalidCursor) {
		return invalidRequest(c, err)
	}
	if err != nil {
		return readFailed(c, err)
	}
	return c.JSON(http.StatusOK, catalog.NewPage(tokenList, q, tokens, TokenListKey))
}

// revokeToken serves DELETE /enrollment-tokens/:id for credentials with
// enrollments:write: it revokes an unused token and answers 204 with no
// body.
func (h *handlers) revokeToken(c echo.Context) error {
	if err := apikit.RequirePermission(c, "enrollments", "write"); err != nil {
		return err
	}
	id := c.Param("id")
	err := h.store.RevokeToken(c.Request().Context(), id)
	var wrong *TokenStateError
	switch {
	case errors.Is(err, ErrUnknownToken):
		return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
			fmt.Sprintf("unknown enrollment token %q", id), errorTypeUnknownToken)
	case errors.As(err, &wrong):
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict,
			fmt.Sprintf("enrollment token %q is %s; only an unused token can be revoked", id, wrong.State), errorTypeWrongState)
	case err != nil:
		return writeFailed(c, err)
	}
	audit.Name(c, "enrollment-token.revoke", tokenList+"/"+id)
	return c.NoContent(http.StatusNoContent)
}

// parse checks b and returns the count and the ttl it asks for, the defaults
// for those it leaves out. Its error names the field it cannot use.
func (b tokenBody) parse() (int, time.Duration, error) {
	count, ttl := defaultTokenCount, defaultTokenTTL
	if b.Count != nil {
		if *b.Count < 1 || *b.Count > maxTokenCount {
			return 0, 0, fmt.Errorf("invalid count: %d is not an integer from 1 to %d", *b.Count, maxTokenCount)
		}
		count = *b.Count
	}
	if b.TTL != nil {
		d, err := parseTTL(*b.TTL)
		if err != nil || d < minTokenTTL || d > maxTokenTTL {
			return 0, 0, fmt.Errorf("invalid ttl: %q is not a duration from 1m to 7d, such as 24h or 7d", *b.TTL)
		}
		ttl = d
	}
	return count, ttl, nil
}

// parseTTL reads a duration as time.ParseDuration does, or a whole number of
// days such as 7d.
func parseTTL(s string) (time.Duration, error) {
	if m := dayTTL.FindStringSubmatch(s); m != nil {
		days, err := strconv.Atoi(m[1])
		if err != nil || time.Duration(days) > maxTokenTTL/(24*time.Hour) {
			return 0, errors.New("more days than a token may last")
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return time.ParseDuration(s)
}

// invalidRequest answers 400 invalid-request with err's message.
func invalidRequest(c echo.Context, err error) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), errorTypeInvalidRequest)
}

// writeFailed logs err, a change that could not be written, and answers 503
// unavailable.
func writeFailed(c echo.Context, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error("enrollment change not written")
	return apikit.WriteAPIErrorWithType(c, http.StatusServiceUnavailable,
		"the change could not be written to the database; try again later", errorTypeUnavailable)
}

// readFailed logs err, a read of the database that failed, and answers 500
// internal.
func readFailed(c echo.Context, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error("enrollment read failed")
	return apikit.WriteAPIErrorWithType(c, http.StatusInternalServerError, "internal server error", errorTypeInternal)
}
