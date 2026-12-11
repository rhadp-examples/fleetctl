// Package fleets is the fleet service's fleets: groups of devices of one
// device type, chosen by their labels, with the release, update mode and
// config values they share. It keeps its tables in the fleet service's
// database and serves them under /api/v1.
package fleets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/catalog"
)

// ErrFleetExists is the error of CreateFleet for a name a fleet has already.
var ErrFleetExists = errors.New("fleet exists")

// ErrUnknownFleet is the error for a name no fleet has.
var ErrUnknownFleet = errors.New("unknown fleet")

// The update modes a fleet may give its devices.
const (
	UpdateModeAutomatic = "automatic"
	UpdateModeSafe      = "safe"
)

// Fleet is a group of devices of one device type: those whose labels have
// every pair of its selector, an empty selector choosing every device of the
// type. Its members run its release (nil for none, which leaves them on their
// type's default) in its update mode, with its config values. Change is the
// number of the fleet's last change, its creation or a later one.
type Fleet struct {
	Name         string            `json:"name"`
	DeviceType   string            `json:"device_type"`
	Selector     map[string]string `json:"selector"`
	Release      *string           `json:"release"`
	UpdateMode   string            `json:"update_mode"`
	ConfigValues map[string]string `json:"config_values"`
	Change       int64             `json:"change"`
	CreatedAt    time.Time         `json:"created_at"`
}

// FleetChange is a change of a fleet: each part that is set replaces that
// part, and a part that is not set is left as it is. A fleet's name and
// device type never change.
type FleetChange struct {
	// SetRelease says whether the change carries a release; Release is then
	// the new release, nil for none.
	SetRelease bool
	Release    *string
	// Selector, when not nil, is the whole new selector; empty for none.
	Selector map[string]string
	// UpdateMode, when not nil, is the new update mode.
	UpdateMode *string
	// ConfigValues, when not nil, are all the new config values; empty for
	// none.
	ConfigValues map[string]string
}

// Store is the fleets in the fleet service's database.
type Store struct {
	db *apikit.DB
	// cat is the catalog, whose device types and releases fleets name.
	cat *catalog.Store
	now func() time.Time
}

// NewStore returns the fleets in db, creating their tables and the change
// counter's when they do not exist. cat is the catalog in the same database;
// now is the clock creation times are taken from, nil for time.Now.
func NewStore(db *apikit.DB, cat *catalog.Store, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	if err := createChangeTable(db.SqlDB); err != nil {
		return nil, err
	}
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS fleets (
		name          TEXT PRIMARY KEY,
		device_type   TEXT NOT NULL,
		selector      TEXT NOT NULL,
		release_name  TEXT,
		update_mode   TEXT NOT NULL,
		config_values TEXT NOT NULL,
		last_change   INTEGER NOT NULL,
		created_ns    INTEGER NOT NULL
	)`); err != nil {
		return nil, fmt.Errorf("creating fleet table: %w", err)
	}
	if _, err := db.SqlDB.Exec(`CREATE INDEX IF NOT EXISTS fleets_device_type ON fleets (device_type, name)`); err != nil {
		return nil, fmt.Errorf("creating fleet index: %w", err)
	}
	return &Store{db: db, cat: cat, now: now}, nil
}

// CreateFleet adds f at the clock's time under a new change number and
// returns it as stored: a nil selector or config values are empty, and an
// empty update mode is automatic. A device type that does not exist is
// catalog.ErrUnknownDeviceType, a release that does not exist
// catalog.ErrUnknownRelease, a release of another device type a
// *catalog.TypeMismatchError, and a name a fleet has already ErrFleetExists;
// each creates nothing.
func (s *Store) CreateFleet(ctx context.Context, f Fleet) (Fleet, error) {
	if f.Selector == nil {
		f.Selector = map[string]string{}
	}
	if f.ConfigValues == nil {
		f.ConfigValues = map[string]string{}
	}
	if f.UpdateMode == "" {
		f.UpdateMode = UpdateModeAutomatic
	}
	f.CreatedAt = s.now().UTC()
	selector, values, err := encodeMaps(f)
	if err != nil {
		return Fleet{}, err
	}
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := deviceTypeExists(ctx, tx, f.DeviceType); err != nil {
			return err
		}
		if f.Release != nil {
			if err := releaseOfType(ctx, tx, *f.Release, f.DeviceType); err != nil {
				return err
			}
		}
		change, err := nextChange(ctx, tx)
		if err != nil {
			return err
		}
		f.Change = change
		res, err := tx.ExecContext(ctx,
			`INSERT INTO fleets (name, device_type, selector, release_name, update_mode, config_values, last_change, created_ns)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (name) DO NOTHING`,
			f.Name, f.DeviceType, selector, nullString(f.Release), f.UpdateMode, values, f.Change, f.CreatedAt.UnixNano())
		if err != nil {
			return fmt.Errorf("creating fleet %q: %w", f.Name, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("creating fleet %q: %w", f.Name, err)
		}
		if n == 0 {
			// The transaction is rolled back, and the change number with it.
			return ErrFleetExists
		}
		return nil
	})
	if err != nil {
		return Fleet{}, err
	}
	return f, nil
}

// Fleet returns the fleet name, or ErrUnknownFleet.
func (s *Store) Fleet(ctx context.Context, name string) (Fleet, error) {
	f, err := scanFleet(s.db.SqlDB.QueryRowContext(ctx, `SELECT `+fleetColumns+` FROM fleets WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Fleet{}, ErrUnknownFleet
	}
	if err != nil {
		return Fleet{}, fmt.Errorf("reading fleet %q: %w", name, err)
	}
	return f, nil
}

