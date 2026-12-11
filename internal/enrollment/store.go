// Package enrollment is how a device joins the fleet: the one-time
// enrollment tokens an operator issues, each of which admits one enrollment
// request, and the enrollment requests devices send with them. It keeps its
// tables in the fleet service's database, serves the operator's side under
// /api/v1 and the device's side under /enroll.
package enrollment

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/fleets"
)

// The states of an enrollment token. A token is used once an enrollment
// request has used it, revoked once an operator has revoked it, expired once
// its expiry has passed, and unused otherwise, in that order: a used or
// revoked token stays so past its expiry.
const (
	TokenUnused  = "unused"
	TokenUsed    = "used"
	TokenRevoked = "revoked"
	TokenExpired = "expired"
)

// The states of an enrollment request: Pending until an operator decides,
// then Approved or Rejected.
const (
	StatePending  = "Pending"
	StateApproved = "Approved"
	StateRejected = "Rejected"
)

// MaxPending is how many enrollment requests may be Pending at once; a
// request beyond them is ErrTooManyPending.
const MaxPending = 1000

// tokenPrefix starts every plaintext, so that a person or a secret scanner
// can tell an enrollment token from other secrets.
const tokenPrefix = "fet_"

// tokenBytes is how many random bytes a plaintext carries.
const tokenBytes = 32

// ErrInvalidToken is the error of UseToken for a plaintext that admits no
// enrollment request: no token has it, or the token is used, revoked or
// expired.
var ErrInvalidToken = errors.New("invalid enrollment token")

// ErrUnknownRequest is the error for a DID no enrollment request has.
var ErrUnknownRequest = errors.New("unknown enrollment request")

// ErrDIDInUse is the error of SubmitRequest for a DID that an enrollment
// request or a device has already.
var ErrDIDInUse = errors.New("did in use")

// ErrTooManyPending is the error of SubmitRequest while MaxPending
// enrollment requests are Pending.
var ErrTooManyPending = errors.New("too many pending enrollment requests")

// ErrUnknownToken is the error for an id no enrollment token has.
var ErrUnknownToken = errors.New("unknown enrollment token")

// ErrInvalidCursor is the error of ListTokens for an after that is not a
// key of TokenListKey.
var ErrInvalidCursor = errors.New("invalid cursor: not a cursor the fleet service issued for this list")

// TokenStateError is the error of RevokeToken for a token that is not
// unused: State is the state it is in.
type TokenStateError struct {
	State string
}

func (e *TokenStateError) Error() string {
	return fmt.Sprintf("the enrollment token is %s", e.State)
}

// IssuedToken is an enrollment token as its creation answers it: the only
// time its plaintext, Token, is known to the fleet service.
type IssuedToken struct {
	ID        string    `json:"id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// Token is an enrollment token as the fleet service keeps it, without its
// plaintext. UsedBy is the DID of the enrollment request that used it, nil
// while it is not used.
type Token struct {
	ID        string    `json:"id"`
	State     string    `json:"state"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
	UsedBy    *string   `json:"used_by"`
}

// Request is an enrollment request: the DID of the device that sent it, its
// state, the device type and architecture it named, the reason of its
// rejection (nil unless it is Rejected), when it was sent and when an
// operator decided it (nil while it is Pending). CSR is the PEM certificate
// signing request it carried, which no answer holds.
type Request struct {
	DID          string     `json:"did"`
	State        string     `json:"state"`
	DeviceType   string     `json:"device_type"`
	Architecture string     `json:"architecture"`
	Reason       *string    `json:"reason"`
	RequestedAt  time.Time  `json:"requested_at"`
	DecidedAt    *time.Time `json:"decided_at"`
	CSR          string     `json:"-"`
}

// Store is the enrollment in the fleet service's database.
type Store struct {
	db *apikit.DB
	// now is the clock that creation times are taken from and that expiries
	// are measured against.
	now func() time.Time
}

