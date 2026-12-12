// Package approvals is the operator's side of the changes devices hold back:
// the held changes of each device's last report, kept in a table of their
// own in the fleet service's database, and the operator's decision on each,
// which the device is given with its desired state.
//
// A device in the update mode safe holds back every change that restarts an
// app or reboots the device, and lists each in its report under an id it
// makes. A change is pending while the device's last report lists it; an
// operator approves or denies a pending change, and the decision stays until
// a report no longer lists the change. The ids a device ever listed are kept
// until the device is deleted, so that a change that is over can be told
// from one that never was.
package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/txsvc/apikit"

	"github.com/txsvc/fleetctl/internal/fleets"
)

// The decisions an operator makes on a pending change.
const (
	Approved = "approved"
	Denied   = "denied"
)

// The states a change a device holds back is reported in: waiting for an
// approval, or denied by the operator and staged still.
const (
	StateAwaitingApproval = "AwaitingApproval"
	StateDenied           = "Denied"
)

// What a device reports is the device's word, and its ids end up in URLs
// and in the audit log, so what is taken of a report is bounded.
const (
	// MaxChanges is how many held changes are taken of one report: its
	// first ones.
	MaxChanges = 256
	// MaxIDLength is the longest id a held change may have, in characters.
	MaxIDLength = 200
	// maxTextLength is how many characters are kept of a change's kind,
	// target, summary and reason.
	maxTextLength = 256
	// maxKept is how many ids are kept for one device before the ids of its
	// changes that are over are forgotten.
	maxKept = 1024
)

var (
	// ErrUnknownDevice is the error for a DID no device has.
	ErrUnknownDevice = errors.New("unknown device")
	// ErrUnknownChange is the error for an id the device never listed.
	ErrUnknownChange = errors.New("unknown change")
	// ErrNotPending is the error for a change an earlier report of the
	// device listed and its last one does not.
	ErrNotPending = errors.New("the change is not pending")
)

// Entry is a pending change: what the device's last report said of it, and
// the operator's decision on it, nil while there is none.
type Entry struct {
	DID string `json:"did"`
	// ID is the id the device gave the change.
	ID string `json:"id"`
	// Kind, Target and Summary say what the change would do, in the
	// device's words: app or os, the app's name or os, and one line.
	Kind    string `json:"kind"`
	Target  string `json:"target"`
	Summary string `json:"summary"`
	// State is AwaitingApproval or Denied, and Reason why the change waits,
	// nil when the device gave none.
	State  string  `json:"state"`
	Reason *string `json:"reason"`
	// Decision is approved or denied, DecidedBy the user who decided,
	// admin-token for the admin token, and DecidedAt when, RFC 3339 in UTC.
	Decision  *string `json:"decision"`
	DecidedBy *string `json:"decided_by"`
	DecidedAt *string `json:"decided_at"`
}

// Store is the held changes of the devices and the decisions on them, in
// the fleet service's database.
type Store struct {
	db  *apikit.DB
	now func() time.Time
}

