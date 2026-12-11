// Package audit is the fleet service's audit log: one entry per change an
// operator made through the REST API, kept for 90 days in a table of its own
// in the fleet service's database.
package audit

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
)

// Retention is how long an entry is kept: an entry this old is never listed
// and is removed by Purge.
const Retention = 90 * 24 * time.Hour

// DefaultLimit is the number of entries a page holds when the caller names
// none; MaxLimit is the most a caller may ask for.
const (
	DefaultLimit = 100
	MaxLimit     = 1000
)

// ErrInvalidCursor is the error of List for a cursor it did not issue.
var ErrInvalidCursor = errors.New("invalid cursor: not a cursor this service issued")

// cursorVersion prefixes the id a cursor carries, so that a later format can
// tell its own cursors from these.
const cursorVersion = "v1:"

// Credential is the credential a change was made with: its kind (admin_token,
// api_key or pat) and its key or token id, empty for the admin token.
type Credential struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// Entry is one change: when, by whom, with which credential, what was done to
// what, and the id of the request that did it. Ids ascend in the order the
// entries were made.
type Entry struct {
	ID         int64      `json:"id"`
	Time       time.Time  `json:"time"`
	User       string     `json:"user"`
	Credential Credential `json:"credential"`
	Action     string     `json:"action"`
	Resource   string     `json:"resource"`
	RequestID  string     `json:"request_id"`
}

// Filter selects entries. Every field set must match: Since, made at or after
// it; User, made by that user; Resource, on that resource or one below it
// (resource "users" matches "users" and "users/42", not "users-x"). Limit is
// the size of the page, DefaultLimit when 0. Cursor continues after the page
// that returned it.
type Filter struct {
	Since    time.Time
	User     string
	Resource string
	Limit    int
	Cursor   string
}

// Page is one page of entries, newest first, with the cursor of the next page
// when more entries match.
type Page struct {
	Items      []Entry `json:"items"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

// Store is the audit log in a database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// NewStore returns the audit log in db, creating its table when it does not
// exist. now is the clock entries are made and aged by; nil is time.Now.
func NewStore(db *sql.DB, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS audit_entries (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		time_ns         INTEGER NOT NULL,
		user_id         TEXT NOT NULL,
		credential_kind TEXT NOT NULL,
		credential_id   TEXT NOT NULL,
		action          TEXT NOT NULL,
		resource        TEXT NOT NULL,
		request_id      TEXT NOT NULL
	)`); err != nil {
		return nil, fmt.Errorf("creating audit table: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS audit_entries_time ON audit_entries (time_ns)`); err != nil {
		return nil, fmt.Errorf("creating audit index: %w", err)
	}
	return &Store{db: db, now: now}, nil
}

// Record adds e at the clock's time, ignoring e's ID and Time, and returns the
// entry as stored.
func (s *Store) Record(ctx context.Context, e Entry) (Entry, error) {
	e.Time = s.now().UTC()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_entries (time_ns, user_id, credential_kind, credential_id, action, resource, request_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.Time.UnixNano(), e.User, e.Credential.Kind, e.Credential.ID, e.Action, e.Resource, e.RequestID)
	if err != nil {
		return Entry{}, fmt.Errorf("recording audit entry: %w", err)
	}
	if e.ID, err = res.LastInsertId(); err != nil {
		return Entry{}, fmt.Errorf("recording audit entry: %w", err)
	}
	return e, nil
}

// List returns the entries f selects, newest first, never one older than
// Retention. A cursor List did not issue is ErrInvalidCursor.
func (s *Store) List(ctx context.Context, f Filter) (Page, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}

	where := []string{"time_ns > ?"}
	args := []any{s.cutoff()}
	if f.Cursor != "" {
		before, err := decodeCursor(f.Cursor)
		if err != nil {
			return Page{}, err
		}
		where = append(where, "id < ?")
		args = append(args, before)
	}
	if !f.Since.IsZero() {
		where = append(where, "time_ns >= ?")
		args = append(args, f.Since.UnixNano())
	}
	if f.User != "" {
		where = append(where, "user_id = ?")
		args = append(args, f.User)
	}
	if f.Resource != "" {
		// Compared exactly: LIKE would ignore case and need its wildcards escaped.
		where = append(where, "(resource = ? OR substr(resource, 1, length(?)) = ?)")
		below := f.Resource + "/"
		args = append(args, f.Resource, below, below)
	}
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, time_ns, user_id, credential_kind, credential_id, action, resource, request_id
		 FROM audit_entries WHERE `+strings.Join(where, " AND ")+`
		 ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return Page{}, fmt.Errorf("listing audit entries: %w", err)
	}
	defer rows.Close()

	page := Page{Items: []Entry{}}
	for rows.Next() {
		var e Entry
		var ns int64
		if err := rows.Scan(&e.ID, &ns, &e.User, &e.Credential.Kind, &e.Credential.ID, &e.Action, &e.Resource, &e.RequestID); err != nil {
			return Page{}, fmt.Errorf("reading audit entry: %w", err)
		}
		e.Time = time.Unix(0, ns).UTC()
		page.Items = append(page.Items, e)
	}
	if err := rows.Err(); err != nil {
		return Page{}, fmt.Errorf("listing audit entries: %w", err)
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor = encodeCursor(page.Items[limit-1].ID)
	}
	return page, nil
}

// Purge removes every entry Retention old or older and returns how many it
// removed.
func (s *Store) Purge(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM audit_entries WHERE time_ns <= ?`, s.cutoff())
	if err != nil {
		return 0, fmt.Errorf("removing old audit entries: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("removing old audit entries: %w", err)
	}
	return n, nil
}

// cutoff is the time, in Unix nanoseconds, at or before which an entry is
// Retention old.
func (s *Store) cutoff() int64 {
	return s.now().Add(-Retention).UnixNano()
}

// encodeCursor returns the cursor of the page after the entry id: opaque to
// callers, base64url of "v1:<id>".
func encodeCursor(id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(cursorVersion + strconv.FormatInt(id, 10)))
}

// decodeCursor returns the id a cursor of encodeCursor carries.
func decodeCursor(cursor string) (int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, ErrInvalidCursor
	}
	digits, ok := strings.CutPrefix(string(raw), cursorVersion)
	if !ok {
		return 0, ErrInvalidCursor
	}
	id, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != digits {
		return 0, ErrInvalidCursor
	}
	return id, nil
}

// nameKey is the key of the echo.Context value Name stores.
const nameKey = "audit.name"

// named is what a handler named its request.
type named struct {
	action, resource string
}

// Name names the action and the resource of the request c, such as
// "device-type.create" and "device-types/demo-a", for its audit entry. A
// handler calls it before it answers; without it the entry holds the
// request's method with its route and the request's path below /api/v1.
func Name(c echo.Context, action, resource string) {
	c.Set(nameKey, named{action: action, resource: resource})
}

// Named returns the action and the resource a handler named for c, and
// whether one did.
func Named(c echo.Context) (action, resource string, ok bool) {
	n, ok := c.Get(nameKey).(named)
	return n.action, n.resource, ok
}
