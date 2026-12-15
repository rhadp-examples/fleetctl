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
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/txsvc/apikit"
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

// The states of an enrollment request: pending until an operator decides,
// then approved or rejected.
const (
	StatePending  = "pending"
	StateApproved = "approved"
	StateRejected = "rejected"
)

// MaxPending is how many enrollment requests may be Pending at once; a
// request beyond them is ErrTooManyPending.
const MaxPending = 1000

// MaxReasonLength is how many characters the reason of a denial may have.
const MaxReasonLength = 500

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

// ErrInvalidReason is the error of Deny for a reason that is empty or longer
// than MaxReasonLength characters.
var ErrInvalidReason = fmt.Errorf("invalid reason: give a reason of 1 to %d characters", MaxReasonLength)

// ErrUnknownToken is the error for an id no enrollment token has.
var ErrUnknownToken = errors.New("unknown enrollment token")

// ErrInvalidCursor is the error of ListTokens and ListRequests for an after
// that is not a key of their list.
var ErrInvalidCursor = errors.New("invalid cursor: not a cursor the fleet service issued for this list")

// TokenStateError is the error of RevokeToken for a token that is not
// unused: State is the state it is in.
type TokenStateError struct {
	State string
}

func (e *TokenStateError) Error() string {
	return fmt.Sprintf("the enrollment token is %s", e.State)
}

// RequestStateError is the error of a decision on an enrollment request
// that is not in the state the decision needs: State is the state it is in.
type RequestStateError struct {
	State string
}