// NewStore returns the held changes in db, creating their table when it
// does not exist. db is the database the devices are in. now is the clock a
// decision's time is taken from, nil for time.Now.
//
// The table approvals has one row for each id a device listed: did and
// change_id, which name it; kind, target, summary, state and reason as the
// device last reported them; pending, 1 while the device's last report
// lists the change; and decision, decided_by and decided_at, each NULL
// without a decision.
func NewStore(db *apikit.DB, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS approvals (
		did        TEXT NOT NULL,
		change_id  TEXT NOT NULL,
		kind       TEXT NOT NULL,
		target     TEXT NOT NULL,
		summary    TEXT NOT NULL,
		state      TEXT NOT NULL,
		reason     TEXT,
		pending    INTEGER NOT NULL,
		decision   TEXT,
		decided_by TEXT,
		decided_at TEXT,
		PRIMARY KEY (did, change_id)
	)`); err != nil {
		return nil, fmt.Errorf("creating approvals table: %w", err)
	}
	return &Store{db: db, now: now}, nil
}

// held is a held change as a report lists it.
type held struct {
	id, kind, target, summary, state string
	reason                           *string
}

// heldChanges returns the held changes the report lists under changes, in
// their order: each entry that is an object with a string id of 1 to
// MaxIDLength of the characters A-Z, a-z, 0-9, ".", "_" and "-" and the
// state AwaitingApproval or Denied. Any other entry is none, as is every
// entry after MaxChanges of them and one whose id an earlier entry has. Of
// its kind, target, summary and reason, each is taken when it is a string,
// cut to maxTextLength characters. A report that is no object, or whose
// changes are no list, lists none.
func heldChanges(report []byte) []held {
	var inventory struct {
		Changes []json.RawMessage `json:"changes"`
	}
	if err := json.Unmarshal(report, &inventory); err != nil {
		return nil
	}
	var found []held
	seen := map[string]bool{}
	for _, raw := range inventory.Changes {
		if len(found) == MaxChanges {
			break
		}
		var entry map[string]json.RawMessage
		if err := json.Unmarshal(raw, &entry); err != nil || entry == nil {
			continue
		}
		id, ok := text(entry["id"])
		if !ok || !ValidID(id) || seen[id] {
			continue
		}
		state, _ := text(entry["state"])
		if state != StateAwaitingApproval && state != StateDenied {
			continue
		}
		seen[id] = true
		h := held{id: id, state: state}
		h.kind, _ = text(entry["kind"])
		h.target, _ = text(entry["target"])
		h.summary, _ = text(entry["summary"])
		if reason, ok := text(entry["reason"]); ok {
			h.reason = &reason
		}
		h.kind, h.target, h.summary = cut(h.kind), cut(h.target), cut(h.summary)
		if h.reason != nil {
			*h.reason = cut(*h.reason)
		}
		found = append(found, h)
	}
	return found
}

// text returns the string the JSON value raw is, and whether it is one.
func text(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// cut returns the first maxTextLength characters of s.
func cut(s string) string {
	n := 0
	for i := range s {
		if n == maxTextLength {
			return s[:i]
		}
		n++
	}
	return s
}

// ValidID reports whether id can be the id of a held change: 1 to
// MaxIDLength of the characters A-Z, a-z, 0-9, ".", "_" and "-".
func ValidID(id string) bool {
	if id == "" || len(id) > MaxIDLength || !utf8.ValidString(id) {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// kept is a row of a device: a change as last reported, and whether it is
// pending.
type kept struct {
	held
	pending bool
}

// querier is what reads rows: the database, or a transaction of it.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// keptOf reads the rows of the device did, by their ids.
func keptOf(ctx context.Context, q querier, did string) (map[string]kept, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT change_id, kind, target, summary, state, reason, pending FROM approvals WHERE did = ?`, did)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[string]kept{}
	for rows.Next() {
		var (
			k      kept
			reason sql.NullString
		)
		if err := rows.Scan(&k.id, &k.kind, &k.target, &k.summary, &k.state, &reason, &k.pending); err != nil {
			return nil, err
		}
		if reason.Valid {
			k.reason = &reason.String
		}
		found[k.id] = k
	}
	return found, rows.Err()
}

// same reports whether the rows stored say what the report lists: every
// listed change is pending as listed, and no other change is pending.
func same(stored map[string]kept, listed []held) bool {
	pending := 0
	for _, k := range stored {
		if k.pending {
			pending++
		}
	}
	if pending != len(listed) {
		return false
	}
	for _, h := range listed {
		k, ok := stored[h.id]
		if !ok || !k.pending || k.kind != h.kind || k.target != h.target || k.summary != h.summary || k.state != h.state ||
			(k.reason == nil) != (h.reason == nil) || (k.reason != nil && *k.reason != *h.reason) {
			return false
		}
	}
	return true
}

// Observe works in report, the report of the device did that was just kept
// as its last one. Each held change the report lists (heldChanges) is
// pending from now on, as the report says it, and keeps the decision it
// has; one that was not pending before is pending without a decision. Every
// other change of the device is over: it loses its decision and is no
// longer pending. A report that lists what the one before listed writes
// nothing. Nothing is kept for a DID no device has.
//
// The ids of the changes that are over are kept, until the device has more
// than maxKept ids: those of its changes that are over are forgotten then.
func (s *Store) Observe(ctx context.Context, did string, report []byte) error {
	listed := heldChanges(report)
	stored, err := keptOf(ctx, s.db.SqlDB, did)
	if err != nil {
		return fmt.Errorf("reading the held changes of device %s: %w", did, err)
	}
	if same(stored, listed) {
		return nil
	}
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		exists, err := fleets.DeviceExists(ctx, tx, did)
		if err != nil || !exists {
			return err
		}
		// The rows are read again: a decision may have been made since.
		stored, err := keptOf(ctx, tx, did)
		if err != nil {
			return err
		}
		ids := map[string]bool{}
		for _, h := range listed {
			ids[h.id] = true
			// A change that is over has no decision, so one that is listed
			// again is pending without one.
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO approvals (did, change_id, kind, target, summary, state, reason, pending)
				 VALUES (?, ?, ?, ?, ?, ?, ?, 1)
				 ON CONFLICT (did, change_id) DO UPDATE SET kind = excluded.kind, target = excluded.target,
				 	summary = excluded.summary, state = excluded.state, reason = excluded.reason, pending = 1`,
				did, h.id, h.kind, h.target, h.summary, h.state, h.reason); err != nil {
				return err
			}
		}
		total := len(listed)
		for id, k := range stored {
			if ids[id] {
				continue
			}
			total++
			if !k.pending {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE approvals SET pending = 0, decision = NULL, decided_by = NULL, decided_at = NULL
				 WHERE did = ? AND change_id = ?`, did, id); err != nil {
				return err
			}
		}
		if total > maxKept {
			if _, err := tx.ExecContext(ctx, `DELETE FROM approvals WHERE did = ? AND pending = 0`, did); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("keeping the held changes of device %s: %w", did, err)
	}
	return nil
}

