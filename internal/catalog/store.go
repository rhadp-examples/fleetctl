// Package catalog is the fleet service's catalog: the kinds of device that
// exist and what each may run. It keeps its tables in the fleet service's
// database and serves them under /api/v1.
package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/txsvc/apikit"
)

// ErrDeviceTypeExists is the error of CreateDeviceType for a name a device
// type has already.
var ErrDeviceTypeExists = errors.New("device type exists")

// ErrUnknownDeviceType is the error for a name no device type has.
var ErrUnknownDeviceType = errors.New("unknown device type")

// DeviceType is a kind of device: its name, the repository of its OS image
// and its one architecture, with the release its devices run when nothing
// else names one (nil for none).
type DeviceType struct {
	Name              string    `json:"name"`
	OSImageRepository string    `json:"os_image_repository"`
	Architecture      string    `json:"architecture"`
	DefaultRelease    *string   `json:"default_release"`
	CreatedAt         time.Time `json:"created_at"`
}

// Store is the catalog in the fleet service's database.
type Store struct {
	db  *apikit.DB
	now func() time.Time
}

// NewStore returns the catalog in db, creating its tables when they do not
// exist. now is the clock creation times are taken from; nil is time.Now.
func NewStore(db *apikit.DB, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS device_types (
		name                TEXT PRIMARY KEY,
		os_image_repository TEXT NOT NULL,
		architecture        TEXT NOT NULL,
		default_release     TEXT,
		created_ns          INTEGER NOT NULL
	)`); err != nil {
		return nil, fmt.Errorf("creating device type table: %w", err)
	}
	return &Store{db: db, now: now}, nil
}

// CreateDeviceType adds dt, without a default release, at the clock's time,
// and returns it as stored. A name that exists is ErrDeviceTypeExists, and
// leaves the device type that has it as it is.
func (s *Store) CreateDeviceType(ctx context.Context, dt DeviceType) (DeviceType, error) {
	dt.DefaultRelease = nil
	dt.CreatedAt = s.now().UTC()
	res, err := s.db.SqlDB.ExecContext(ctx,
		`INSERT INTO device_types (name, os_image_repository, architecture, created_ns)
		 VALUES (?, ?, ?, ?) ON CONFLICT (name) DO NOTHING`,
		dt.Name, dt.OSImageRepository, dt.Architecture, dt.CreatedAt.UnixNano())
	if err != nil {
		return DeviceType{}, fmt.Errorf("creating device type %q: %w", dt.Name, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return DeviceType{}, fmt.Errorf("creating device type %q: %w", dt.Name, err)
	}
	if n == 0 {
		return DeviceType{}, ErrDeviceTypeExists
	}
	return dt, nil
}

// DeviceType returns the device type name, or ErrUnknownDeviceType.
func (s *Store) DeviceType(ctx context.Context, name string) (DeviceType, error) {
	var (
		dt         DeviceType
		defaultRel sql.NullString
		createdNS  int64
	)
	err := s.db.SqlDB.QueryRowContext(ctx,
		`SELECT name, os_image_repository, architecture, default_release, created_ns
		 FROM device_types WHERE name = ?`, name).
		Scan(&dt.Name, &dt.OSImageRepository, &dt.Architecture, &defaultRel, &createdNS)
	if errors.Is(err, sql.ErrNoRows) {
		return DeviceType{}, ErrUnknownDeviceType
	}
	if err != nil {
		return DeviceType{}, fmt.Errorf("reading device type %q: %w", name, err)
	}
	if defaultRel.Valid {
		dt.DefaultRelease = &defaultRel.String
	}
	dt.CreatedAt = time.Unix(0, createdNS).UTC()
	return dt, nil
}

// DeleteDeviceType removes the device type name, or returns
// ErrUnknownDeviceType. It runs in one transaction, which holds the
// database's write lock, so that what is checked before the removal still
// holds when it is made.
func (s *Store) DeleteDeviceType(ctx context.Context, name string) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM device_types WHERE name = ?`, name)
		if err != nil {
			return fmt.Errorf("deleting device type %q: %w", name, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("deleting device type %q: %w", name, err)
		}
		if n == 0 {
			return ErrUnknownDeviceType
		}
		return nil
	})
}