func (e *RequestStateError) Error() string {
	return fmt.Sprintf("the enrollment request is %s", e.State)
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
// signing request it carried, and Certificate the PEM certificate issued for
// it once it is Approved; no list answers either.
type Request struct {
	DID          string     `json:"did"`
	State        string     `json:"state"`
	DeviceType   string     `json:"device_type"`
	Architecture string     `json:"architecture"`
	Reason       *string    `json:"reason"`
	RequestedAt  time.Time  `json:"requested_at"`
	DecidedAt    *time.Time `json:"decided_at"`
	CSR          string     `json:"-"`
	Certificate  string     `json:"-"`
}

// Store is the enrollment in the fleet service's database.
type Store struct {
	db *apikit.DB
	// fleets is the device store an approved request adds its device to.
	fleets *fleets.Store
	// now is the clock that creation times are taken from and that expiries
	// are measured against.
	now func() time.Time
	// signer issues the certificate of an approved request, and signTimeout
	// is how long an approval waits for it.
	signer      Signer
	signTimeout time.Duration
	// settings name the file of the CA certificates the fleet service
	// trusts.
	settings Settings
	// lookAtCA looks at that file at once, for a certificate that tells of a
	// CA not seen in it yet (OnUnseenCA); nil for none.
	lookAtCA func()
}

// NewStore returns the enrollment in db, creating its tables when they do not
// exist. fl is the device store in the same database, which an approval adds
// its device to; the store registers with it to remove the enrollment
// request of a device that is deleted, so that the DID can enroll again. now
// is the clock creation times are taken from and expiries measured against,
// nil for time.Now. signer issues the certificates of approved requests and
// of renewals, and an approval waits signTimeout for it, DefaultSignTimeout
// when 0. settings name the file of the CA certificates the fleet service
// trusts (TrustedCAs), whose first is the CA it records as current and
// starts an overlap for when it is replaced (WatchCA).
//
// A device no certificate is recorded for, as every device of a database
// made before certificates were recorded, gets what the certificate of its
// approved enrollment request says, when it has one and the CA certificates
// can be read; else it is left as it is, for the next start.
func NewStore(db *apikit.DB, fl *fleets.Store, now func() time.Time, signer Signer, signTimeout time.Duration, settings Settings) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	if signTimeout <= 0 {
		signTimeout = DefaultSignTimeout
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
		decided_ns   INTEGER,
		certificate  TEXT
	)`); err != nil {
		return nil, fmt.Errorf("creating enrollment request table: %w", err)
	}
	if _, err := db.SqlDB.Exec(`CREATE INDEX IF NOT EXISTS enrollment_requests_state ON enrollment_requests (state)`); err != nil {
		return nil, fmt.Errorf("creating enrollment request index: %w", err)
	}
	// A database made while the states were capitalized holds them so.
	if _, err := db.SqlDB.Exec(`UPDATE enrollment_requests SET state = lower(state) WHERE state IN ('Pending', 'Approved', 'Rejected')`); err != nil {
		return nil, fmt.Errorf("lowercasing the states of the enrollment requests: %w", err)
	}
	if _, err := db.SqlDB.Exec(`CREATE INDEX IF NOT EXISTS enrollment_requests_requested ON enrollment_requests (requested_ns, did)`); err != nil {
		return nil, fmt.Errorf("creating enrollment request index: %w", err)
	}
	if err := createOverlapTable(db.SqlDB); err != nil {
		return nil, err
	}
	s := &Store{db: db, fleets: fl, now: now, signer: signer, signTimeout: signTimeout, settings: settings}
	if fl != nil {
		fl.OnDeviceDelete(s.deviceDeleted)
		if err := s.recordEnrollmentCertificates(context.Background()); err != nil {
			return nil, err
		}
	}
	return s, nil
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
		createdNS, id, err := parseListKey(after)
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

// ListRequests returns at most limit enrollment requests newest first, only
// those in state when it is not empty, starting after the request whose list
// key, as RequestListKey gives it, is after; an empty after starts at the
// newest. An after that is not such a key is ErrInvalidCursor.
func (s *Store) ListRequests(ctx context.Context, state, after string, limit int) ([]Request, error) {
	var conds []string
	args := []any{}
	if state != "" {
		conds = append(conds, `state = ?`)
		args = append(args, state)
	}
	if after != "" {
		requestedNS, did, err := parseListKey(after)
		if err != nil {
			return nil, err
		}
		conds = append(conds, `(requested_ns < ? OR (requested_ns = ? AND did < ?))`)
		args = append(args, requestedNS, requestedNS, did)
	}
	where := ""
	if len(conds) > 0 {
		where = `WHERE ` + strings.Join(conds, ` AND `)
	}
	args = append(args, limit)
	rows, err := s.db.SqlDB.QueryContext(ctx,
		`SELECT `+requestColumns+` FROM enrollment_requests `+where+` ORDER BY requested_ns DESC, did DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing enrollment requests: %w", err)
	}
	defer rows.Close()
	requests := []Request{}
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, fmt.Errorf("reading enrollment request: %w", err)
		}
		requests = append(requests, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing enrollment requests: %w", err)
	}
	return requests, nil
}