// SetFleet applies ch to the fleet name under a new change number, and
// returns the fleet as stored, read in the same transaction as the change. A
// fleet that does not exist is ErrUnknownFleet, a release that does not exist
// catalog.ErrUnknownRelease, and a release of another device type than the
// fleet's a *catalog.TypeMismatchError; each changes nothing.
func (s *Store) SetFleet(ctx context.Context, name string, ch FleetChange) (Fleet, error) {
	var f Fleet
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		f, err = scanFleet(tx.QueryRowContext(ctx, `SELECT `+fleetColumns+` FROM fleets WHERE name = ?`, name))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnknownFleet
		}
		if err != nil {
			return fmt.Errorf("reading fleet %q: %w", name, err)
		}
		if ch.SetRelease {
			if ch.Release != nil {
				if err := releaseOfType(ctx, tx, *ch.Release, f.DeviceType); err != nil {
					return err
				}
			}
			f.Release = ch.Release
		}
		if ch.Selector != nil {
			f.Selector = ch.Selector
		}
		if ch.UpdateMode != nil {
			f.UpdateMode = *ch.UpdateMode
		}
		if ch.ConfigValues != nil {
			f.ConfigValues = ch.ConfigValues
		}
		selector, values, err := encodeMaps(f)
		if err != nil {
			return err
		}
		if f.Change, err = nextChange(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE fleets SET selector = ?, release_name = ?, update_mode = ?, config_values = ?, last_change = ? WHERE name = ?`,
			selector, nullString(f.Release), f.UpdateMode, values, f.Change, name); err != nil {
			return fmt.Errorf("changing fleet %q: %w", name, err)
		}
		return nil
	})
	if err != nil {
		return Fleet{}, err
	}
	return f, nil
}

// DeleteFleet removes the fleet name under a new change number, since its
// members leave it. A fleet that does not exist is ErrUnknownFleet.
func (s *Store) DeleteFleet(ctx context.Context, name string) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM fleets WHERE name = ?`, name)
		if err != nil {
			return fmt.Errorf("deleting fleet %q: %w", name, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("deleting fleet %q: %w", name, err)
		}
		if n == 0 {
			return ErrUnknownFleet
		}
		_, err = nextChange(ctx, tx)
		return err
	})
}

// rowScanner is a row of a query, one of *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// fleetColumns are the columns scanFleet reads, in its order.
const fleetColumns = `name, device_type, selector, release_name, update_mode, config_values, last_change, created_ns`

// scanFleet reads a fleet from row, whose columns are fleetColumns.
func scanFleet(row rowScanner) (Fleet, error) {
	var (
		f                Fleet
		selector, values string
		release          sql.NullString
		createdNS        int64
	)
	if err := row.Scan(&f.Name, &f.DeviceType, &selector, &release, &f.UpdateMode, &values, &f.Change, &createdNS); err != nil {
		return Fleet{}, err
	}
	if release.Valid {
		f.Release = &release.String
	}
	if err := json.Unmarshal([]byte(selector), &f.Selector); err != nil {
		return Fleet{}, fmt.Errorf("decoding the selector of fleet %q: %w", f.Name, err)
	}
	if err := json.Unmarshal([]byte(values), &f.ConfigValues); err != nil {
		return Fleet{}, fmt.Errorf("decoding the config values of fleet %q: %w", f.Name, err)
	}
	if f.Selector == nil {
		f.Selector = map[string]string{}
	}
	if f.ConfigValues == nil {
		f.ConfigValues = map[string]string{}
	}
	f.CreatedAt = time.Unix(0, createdNS).UTC()
	return f, nil
}

// encodeMaps returns the selector and the config values of f as the JSON
// text they are stored as.
func encodeMaps(f Fleet) (selector, values string, err error) {
	s, err := json.Marshal(f.Selector)
	if err != nil {
		return "", "", fmt.Errorf("encoding the selector of fleet %q: %w", f.Name, err)
	}
	v, err := json.Marshal(f.ConfigValues)
	if err != nil {
		return "", "", fmt.Errorf("encoding the config values of fleet %q: %w", f.Name, err)
	}
	return string(s), string(v), nil
}

// nullString is s as a column that may be NULL.
func nullString(s *string) sql.NullString {
	if s == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}

// deviceTypeExists returns nil when the device type name exists, else
// catalog.ErrUnknownDeviceType. It reads the catalog's table through tx, so
// that the answer holds until tx ends.
func deviceTypeExists(ctx context.Context, tx *sql.Tx, name string) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM device_types WHERE name = ?`, name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return catalog.ErrUnknownDeviceType
	}
	if err != nil {
		return fmt.Errorf("reading device type %q: %w", name, err)
	}
	return nil
}

// releaseOfType returns nil when the release name exists and is of the device
// type deviceType; else catalog.ErrUnknownRelease, or a
// *catalog.TypeMismatchError naming the type it is of. It reads the catalog's
// table through tx, so that the answer holds until tx ends.
func releaseOfType(ctx context.Context, tx *sql.Tx, name, deviceType string) error {
	var releaseType string
	err := tx.QueryRowContext(ctx, `SELECT device_type FROM releases WHERE name = ?`, name).Scan(&releaseType)
	if errors.Is(err, sql.ErrNoRows) {
		return catalog.ErrUnknownRelease
	}
	if err != nil {
		return fmt.Errorf("reading release %q: %w", name, err)
	}
	if releaseType != deviceType {
		return &catalog.TypeMismatchError{Release: name, ReleaseType: releaseType, DeviceType: deviceType}
	}
	return nil
}