// NewStore returns the enrollment in db, creating its tables when they do not
// exist. now is the clock creation times are taken from and expiries
// measured against, nil for time.Now.
func NewStore(db *apikit.DB, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS enrollment_tokens (
		id         TEXT PRIMARY KEY,
		token_hash TEXT NOT NULL UNIQUE,
		created_ns INTEGER NOT NULL,
		expires_ns INTEGER NOT NULL,
		revoked_ns INTEGER,
		used_by    TEXT,
		used_ns    INTEGER
	)`); err != nil {
		return nil, fmt.Errorf("creating enrollment token table: %w", err)
	}
	if _, err := db.SqlDB.Exec(`CREATE INDEX IF NOT EXISTS enrollment_tokens_created ON enrollment_tokens (created_ns, id)`); err != nil {
		return nil, fmt.Errorf("creating enrollment token index: %w", err)
	}
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS enrollment_requests (
		did          TEXT PRIMARY KEY,
		state        TEXT NOT NULL,
		device_type  TEXT NOT NULL,
		architecture TEXT NOT NULL,
		csr          TEXT NOT NULL,
		token_id     TEXT NOT NULL,
		reason       TEXT,
		requested_ns INTEGER NOT NULL,
		decided_ns   INTEGER
	)`); err != nil {
		return nil, fmt.Errorf("creating enrollment request table: %w", err)
	}
	if _, err := db.SqlDB.Exec(`CREATE INDEX IF NOT EXISTS enrollment_requests_state ON enrollment_requests (state)`); err != nil {
		return nil, fmt.Errorf("creating enrollment request index: %w", err)
	}
	return &Store{db: db, now: now}, nil
}

// CreateTokens makes count enrollment tokens at the clock's time, each
// expiring ttl later, and returns them with their plaintexts, which the
// store does not keep: it keeps only the SHA-256 hash of each. It makes all
// of them or, on an error, none.
func (s *Store) CreateTokens(ctx context.Context, count int, ttl time.Duration) ([]IssuedToken, error) {
	now := s.now().UTC()
	tokens := make([]IssuedToken, 0, count)
	for range count {
		id, err := randomText(12, hex.EncodeToString)
		if err != nil {
			return nil, err
		}
		plaintext, err := randomText(tokenBytes, base64.RawURLEncoding.EncodeToString)
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, IssuedToken{
			ID: "et_" + id, Token: tokenPrefix + plaintext, ExpiresAt: now.Add(ttl), CreatedAt: now,
		})
	}
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, t := range tokens {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO enrollment_tokens (id, token_hash, created_ns, expires_ns) VALUES (?, ?, ?, ?)`,
				t.ID, hashToken(t.Token), t.CreatedAt.UnixNano(), t.ExpiresAt.UnixNano()); err != nil {
				return fmt.Errorf("adding enrollment token: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return tokens, nil
}

// ListTokens returns at most limit enrollment tokens newest first, starting
// after the token whose list key, as TokenListKey gives it, is after; an
// empty after starts at the newest. Each token's state is worked out at the
// clock's time. An after that is not such a key is ErrInvalidCursor.
func (s *Store) ListTokens(ctx context.Context, after string, limit int) ([]Token, error) {
	where := ""
	args := []any{}
	if after != "" {
		createdNS, id, err := parseTokenListKey(after)
		if err != nil {
			return nil, err
		}
		where = `WHERE created_ns < ? OR (created_ns = ? AND id < ?)`
		args = append(args, createdNS, createdNS, id)
	}
	args = append(args, limit)
	rows, err := s.db.SqlDB.QueryContext(ctx,
		`SELECT `+tokenColumns+` FROM enrollment_tokens `+where+` ORDER BY created_ns DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing enrollment tokens: %w", err)
	}
	defer rows.Close()
	now := s.now()
	tokens := []Token{}
	for rows.Next() {
		t, err := scanToken(rows, now)
		if err != nil {
			return nil, fmt.Errorf("reading enrollment token: %w", err)
		}
		tokens = append(tokens, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing enrollment tokens: %w", err)
	}
	return tokens, nil
}