// Approve approves the Pending enrollment request of did: it has the signer
// issue the certificate for the request's key, then, in one transaction,
// adds the device with the request's device type and labels (nil for none),
// records with it when the certificate expires and the CA it is under,
// stores the certificate and sets the request Approved at the clock's time.
// It returns the request as stored.
//
// A DID no request has is ErrUnknownRequest; a request that is not Pending
// a *RequestStateError naming its state; a label that breaks the rule for
// labels an error of fleets.ErrInvalidDevice naming it; a device type that
// does not exist catalog.ErrUnknownDeviceType, checked before the signer is
// asked; a signer that cannot issue, does not answer within the store's
// timeout, or issues a certificate under no CA the fleet service trusts, an
// error of ErrSignerUnavailable; and a DID a device has already
// fleets.ErrDeviceExists. Each leaves the request Pending, with no device and
// no certificate stored.
func (s *Store) Approve(ctx context.Context, did string, labels map[string]string) (Request, error) {
	r, err := s.Request(ctx, did)
	if err != nil {
		return Request{}, err
	}
	if r.State != StatePending {
		return Request{}, &RequestStateError{State: r.State}
	}
	if err := fleets.CheckLabels(labels); err != nil {
		return Request{}, err
	}
	if err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		return catalog.DeviceTypeExists(ctx, tx, r.DeviceType)
	}); err != nil {
		return Request{}, err
	}
	csr, err := parseCSR(r.CSR)
	if err != nil {
		return Request{}, fmt.Errorf("reading the signing request of %s: %w", did, err)
	}
	cert, err := s.sign(ctx, csr, did, s.signTimeout, "approval")
	if err != nil {
		return Request{}, err
	}
	issued, err := s.issued(ctx, cert)
	if err != nil {
		return Request{}, err
	}

	var stored Request
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := s.inState(ctx, tx, did, StatePending); err != nil {
			return err
		}
		if _, err := s.fleets.AddDeviceIn(ctx, tx, fleets.Device{DID: did, DeviceType: r.DeviceType, Labels: labels}); err != nil {
			return err
		}
		if err := s.fleets.SetCertificateIn(ctx, tx, did, issued); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE enrollment_requests SET state = ?, reason = NULL, decided_ns = ?, certificate = ? WHERE did = ?`,
			StateApproved, s.now().UnixNano(), string(cert), did); err != nil {
			return fmt.Errorf("approving enrollment request %s: %w", did, err)
		}
		stored, err = s.requestIn(ctx, tx, did)
		return err
	})
	if err != nil {
		return Request{}, err
	}
	// The device was added inside the transaction above; what follows the
	// devices is told now that it is committed.
	s.fleets.DevicesChanged()
	return stored, nil
}

// Deny rejects the Pending enrollment request of did with reason, 1 to
// MaxReasonLength characters, at the clock's time, and returns it as
// stored. It stays Rejected until it is reopened; its token stays used. A
// DID no request has is ErrUnknownRequest, a request that is not Pending a
// *RequestStateError naming its state, and a reason that is empty or too
// long ErrInvalidReason; each changes nothing.
func (s *Store) Deny(ctx context.Context, did, reason string) (Request, error) {
	return s.decide(ctx, did, StatePending, func(tx *sql.Tx) error {
		if reason == "" || utf8.RuneCountInString(reason) > MaxReasonLength {
			return ErrInvalidReason
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE enrollment_requests SET state = ?, reason = ?, decided_ns = ? WHERE did = ?`,
			StateRejected, reason, s.now().UnixNano(), did); err != nil {
			return fmt.Errorf("rejecting enrollment request %s: %w", did, err)
		}
		return nil
	})
}

