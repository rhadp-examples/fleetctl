package enrollment

import (
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/txsvc/fleetctl/internal/pki"
)

// DefaultCAOverlap is how long an overlap lasts unless the fleet service is
// started with another length: 30 days.
const DefaultCAOverlap = 720 * time.Hour

// Overlap is the time after the CA was replaced in which certificates under
// the old and the new CA both count.
type Overlap struct {
	// StartedAt is when the fleet service first saw the new CA, and EndsAt
	// when the old CA stops counting.
	StartedAt time.Time
	EndsAt    time.Time
	// OldCA is the CA device certificates were issued under before the
	// replacement, and NewCA the one they are issued under since: the first
	// certificate of the CA file as it was last recorded.
	OldCA *x509.Certificate
	NewCA *x509.Certificate
}

// CAChange says what WatchCA found.
type CAChange int

// What WatchCA finds.
const (
	// CAUnchanged: the CA of the file is the one recorded as current.
	CAUnchanged CAChange = iota
	// CARecorded: no CA was recorded, and the file's is now, without an
	// overlap: the first start on a database.
	CARecorded
	// CAOverlapStarted: the file's CA is another than the one recorded, and
	// an overlap started.
	CAOverlapStarted
	// CAReplacedDuringOverlap: the file's CA is another than the one
	// recorded while an overlap runs, which stays as it is.
	CAReplacedDuringOverlap
)

// createOverlapTable creates the table of the CA the fleet service recorded
// as current and of the overlap, one row, when it does not exist: with the
// overlap, while one runs, and with the mark that an overlap ended and the
// server certificates are not all under the current CA yet.
func createOverlapTable(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ca_overlap (
		id         INTEGER PRIMARY KEY CHECK (id = 1),
		current_ca TEXT NOT NULL,
		old_ca     TEXT,
		started_ns INTEGER,
		ends_ns    INTEGER,
		reissue    INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		return fmt.Errorf("creating the CA overlap table: %w", err)
	}
	// A database whose table was made before an overlap could end lacks the
	// column that says the server certificates are still to be issued anew.
	var has int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('ca_overlap') WHERE name = 'reissue'`).Scan(&has); err != nil {
		return fmt.Errorf("reading the columns of the CA overlap table: %w", err)
	}
	if has == 0 {
		if _, err := db.Exec(`ALTER TABLE ca_overlap ADD COLUMN reissue INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("adding the column reissue to the CA overlap table: %w", err)
		}
	}
	return nil
}

// recordedCA is the row of the CA overlap table: the CA recorded as current
// and, while an overlap runs, the old CA with the overlap's start and end.
type recordedCA struct {
	current *x509.Certificate
	old     *x509.Certificate
	started time.Time
	ends    time.Time
}

// readRecordedCA reads the recorded CA through db, nil when none is recorded
// yet.
func readRecordedCA(ctx context.Context, db interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}) (*recordedCA, error) {
	var (
		current           string
		old               sql.NullString
		startedNS, endsNS sql.NullInt64
	)
	err := db.QueryRowContext(ctx, `SELECT current_ca, old_ca, started_ns, ends_ns FROM ca_overlap WHERE id = 1`).
		Scan(&current, &old, &startedNS, &endsNS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the recorded CA: %w", err)
	}
	certs, err := pki.ParseCertificates([]byte(current))
	if err != nil {
		return nil, fmt.Errorf("reading the recorded CA: %w", err)
	}
	recorded := &recordedCA{current: certs[0]}
	if old.Valid {
		if certs, err = pki.ParseCertificates([]byte(old.String)); err != nil {
			return nil, fmt.Errorf("reading the recorded old CA: %w", err)
		}
		recorded.old = certs[0]
		recorded.started, recorded.ends = time.Unix(0, startedNS.Int64).UTC(), time.Unix(0, endsNS.Int64).UTC()
	}
	return recorded, nil
}

// fileCA is the CA of the file of CA certificates: its first certificate,
// which device certificates are issued under. Its error is that of
// TrustedCAs for a file that is not set or cannot be used.
func (s *Store) fileCA() (*x509.Certificate, error) {
	certs, err := s.fileCAs()
	if err != nil {
		return nil, err
	}
	return certs[0], nil
}

