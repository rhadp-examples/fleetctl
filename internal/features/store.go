// Package features is the fleet service's features on demand: the features
// an operator added to a fleet or to a device, and the entitlements devices
// hold. A feature is an app of the class feature-on-demand that a release
// lists; which of them a device should have is worked out by the fleets
// store, which reads this one (Read) and through whose transactions every
// change here is made, so that a change is worked into the devices' desired
// states before it is answered.
package features

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/fleets"
)

// ErrUnknownEntitlement is the error of Revoke for a feature the device
// holds no entitlement for, or one that has ended.
var ErrUnknownEntitlement = errors.New("unknown entitlement")

// The scopes of an add: the fleet or the device a feature was added to.
const (
	scopeFleet  = "fleet"
	scopeDevice = "device"
)

// Entitlement is the right of the device DID to the feature Feature: until
// Until, or for good when it is nil, granted by GrantedBy at GrantedAt.
type Entitlement struct {
	DID       string     `json:"did"`
	Feature   string     `json:"feature"`
	Until     *time.Time `json:"until"`
	GrantedBy string     `json:"granted_by"`
	GrantedAt time.Time  `json:"granted_at"`
}

// Store is the feature adds and the entitlements in the fleet service's
// database.
type Store struct {
	db  *apikit.DB
	now func() time.Time
	// fleets is the store whose transactions the changes run in and that
	// works them into the devices; nil until Attach.
	fleets *fleets.Store
}

// NewStore returns the feature adds and the entitlements in db, creating
// their tables when they do not exist. now is the clock an entitlement's
// grant is timed by and its end is found by; nil is time.Now. The store only
// reads until it is attached to the fleets store (Attach).
func NewStore(db *apikit.DB, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS feature_adds (
		scope    TEXT NOT NULL,
		target   TEXT NOT NULL,
		feature  TEXT NOT NULL,
		prestage INTEGER NOT NULL,
		PRIMARY KEY (scope, target, feature)
	)`); err != nil {
		return nil, fmt.Errorf("creating feature add table: %w", err)
	}
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS entitlements (
		did        TEXT NOT NULL,
		feature    TEXT NOT NULL,
		until_ns   INTEGER,
		granted_by TEXT NOT NULL,
		granted_ns INTEGER NOT NULL,
		PRIMARY KEY (did, feature)
	)`); err != nil {
		return nil, fmt.Errorf("creating entitlement table: %w", err)
	}
	return &Store{db: db, now: now}, nil
}

// Read reads, through tx, every feature added to a fleet or to a device and
// every entitlement in force at now: one whose end is at now or before it is
// not. It is the fleets.FeatureReader of this store, given to
// fleets.NewStore with fleets.WithFeatures.
func (s *Store) Read(ctx context.Context, tx *sql.Tx, now time.Time) ([]fleets.FeatureAdd, []fleets.FeatureEntitlement, error) {
	rows, err := tx.QueryContext(ctx, `SELECT scope, target, feature, prestage FROM feature_adds ORDER BY scope, target, feature`)
	if err != nil {
		return nil, nil, fmt.Errorf("reading feature adds: %w", err)
	}
	var adds []fleets.FeatureAdd
	for rows.Next() {
		var (
			scope, target string
			add           fleets.FeatureAdd
		)
		if err := rows.Scan(&scope, &target, &add.Feature, &add.Prestage); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("reading feature adds: %w", err)
		}
		if scope == scopeFleet {
			add.Fleet = target
		} else {
			add.DID = target
		}
		adds = append(adds, add)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading feature adds: %w", err)
	}

	rows, err = tx.QueryContext(ctx,
		`SELECT did, feature FROM entitlements WHERE until_ns IS NULL OR until_ns > ? ORDER BY did, feature`, now.UnixNano())
	if err != nil {
		return nil, nil, fmt.Errorf("reading entitlements: %w", err)
	}
	defer rows.Close()
	var entitlements []fleets.FeatureEntitlement
	for rows.Next() {
		var e fleets.FeatureEntitlement
		if err := rows.Scan(&e.DID, &e.Feature); err != nil {
			return nil, nil, fmt.Errorf("reading entitlements: %w", err)
		}
		entitlements = append(entitlements, e)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading entitlements: %w", err)
	}
	return adds, entitlements, nil
}

