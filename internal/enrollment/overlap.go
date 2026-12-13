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
// as current and of the overlap, one row, when it does not exist.
func createOverlapTable(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ca_overlap (
		id         INTEGER PRIMARY KEY CHECK (id = 1),
		current_ca TEXT NOT NULL,
		old_ca     TEXT,
		started_ns INTEGER,
		ends_ns    INTEGER
	)`); err != nil {
		return fmt.Errorf("creating the CA overlap table: %w", err)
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
	path := s.settings.CACert()
	if path == "" {
		return nil, fmt.Errorf("%w: %s is not set", ErrNoCAFile, CACertFileEnv)
	}
	certs, err := pki.ReadCertificates(path)
	if err != nil {
		return nil, fmt.Errorf("the file %s names: %w", CACertFileEnv, err)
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
// DefaultCAOverlap when length is 0. When an overlap runs already, the
// file's CA becomes the current one and the overlap's old CA, start and end
// stay as they are. The overlap is in the database: it is the same after a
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
			_, err = tx.ExecContext(ctx, `UPDATE ca_overlap SET current_ca = ?, old_ca = ?, started_ns = ?, ends_ns = ? WHERE id = 1`,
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