// Reopen sets the Rejected enrollment request of did back to Pending, with
// no reason and no decision, and returns it as stored; the device needs no
// new token. A DID no request has is ErrUnknownRequest, and a request that
// is not Rejected a *RequestStateError naming its state; either changes
// nothing.
func (s *Store) Reopen(ctx context.Context, did string) (Request, error) {
	return s.decide(ctx, did, StateRejected, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE enrollment_requests SET state = ?, reason = NULL, decided_ns = NULL WHERE did = ?`,
			StatePending, did); err != nil {
			return fmt.Errorf("reopening enrollment request %s: %w", did, err)
		}
		return nil
	})
}

// decide runs change on the enrollment request of did in one transaction
// when the request is in state, and returns the request as stored after it.
// A DID no request has is ErrUnknownRequest, and a request in another state
// a *RequestStateError; an error of change is returned as it is. Each
// changes nothing.
func (s *Store) decide(ctx context.Context, did, state string, change func(tx *sql.Tx) error) (Request, error) {
	var stored Request
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := s.inState(ctx, tx, did, state); err != nil {
			return err
		}
		if err := change(tx); err != nil {
			return err
		}
		var err error
		stored, err = s.requestIn(ctx, tx, did)
		return err
	})
	if err != nil {
		return Request{}, err
	}
	return stored, nil
}

// inState returns nil when the enrollment request of did is in state, read
// in tx; ErrUnknownRequest when there is none, and a *RequestStateError
// naming its state when it is in another.
func (s *Store) inState(ctx context.Context, tx *sql.Tx, did, state string) error {
	r, err := s.requestIn(ctx, tx, did)
	if err != nil {
		return err
	}
	if r.State != state {
		return &RequestStateError{State: r.State}
	}
	return nil
}

// requestIn returns the enrollment request of did, read in tx, or
// ErrUnknownRequest.
func (s *Store) requestIn(ctx context.Context, tx *sql.Tx, did string) (Request, error) {
	r, err := scanRequest(tx.QueryRowContext(ctx,
		`SELECT `+requestColumns+` FROM enrollment_requests WHERE did = ?`, did))
	if errors.Is(err, sql.ErrNoRows) {
		return Request{}, ErrUnknownRequest
	}
	if err != nil {
		return Request{}, fmt.Errorf("reading enrollment request %s: %w", did, err)
	}
	return r, nil
}

// sign has the signer issue the certificate of did for csr's key, waiting
// at most limit, also for a signer that does not heed its context, and
// returns it as PEM. A signer that fails, answers no certificate or does not
// answer in time, and a caller whose ctx ends first, is an error of
// ErrSignerUnavailable whose message says which; what names what the
// certificate is for, an approval or a renewal.
func (s *Store) sign(ctx context.Context, csr *x509.CertificateRequest, did string, limit time.Duration, what string) ([]byte, error) {
	if s.signer == nil {
		return nil, fmt.Errorf("%w: no signer is configured", ErrSignerUnavailable)
	}
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	type result struct {
		cert []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		cert, err := s.signer.Sign(ctx, csr, did)
		done <- result{cert, err}
	}()
	select {
	case <-ctx.Done():
		if err := caller.Err(); err != nil {
			return nil, fmt.Errorf("%w: the %s was cancelled before the signer answered: %v", ErrSignerUnavailable, what, err)
		}
		return nil, fmt.Errorf("%w: no certificate within %s", ErrSignerUnavailable, limit)
	case r := <-done:
		switch {
		case errors.Is(r.err, ErrSignerUnavailable):
			return nil, r.err
		case r.err != nil:
			return nil, fmt.Errorf("%w: %v", ErrSignerUnavailable, r.err)
		}
		if block, _ := pem.Decode(r.cert); block == nil || block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("%w: the signer answered no PEM certificate", ErrSignerUnavailable)
		}
		return r.cert, nil
	}
}

// deviceDeleted removes the enrollment request of did, a device deleted in
// tx, so that the DID can enroll again with a new token.
func (s *Store) deviceDeleted(ctx context.Context, tx *sql.Tx, did string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM enrollment_requests WHERE did = ?`, did); err != nil {
		return fmt.Errorf("removing the enrollment request of %s: %w", did, err)
	}
	return nil
}

// parseCSR parses the PEM signing request text, as SubmitRequest stored it.
func parseCSR(text string) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("stored signing request is not PEM")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing stored signing request: %w", err)
	}
	return csr, nil
}

// RequestListKey is the key the list of enrollment requests is ordered by,
// newest first, for a cursor to carry: the time of the request and the DID.
func RequestListKey(r Request) string {
	return fmt.Sprintf("%020d:%s", r.RequestedAt.UnixNano(), r.DID)
}

// requestColumns are the columns scanRequest reads, in its order.
const requestColumns = `did, state, device_type, architecture, reason, requested_ns, decided_ns, csr, certificate`

// scanRequest reads an enrollment request of requestColumns.
func scanRequest(row interface{ Scan(...any) error }) (Request, error) {
	var (
		r           Request
		reason      sql.NullString
		requestedNS int64
		decidedNS   sql.NullInt64
		certificate sql.NullString
	)
	if err := row.Scan(&r.DID, &r.State, &r.DeviceType, &r.Architecture, &reason, &requestedNS, &decidedNS, &r.CSR, &certificate); err != nil {
		return Request{}, err
	}
	r.Certificate = certificate.String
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

// parseListKey splits a key of TokenListKey or RequestListKey into its time
// and its id or DID.
func parseListKey(key string) (int64, string, error) {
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