// Attach gives the store the fleets store fl, which was made with this
// store's Read: from then on its changes run in fl's transactions and are
// worked into the devices there, the features added to a fleet go with the
// fleet, and a device's adds and entitlements go with the device. It is
// called once, before the first change.
func (s *Store) Attach(fl *fleets.Store) {
	s.fleets = fl
	fl.OnFleetDelete(func(ctx context.Context, tx *sql.Tx, name string) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM feature_adds WHERE scope = ? AND target = ?`, scopeFleet, name); err != nil {
			return fmt.Errorf("deleting the features added to fleet %q: %w", name, err)
		}
		return nil
	})
	fl.OnDeviceDelete(func(ctx context.Context, tx *sql.Tx, did string) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM feature_adds WHERE scope = ? AND target = ?`, scopeDevice, did); err != nil {
			return fmt.Errorf("deleting the features added to device %s: %w", did, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM entitlements WHERE did = ?`, did); err != nil {
			return fmt.Errorf("deleting the entitlements of device %s: %w", did, err)
		}
		return nil
	})
}

// AddToFleet adds feature to the fleet named fleet, for every member of it,
// and works the change into their desired states. prestage asks for a
// feature with a signal to be installed before its signal turns on; an add
// of a feature the fleet has already replaces what that add asked. A fleet
// that does not exist is fleets.ErrUnknownFleet, and adds nothing. Whether a
// release lists the feature is not checked here: a device whose release
// does not gets a condition instead of the feature.
func (s *Store) AddToFleet(ctx context.Context, fleet, feature string, prestage bool) error {
	return s.fleets.WorkIn(ctx, func(tx *sql.Tx) error {
		if err := fleetExists(ctx, tx, fleet); err != nil {
			return err
		}
		return add(ctx, tx, scopeFleet, fleet, feature, prestage)
	})
}

// AddToDevice adds feature to the device did, as AddToFleet does to a fleet.
// A device that does not exist is fleets.ErrUnknownDevice.
func (s *Store) AddToDevice(ctx context.Context, did, feature string, prestage bool) error {
	return s.fleets.WorkIn(ctx, func(tx *sql.Tx) error {
		if err := deviceExists(ctx, tx, did); err != nil {
			return err
		}
		return add(ctx, tx, scopeDevice, did, feature, prestage)
	})
}

// RemoveFromFleet takes back the add of feature to the fleet named fleet and
// works the change into its members' desired states; removed says whether
// there was one. A fleet that does not exist is fleets.ErrUnknownFleet.
func (s *Store) RemoveFromFleet(ctx context.Context, fleet, feature string) (removed bool, err error) {
	err = s.fleets.WorkIn(ctx, func(tx *sql.Tx) error {
		if err := fleetExists(ctx, tx, fleet); err != nil {
			return err
		}
		removed, err = remove(ctx, tx, scopeFleet, fleet, feature)
		return err
	})
	return removed && err == nil, err
}

// RemoveFromDevice takes back the add of feature to the device did, as
// RemoveFromFleet does that to a fleet. A device that does not exist is
// fleets.ErrUnknownDevice.
func (s *Store) RemoveFromDevice(ctx context.Context, did, feature string) (removed bool, err error) {
	err = s.fleets.WorkIn(ctx, func(tx *sql.Tx) error {
		if err := deviceExists(ctx, tx, did); err != nil {
			return err
		}
		removed, err = remove(ctx, tx, scopeDevice, did, feature)
		return err
	})
	return removed && err == nil, err
}

// Grant gives the device did the entitlement for feature until until, or
// for good when until is nil, as granted by the user by at the clock's time,
// works it into the device's desired state, and returns it as stored. An
// entitlement the device holds for the feature already is replaced. A device
// that does not exist is fleets.ErrUnknownDevice. Neither the feature nor
// until is checked here: an entitlement may come before the release that
// lists its feature, and one whose end has passed is not in force.
func (s *Store) Grant(ctx context.Context, did, feature string, until *time.Time, by string) (Entitlement, error) {
	e := Entitlement{DID: did, Feature: feature, GrantedBy: by, GrantedAt: s.now().UTC()}
	var untilNS sql.NullInt64
	if until != nil {
		end := until.UTC()
		e.Until = &end
		untilNS = sql.NullInt64{Int64: end.UnixNano(), Valid: true}
	}
	err := s.fleets.WorkIn(ctx, func(tx *sql.Tx) error {
		if err := deviceExists(ctx, tx, did); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO entitlements (did, feature, until_ns, granted_by, granted_ns) VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT (did, feature) DO UPDATE SET until_ns = excluded.until_ns, granted_by = excluded.granted_by, granted_ns = excluded.granted_ns`,
			did, feature, untilNS, by, e.GrantedAt.UnixNano()); err != nil {
			return fmt.Errorf("granting device %s the feature %q: %w", did, feature, err)
		}
		return nil
	})
	if err != nil {
		return Entitlement{}, err
	}
	return e, nil
}