// RevokeToken revokes the enrollment token id at the clock's time, so that
// it admits no enrollment request. An id no token has is ErrUnknownToken,
// and a token that is not unused a *TokenStateError naming its state; each
// changes nothing.
func (s *Store) RevokeToken(ctx context.Context, id string) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		t, err := scanToken(tx.QueryRowContext(ctx,
			`SELECT `+tokenColumns+` FROM enrollment_tokens WHERE id = ?`, id), now)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnknownToken
		}
		if err != nil {
			return fmt.Errorf("reading enrollment token: %w", err)
		}
		if t.State != TokenUnused {
			return &TokenStateError{State: t.State}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE enrollment_tokens SET revoked_ns = ? WHERE id = ?`, now.UnixNano(), id); err != nil {
			return fmt.Errorf("revoking enrollment token: %w", err)
		}
		return nil
	})
}

// UseToken uses the enrollment token whose plaintext is plaintext for the
// enrollment request of did, in tx, and returns the token's id: from then on
// the token is used by did and admits no other request. A plaintext that no
// unused token has at the clock's time is ErrInvalidToken, and uses nothing.
func (s *Store) UseToken(ctx context.Context, tx *sql.Tx, plaintext, did string) (string, error) {
	now := s.now().UnixNano()
	var id string
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM enrollment_tokens
		 WHERE token_hash = ? AND used_by IS NULL AND revoked_ns IS NULL AND expires_ns > ?`,
		hashToken(plaintext), now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrInvalidToken
	}
	if err != nil {
		return "", fmt.Errorf("reading enrollment token: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE enrollment_tokens SET used_by = ?, used_ns = ?
		 WHERE id = ? AND used_by IS NULL AND revoked_ns IS NULL AND expires_ns > ?`,
		did, now, id, now)
	if err != nil {
		return "", fmt.Errorf("using enrollment token: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", fmt.Errorf("using enrollment token: %w", err)
	} else if n != 1 {
		return "", ErrInvalidToken
	}
	return id, nil
}

// SubmitRequest stores r, an enrollment request that carries the token
// plaintext, as Pending at the clock's time and uses the token up for it, in
// one transaction, and returns the request as stored. r.CSR is the PEM
// signing request, which the caller has checked.
//
// A request with the token, DID and signing request of one stored before is
// a repeat: it returns the stored request, in whatever state it is now, and
// changes nothing. Otherwise a plaintext that admits no request is
// ErrInvalidToken, a DID that an enrollment request or a device has is
// ErrDIDInUse, and a request while MaxPending are Pending is
// ErrTooManyPending, in that order; each stores nothing and uses no token.
func (s *Store) SubmitRequest(ctx context.Context, token string, r Request) (Request, error) {
	var stored Request
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		repeat, err := scanRequest(tx.QueryRowContext(ctx,
			`SELECT `+requestColumns+` FROM enrollment_requests
			 WHERE did = ? AND csr = ? AND token_id = (SELECT id FROM enrollment_tokens WHERE token_hash = ?)`,
			r.DID, r.CSR, hashToken(token)))
		if err == nil {
			stored = repeat
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading enrollment request %s: %w", r.DID, err)
		}

		tokenID, err := s.UseToken(ctx, tx, token, r.DID)
		if err != nil {
			return err
		}
		var requested int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM enrollment_requests WHERE did = ?`, r.DID).Scan(&requested); err != nil {
			return fmt.Errorf("reading enrollment request %s: %w", r.DID, err)
		}
		if requested > 0 {
			return ErrDIDInUse
		}
		if exists, err := fleets.DeviceExists(ctx, tx, r.DID); err != nil {
			return err
		} else if exists {
			return ErrDIDInUse
		}
		var pending int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM enrollment_requests WHERE state = ?`, StatePending).Scan(&pending); err != nil {
			return fmt.Errorf("counting pending enrollment requests: %w", err)
		}
		if pending >= MaxPending {
			return ErrTooManyPending
		}

		stored = Request{
			DID: r.DID, State: StatePending, DeviceType: r.DeviceType, Architecture: r.Architecture,
			RequestedAt: s.now().UTC(), CSR: r.CSR,
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO enrollment_requests (did, state, device_type, architecture, csr, token_id, requested_ns)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			stored.DID, stored.State, stored.DeviceType, stored.Architecture, stored.CSR, tokenID,
			stored.RequestedAt.UnixNano()); err != nil {
			return fmt.Errorf("adding enrollment request %s: %w", r.DID, err)
		}
		return nil
	})
	if err != nil {
		return Request{}, err
	}
	return stored, nil
}

// Request returns the enrollment request of did, or ErrUnknownRequest.
func (s *Store) Request(ctx context.Context, did string) (Request, error) {
	r, err := scanRequest(s.db.SqlDB.QueryRowContext(ctx,
		`SELECT `+requestColumns+` FROM enrollment_requests WHERE did = ?`, did))
	if errors.Is(err, sql.ErrNoRows) {
		return Request{}, ErrUnknownRequest
	}
	if err != nil {
		return Request{}, fmt.Errorf("reading enrollment request %s: %w", did, err)
	}
	return r, nil
}

// requestColumns are the columns scanRequest reads, in its order.
const requestColumns = `did, state, device_type, architecture, reason, requested_ns, decided_ns, csr`

// scanRequest reads an enrollment request of requestColumns.
func scanRequest(row interface{ Scan(...any) error }) (Request, error) {
	var (
		r           Request
		reason      sql.NullString
		requestedNS int64
		decidedNS   sql.NullInt64
	)
	if err := row.Scan(&r.DID, &r.State, &r.DeviceType, &r.Architecture, &reason, &requestedNS, &decidedNS, &r.CSR); err != nil {
		return Request{}, err
	}
	r.RequestedAt = time.Unix(0, requestedNS).UTC()
	if reason.Valid {
		r.Reason = &reason.String
	}
	if decidedNS.Valid {
		at := time.Unix(0, decidedNS.Int64).UTC()
		r.DecidedAt = &at
	}
	return r, nil
}

// TokenListKey is the key the list of enrollment tokens is ordered by,
// newest first, for a cursor to carry: the creation time and the id.
func TokenListKey(t Token) string {
	return fmt.Sprintf("%020d:%s", t.CreatedAt.UnixNano(), t.ID)
}

// parseTokenListKey splits a key of TokenListKey into its creation time and
// id.
func parseTokenListKey(key string) (int64, string, error) {
	ns, id, ok := strings.Cut(key, ":")
	createdNS, err := strconv.ParseInt(ns, 10, 64)
	if !ok || err != nil || id == "" {
		return 0, "", ErrInvalidCursor
	}
	return createdNS, id, nil
}

// tokenColumns are the columns scanToken reads, in its order.
const tokenColumns = `id, created_ns, expires_ns, revoked_ns, used_by`

// scanToken reads a token of tokenColumns and works out its state at now.
func scanToken(row interface{ Scan(...any) error }, now time.Time) (Token, error) {
	var (
		t                    Token
		createdNS, expiresNS int64
		revokedNS            sql.NullInt64
		usedBy               sql.NullString
	)
	if err := row.Scan(&t.ID, &createdNS, &expiresNS, &revokedNS, &usedBy); err != nil {
		return Token{}, err
	}
	t.CreatedAt = time.Unix(0, createdNS).UTC()
	t.ExpiresAt = time.Unix(0, expiresNS).UTC()
	switch {
	case usedBy.Valid:
		t.State = TokenUsed
		t.UsedBy = &usedBy.String
	case revokedNS.Valid:
		t.State = TokenRevoked
	case expiresNS <= now.UnixNano():
		t.State = TokenExpired
	default:
		t.State = TokenUnused
	}
	return t, nil
}

// hashToken is the one-way hash the store keeps of a plaintext: hexadecimal
// SHA-256. A plaintext carries 256 random bits, so a hash without a salt
// gives it no more away than guessing would.
func hashToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// randomText returns n random bytes in the encoding encode gives.
func randomText(n int, encode func([]byte) string) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("reading random bytes: %w", err)
	}
	return encode(b), nil
}