// DeviceDeleted forgets every change of the device did, inside the
// transaction tx that deletes the device.
func (s *Store) DeviceDeleted(ctx context.Context, tx *sql.Tx, did string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM approvals WHERE did = ?`, did); err != nil {
		return fmt.Errorf("deleting the held changes of device %s: %w", did, err)
	}
	return nil
}

// entryColumns are the columns scanEntry reads, in its order.
const entryColumns = `did, change_id, kind, target, summary, state, reason, decision, decided_by, decided_at`

// scanEntry reads one row of entryColumns.
func scanEntry(row interface{ Scan(...any) error }) (Entry, error) {
	var (
		e                                      Entry
		reason, decision, decidedBy, decidedAt sql.NullString
	)
	if err := row.Scan(&e.DID, &e.ID, &e.Kind, &e.Target, &e.Summary, &e.State, &reason, &decision, &decidedBy, &decidedAt); err != nil {
		return Entry{}, err
	}
	for _, f := range []struct {
		from sql.NullString
		to   **string
	}{{reason, &e.Reason}, {decision, &e.Decision}, {decidedBy, &e.DecidedBy}, {decidedAt, &e.DecidedAt}} {
		if f.from.Valid {
			value := f.from.String
			*f.to = &value
		}
	}
	return e, nil
}

// List returns at most limit pending changes, in the order of their DIDs
// and then their ids, that come after the change afterID of the device
// afterDID; both empty start at the first. With did, only that device's
// changes are listed. It reads the rows kept of the reports, not the
// reports.
func (s *Store) List(ctx context.Context, did, afterDID, afterID string, limit int) ([]Entry, error) {
	where := `pending = 1 AND (did > ? OR (did = ? AND change_id > ?))`
	args := []any{afterDID, afterDID, afterID}
	if did != "" {
		where += ` AND did = ?`
		args = append(args, did)
	}
	rows, err := s.db.SqlDB.QueryContext(ctx,
		`SELECT `+entryColumns+` FROM approvals WHERE `+where+` ORDER BY did, change_id LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("listing held changes: %w", err)
	}
	defer rows.Close()
	entries := []Entry{}
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, fmt.Errorf("reading held change: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing held changes: %w", err)
	}
	return entries, nil
}

// Decide stores decision, Approved or Denied, on the pending change id of
// the device did, made by the user by at the clock's time, in place of the
// decision the change had, and returns the change with it. A DID no device
// has is ErrUnknownDevice, an id the device never listed ErrUnknownChange,
// and a change the device's last report no longer lists ErrNotPending; each
// stores nothing.
func (s *Store) Decide(ctx context.Context, did, id, decision, by string) (Entry, error) {
	if decision != Approved && decision != Denied {
		return Entry{}, fmt.Errorf("deciding change %s of device %s: %q is no decision", id, did, decision)
	}
	at := s.now().UTC().Format(time.RFC3339)
	var entry Entry
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		exists, err := fleets.DeviceExists(ctx, tx, did)
		if err != nil {
			return err
		}
		if !exists {
			return ErrUnknownDevice
		}
		var pending bool
		err = tx.QueryRowContext(ctx, `SELECT pending FROM approvals WHERE did = ? AND change_id = ?`, did, id).Scan(&pending)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrUnknownChange
		case err != nil:
			return fmt.Errorf("reading change %s of device %s: %w", id, did, err)
		case !pending:
			return ErrNotPending
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE approvals SET decision = ?, decided_by = ?, decided_at = ? WHERE did = ? AND change_id = ?`,
			decision, by, at, did, id); err != nil {
			return fmt.Errorf("deciding change %s of device %s: %w", id, did, err)
		}
		entry, err = scanEntry(tx.QueryRowContext(ctx,
			`SELECT `+entryColumns+` FROM approvals WHERE did = ? AND change_id = ?`, did, id))
		if err != nil {
			return fmt.Errorf("reading change %s of device %s: %w", id, did, err)
		}
		return nil
	})
	if err != nil {
		return Entry{}, err
	}
	return entry, nil
}

// Decisions returns the decisions stored for the device did, as the device
// is given them with its desired state: one for each pending change that
// has one, in the order of the ids, and an empty list for none.
func (s *Store) Decisions(ctx context.Context, did string) ([]fleets.DeliveredApproval, error) {
	rows, err := s.db.SqlDB.QueryContext(ctx,
		`SELECT change_id, decision FROM approvals WHERE did = ? AND pending = 1 AND decision IS NOT NULL ORDER BY change_id`, did)
	if err != nil {
		return nil, fmt.Errorf("reading the decisions of device %s: %w", did, err)
	}
	defer rows.Close()
	decisions := []fleets.DeliveredApproval{}
	for rows.Next() {
		var d fleets.DeliveredApproval
		if err := rows.Scan(&d.ID, &d.Decision); err != nil {
			return nil, fmt.Errorf("reading the decisions of device %s: %w", did, err)
		}
		decisions = append(decisions, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the decisions of device %s: %w", did, err)
	}
	return decisions, nil
}