// WatchCA compares the first certificate of the file of CA certificates with
// the CA recorded as current, records what it finds, and says what that was,
// with the file's CA.
//
// With no CA recorded it records the file's, without an overlap. When the
// file's is another than the one recorded, it starts an overlap: the former
// CA is the old one from then on, kept with its certificate, the file's is
// the current one, and the overlap ends length after the clock's time,
// DefaultCAOverlap when length is 0. Whatever an overlap before it left to
// issue anew (ReissueDue) is left no more: the server certificates stay as
// they are while an overlap runs, and its end marks them again. When an
// overlap runs already, the file's CA becomes the current one and the
// overlap's old CA, start and end stay as they are. The overlap is in the database: it is the same after a
// restart and for every fleet service on the database.
//
// A file that is not set or cannot be read is the error of TrustedCAs, and
// nothing is recorded.
func (s *Store) WatchCA(ctx context.Context, length time.Duration) (CAChange, *x509.Certificate, error) {
	if length <= 0 {
		length = DefaultCAOverlap
	}
	ca, err := s.fileCA()
	if err != nil {
		return CAUnchanged, nil, err
	}
	// Most looks find nothing new, and take no lock for it.
	recorded, err := readRecordedCA(ctx, s.db.SqlDB)
	if err != nil {
		return CAUnchanged, nil, err
	}
	if recorded != nil && recorded.current.Equal(ca) {
		return CAUnchanged, ca, nil
	}
	change := CAUnchanged
	pem := string(pki.EncodeCertificates([]*x509.Certificate{ca}))
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		// Another fleet service on the database may have recorded it since.
		recorded, err := readRecordedCA(ctx, tx)
		if err != nil {
			return err
		}
		switch {
		case recorded == nil:
			change = CARecorded
			_, err = tx.ExecContext(ctx, `INSERT INTO ca_overlap (id, current_ca) VALUES (1, ?)`, pem)
		case recorded.current.Equal(ca):
			change = CAUnchanged
		case recorded.old != nil:
			change = CAReplacedDuringOverlap
			_, err = tx.ExecContext(ctx, `UPDATE ca_overlap SET current_ca = ? WHERE id = 1`, pem)
		default:
			change = CAOverlapStarted
			started := s.now().UTC()
			_, err = tx.ExecContext(ctx, `UPDATE ca_overlap SET current_ca = ?, old_ca = ?, started_ns = ?, ends_ns = ?, reissue = 0 WHERE id = 1`,
				pem, string(pki.EncodeCertificates([]*x509.Certificate{recorded.current})),
				started.UnixNano(), started.Add(length).UnixNano())
		}
		if err != nil {
			return fmt.Errorf("recording the CA: %w", err)
		}
		return nil
	})
	if err != nil {
		return CAUnchanged, nil, err
	}
	return change, ca, nil
}

// Overlap returns the overlap that runs, nil when none does. It waits for no
// change that is being written.
func (s *Store) Overlap(ctx context.Context) (*Overlap, error) {
	recorded, err := readRecordedCA(ctx, s.db.SqlDB)
	if err != nil || recorded == nil || recorded.old == nil {
		return nil, err
	}
	return &Overlap{StartedAt: recorded.started, EndsAt: recorded.ends, OldCA: recorded.old, NewCA: recorded.current}, nil
}

// EndOverlap ends the overlap that runs when its end is reached by the
// store's clock, and returns it; nil when none runs or its end is still
// ahead. From then on the old CA is recorded nowhere: TrustedCAs is the
// certificates of the file alone, and Overlap nil. The same write marks the
// server certificates as still to be issued anew under the current CA
// (ReissueDue), which stays until Reissued or until the next overlap starts.
// A fleet service that asks nobody for them calls Reissued at once. Of
// several fleet services on one database, one ends the overlap and the
// others find it ended.
func (s *Store) EndOverlap(ctx context.Context) (*Overlap, error) {
	// Most looks find nothing to end, and take no lock for it.
	recorded, err := readRecordedCA(ctx, s.db.SqlDB)
	if err != nil || recorded == nil || recorded.old == nil || s.now().Before(recorded.ends) {
		return nil, err
	}
	var ended *Overlap
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		recorded, err := readRecordedCA(ctx, tx)
		if err != nil {
			return err
		}
		if recorded == nil || recorded.old == nil || s.now().Before(recorded.ends) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ca_overlap SET old_ca = NULL, started_ns = NULL, ends_ns = NULL, reissue = 1 WHERE id = 1`); err != nil {
			return fmt.Errorf("ending the overlap: %w", err)
		}
		ended = &Overlap{StartedAt: recorded.started, EndsAt: recorded.ends, OldCA: recorded.old, NewCA: recorded.current}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ended, nil
}

// ReissueDue returns the CA the server certificates are still to be issued
// anew under: the CA recorded as current, from the end of an overlap until
// Reissued or until the next overlap starts; nil when nothing is due, and
// while an overlap runs, in which they stay under the old CA. It waits for
// no change that is being written.
func (s *Store) ReissueDue(ctx context.Context) (*x509.Certificate, error) {
	var due bool
	err := s.db.SqlDB.QueryRowContext(ctx, `SELECT reissue FROM ca_overlap WHERE id = 1`).Scan(&due)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !due) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading whether the server certificates are to be issued anew: %w", err)
	}
	recorded, err := readRecordedCA(ctx, s.db.SqlDB)
	if err != nil || recorded == nil || recorded.old != nil {
		return nil, err
	}
	return recorded.current, nil
}

// Reissued records that every server certificate is under ca, so that
// ReissueDue is nil from now on. It records nothing when the CA recorded as
// current is another than ca by now: what was found then is not about that
// one.
func (s *Store) Reissued(ctx context.Context, ca *x509.Certificate) error {
	pem := string(pki.EncodeCertificates([]*x509.Certificate{ca}))
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE ca_overlap SET reissue = 0 WHERE id = 1 AND current_ca = ?`, pem); err != nil {
			return fmt.Errorf("recording that the server certificates were issued anew: %w", err)
		}
		return nil
	})
}
