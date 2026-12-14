package fleetd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
)

// apiPrefix is the path the REST API is mounted under.
const apiPrefix = "/api/v1"

// adminTokenUser is the user an audit entry names for a change made with the
// admin token, which belongs to no user.
const adminTokenUser = "admin-token"

// auditWriteTimeout bounds the write of one audit entry.
const auditWriteTimeout = 5 * time.Second

// purgeInterval is how often entries past the retention are removed while the
// fleet service runs.
const purgeInterval = 24 * time.Hour

// auditRecorder records the changes operators make through the REST API, and
// counts the entries it could not write.
type auditRecorder struct {
	store    *audit.Store
	failures atomic.Int64
}

// middleware records one audit entry for each request under /api/v1 with a
// method other than GET, HEAD or OPTIONS that carried an operator credential
// and was answered with a 2xx status. It runs outside the middleware that
// answers returned errors, so it sees the status that was sent. A failure to
// write the entry is logged and counted and does not change the answer.
func (r *auditRecorder) middleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			req := c.Request()
			if !underAPI(req.URL.Path) || !changes(req.Method) {
				return next(c)
			}
			if err := next(c); err != nil {
				return err
			}
			status := c.Response().Status
			info := apikit.GetAuthInfo(c)
			if status < 200 || status > 299 || info == nil {
				return nil
			}
			r.record(c, info)
			return nil
		}
	}
}

// record writes the audit entry of the answered request c.
func (r *auditRecorder) record(c echo.Context, info *apikit.AuthInfo) {
	entry := requestEntry(c, info)
	if action, resource, ok := audit.Named(c); ok {
		entry.Action, entry.Resource = action, resource
	} else {
		entry.Action = c.Request().Method + " " + c.Path()
		entry.Resource = strings.Trim(strings.TrimPrefix(c.Request().URL.Path, apiPrefix), "/")
	}
	// The answer is sent: a caller that hangs up does not cancel the write.
	r.write(c.Request().Context(), entry)
}

// requestEntry returns an audit entry of the request c, made with the
// credential info: its user, admin-token for the admin token, its
// credential and the request's id. What was done to what is for the caller
// to say.
func requestEntry(c echo.Context, info *apikit.AuthInfo) audit.Entry {
	entry := audit.Entry{
		User:       info.UserID,
		Credential: audit.Credential{Kind: info.CredentialType, ID: firstOf(info.KeyID, info.TokenID)},
		RequestID:  c.Response().Header().Get(echo.HeaderXRequestID),
	}
	if entry.User == "" {
		entry.User = adminTokenUser
	}
	return entry
}

// recordBeside writes an audit entry of action on resource for the request
// c while it is served, beside the entry the middleware writes of the
// request itself once it is answered: with the same user, credential and
// request id. A handler calls it only for what it has done already, after
// everything that can refuse the request.
func (r *auditRecorder) recordBeside(c echo.Context, action, resource string) {
	info := apikit.GetAuthInfo(c)
	if info == nil {
		return
	}
	entry := requestEntry(c, info)
	entry.Action, entry.Resource = action, resource
	r.write(c.Request().Context(), entry)
}

// The user and the kind of credential of an audit entry that records what a
// device reported: no operator has either, so the entry cannot be taken for
// one an operator's request made.
const (
	deviceUser       = "device"
	deviceCredential = "device"
)

// recordReported writes an audit entry of action on resource that the
// report of the device did gave rise to: by the user device, with the
// device as the credential, and under no request id.
func (r *auditRecorder) recordReported(ctx context.Context, did, action, resource string) {
	r.write(ctx, audit.Entry{
		User:       deviceUser,
		Credential: audit.Credential{Kind: deviceCredential, ID: did},
		Action:     action,
		Resource:   resource,
	})
}