// Revoke takes the entitlement for feature from the device did and works
// that into the device's desired state. One the device does not hold, or
// that has ended, is ErrUnknownEntitlement.
func (s *Store) Revoke(ctx context.Context, did, feature string) error {
	now := s.now().UnixNano()
	return s.fleets.WorkIn(ctx, func(tx *sql.Tx) error {
		var inForce bool
		err := tx.QueryRowContext(ctx,
			`SELECT until_ns IS NULL OR until_ns > ? FROM entitlements WHERE did = ? AND feature = ?`, now, did, feature).Scan(&inForce)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnknownEntitlement
		}
		if err != nil {
			return fmt.Errorf("reading the entitlement of device %s for the feature %q: %w", did, feature, err)
		}
		if !inForce {
			// The next pass removes what ended.
			return ErrUnknownEntitlement
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM entitlements WHERE did = ? AND feature = ?`, did, feature); err != nil {
			return fmt.Errorf("revoking the feature %q of device %s: %w", feature, did, err)
		}
		return nil
	})
}

// List returns at most limit entitlements in force at the clock's time,
// those of the device did alone when did is not empty, that come after the
// one of afterDID for afterFeature, in the order of their DIDs and then
// their features; an empty afterDID starts at the first. One that has ended
// is not among them, whether the pass has removed it or not.
func (s *Store) List(ctx context.Context, did, afterDID, afterFeature string, limit int) ([]Entitlement, error) {
	rows, err := s.db.SqlDB.QueryContext(ctx,
		`SELECT did, feature, until_ns, granted_by, granted_ns FROM entitlements
		 WHERE (until_ns IS NULL OR until_ns > ?) AND (? = '' OR did = ?) AND (did > ? OR (did = ? AND feature > ?))
		 ORDER BY did, feature LIMIT ?`,
		s.now().UnixNano(), did, did, afterDID, afterDID, afterFeature, limit)
	if err != nil {
		return nil, fmt.Errorf("listing entitlements: %w", err)
	}
	defer rows.Close()
	entitlements := []Entitlement{}
	for rows.Next() {
		var (
			e         Entitlement
			untilNS   sql.NullInt64
			grantedNS int64
		)
		if err := rows.Scan(&e.DID, &e.Feature, &untilNS, &e.GrantedBy, &grantedNS); err != nil {
			return nil, fmt.Errorf("reading entitlement: %w", err)
		}
		if untilNS.Valid {
			until := time.Unix(0, untilNS.Int64).UTC()
			e.Until = &until
		}
		e.GrantedAt = time.Unix(0, grantedNS).UTC()
		entitlements = append(entitlements, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing entitlements: %w", err)
	}
	return entitlements, nil
}

// EndEntitlements removes every entitlement whose end is at the clock's
// time or before it, works the desired state of the devices that held one
// out again, and returns how many ended. When none did, it reads one number
// and changes nothing. The fleet service runs it once a minute.
func (s *Store) EndEntitlements(ctx context.Context) (int, error) {
	now := s.now().UnixNano()
	var ended int
	if err := s.db.SqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM entitlements WHERE until_ns <= ?`, now).Scan(&ended); err != nil {
		return 0, fmt.Errorf("counting the entitlements that ended: %w", err)
	}
	if ended == 0 {
		return 0, nil
	}
	err := s.fleets.WorkIn(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM entitlements WHERE until_ns <= ?`, now)
		if err != nil {
			return fmt.Errorf("removing the entitlements that ended: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("removing the entitlements that ended: %w", err)
		}
		ended = int(n)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return ended, nil
}

// add writes the add of feature to target, a fleet or a device as scope
// says, in place of one there is already.
func add(ctx context.Context, tx *sql.Tx, scope, target, feature string, prestage bool) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO feature_adds (scope, target, feature, prestage) VALUES (?, ?, ?, ?)
		 ON CONFLICT (scope, target, feature) DO UPDATE SET prestage = excluded.prestage`,
		scope, target, feature, prestage); err != nil {
		return fmt.Errorf("adding the feature %q to the %s %s: %w", feature, scope, target, err)
	}
	return nil
}

// remove deletes the add of feature to target, a fleet or a device as scope
// says, and reports whether there was one.
func remove(ctx context.Context, tx *sql.Tx, scope, target, feature string) (bool, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM feature_adds WHERE scope = ? AND target = ? AND feature = ?`, scope, target, feature)
	if err != nil {
		return false, fmt.Errorf("removing the feature %q from the %s %s: %w", feature, scope, target, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("removing the feature %q from the %s %s: %w", feature, scope, target, err)
	}
	return n > 0, nil
}

// fleetExists returns nil when the fleet name exists, else
// fleets.ErrUnknownFleet.
func fleetExists(ctx context.Context, tx *sql.Tx, name string) error {
	exists, err := fleets.FleetExists(ctx, tx, name)
	if err != nil {
		return err
	}
	if !exists {
		return fleets.ErrUnknownFleet
	}
	return nil
}

// deviceExists returns nil when the device did exists, else
// fleets.ErrUnknownDevice.
func deviceExists(ctx context.Context, tx *sql.Tx, did string) error {
	exists, err := fleets.DeviceExists(ctx, tx, did)
	if err != nil {
		return err
	}
	if !exists {
		return fleets.ErrUnknownDevice
	}
	return nil
}