// write writes entry, within auditWriteTimeout and whatever becomes of ctx.
// A failure is logged and counted.
func (r *auditRecorder) write(ctx context.Context, entry audit.Entry) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWriteTimeout)
	defer cancel()
	if _, err := r.store.Record(ctx, entry); err != nil {
		r.failures.Add(1)
		logrus.WithFields(logrus.Fields{
			"request_id": entry.RequestID,
			"action":     entry.Action,
			"resource":   entry.Resource,
			"error":      err.Error(),
		}).Error("audit entry not written")
	}
}

// underAPI reports whether path is under /api/v1.
func underAPI(path string) bool {
	return path == apiPrefix || strings.HasPrefix(path, apiPrefix+"/")
}

// changes reports whether a request with method may change state.
func changes(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// registerAudit adds GET /audit to the authenticated API group, for
// credentials with the permission audit:read.
func registerAudit(api *echo.Group, store *audit.Store) {
	api.GET("/audit", func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "audit", "read"); err != nil {
			return err
		}
		filter, err := auditFilter(c)
		if err != nil {
			return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), "invalid-request")
		}
		page, err := store.List(c.Request().Context(), filter)
		if errors.Is(err, audit.ErrInvalidCursor) {
			return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), "invalid-request")
		}
		if err != nil {
			logrus.WithFields(logrus.Fields{"error": err.Error()}).Error("listing audit entries")
			return apikit.WriteAPIErrorWithType(c, http.StatusInternalServerError, "internal server error", "internal")
		}
		return c.JSON(http.StatusOK, page)
	})
}

// auditFilter reads the filter of GET /audit from its query: since (RFC
// 3339), user, resource, limit (1 to 1000) and cursor. Its error names the
// parameter it cannot use.
func auditFilter(c echo.Context) (audit.Filter, error) {
	q := c.QueryParams()
	f := audit.Filter{
		User:     q.Get("user"),
		Resource: q.Get("resource"),
		Cursor:   q.Get("cursor"),
		Limit:    audit.DefaultLimit,
	}
	if v := q.Get("since"); v != "" {
		since, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return audit.Filter{}, fmt.Errorf("invalid since: %q is not an RFC 3339 time, such as 2026-12-01T00:00:00Z", v)
		}
		f.Since = since
	}
	if q.Has("limit") {
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > audit.MaxLimit {
			return audit.Filter{}, fmt.Errorf("invalid limit: %q is not an integer from 1 to %d", q.Get("limit"), audit.MaxLimit)
		}
		f.Limit = limit
	}
	return f, nil
}

// purger removes the entries past the retention when it starts and every
// interval after, until it is stopped.
type purger struct {
	store    *audit.Store
	interval time.Duration
	stop     chan struct{}
	done     chan struct{}
	start    sync.Once
	end      sync.Once
}

// newPurger returns a purger of store that repeats the removal every interval;
// the fleet service runs it with purgeInterval.
func newPurger(store *audit.Store, interval time.Duration) *purger {
	return &purger{store: store, interval: interval, stop: make(chan struct{}), done: make(chan struct{})}
}

// run starts the removal in the background; only its first call does.
func (p *purger) run() {
	p.start.Do(func() {
		go func() {
			defer close(p.done)
			ticker := time.NewTicker(p.interval)
			defer ticker.Stop()
			for {
				p.purge()
				select {
				case <-p.stop:
					return
				case <-ticker.C:
				}
			}
		}()
	})
}

// halt stops the removal and waits until it has stopped. It returns at once
// when run was never called, and may be called more than once.
func (p *purger) halt() {
	p.end.Do(func() {
		close(p.stop)
		// A run after halt starts nothing.
		p.start.Do(func() { close(p.done) })
	})
	<-p.done
}

// purge removes the entries past the retention once, and logs what it did.
func (p *purger) purge() {
	removed, err := p.store.Purge(context.Background())
	if err != nil {
		logrus.WithFields(logrus.Fields{"error": err.Error()}).Error("audit entries past the retention not removed")
		return
	}
	if removed > 0 {
		logrus.WithFields(logrus.Fields{"removed": removed}).Info("audit entries past the retention removed")
	}
}
