// Package catalog is the fleet service's catalog: the kinds of device that
// exist and what each may run. It keeps its tables in the fleet service's
// database and serves them under /api/v1.
package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/txsvc/apikit"
)

// ErrDeviceTypeExists is the error of CreateDeviceType for a name a device
// type has already.
var ErrDeviceTypeExists = errors.New("device type exists")

// ErrUnknownDeviceType is the error for a name no device type has.
var ErrUnknownDeviceType = errors.New("unknown device type")

// ErrReleaseExists is the error of CreateRelease for a name a release has
// already, of any device type.
var ErrReleaseExists = errors.New("release exists")

// ErrUnknownRelease is the error for a name no release has.
var ErrUnknownRelease = errors.New("unknown release")

// TypeMismatchError is the error of SetDefaultRelease for a release of
// another device type than the one it is to be the default of.
type TypeMismatchError struct {
	// Release is the release named as the default.
	Release string
	// ReleaseType is the device type the release is of.
	ReleaseType string
	// DeviceType is the device type the release was to be the default of.
	DeviceType string
}

// Error says which device type the release is of.
func (e *TypeMismatchError) Error() string {
	return fmt.Sprintf("release %q is of device type %q, not %q", e.Release, e.ReleaseType, e.DeviceType)
}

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

// Release is what devices of one device type run: an OS image, pinned by its
// digest in the device type's repository, and a set of apps. A release is
// never changed once it is created.
type Release struct {
	Name          string    `json:"name"`
	DeviceType    string    `json:"device_type"`
	OSImageDigest string    `json:"os_image_digest"`
	Apps          []App     `json:"apps"`
	CreatedAt     time.Time `json:"created_at"`
}

// App is one app of a release. Image, a reference pinned by digest, is nil
// for a platform-bound app, which comes with the OS image; MinOSVersion is
// nil when the app runs on any. Signal is the in-device signal of a
// feature-on-demand app, one <name>=<value>, nil for a feature without one;
// an app of another class has none.
type App struct {
	Name         string       `json:"name"`
	Class        string       `json:"class"`
	Image        *string      `json:"image"`
	ConfigFiles  []ConfigFile `json:"config_files"`
	Activation   string       `json:"activation"`
	MinOSVersion *string      `json:"min_os_version"`
	Signal       *string      `json:"signal,omitempty"`
}

// appFields is an App as encoding/json writes it by itself: without a
// signal that is nil.
type appFields App

// MarshalJSON writes a feature-on-demand app with its signal, null for none,
// after its other fields, and an app of another class without the key: only
// a feature has a signal, and a device refuses an app with a key it does not
// know. A type that embeds App is given this method with it, and so is
// written as the app alone unless it writes itself.
func (a App) MarshalJSON() ([]byte, error) {
	if a.Class != ClassFeatureOnDemand {
		a.Signal = nil
		return json.Marshal(appFields(a))
	}
	return json.Marshal(struct {
		appFields
		Signal *string `json:"signal"`
	}{appFields(a), a.Signal})
}

// ConfigFile is a file an app is given: its path and its content.
type ConfigFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// Store is the catalog in the fleet service's database.
type Store struct {
	db  *apikit.DB
	now func() time.Time

	// mu guards sources, the references asked before a delete, by kind,
	// defaultHooks, what is told of a changed default release, and
	// doneHooks, what is told how the transaction of such a change ended.
	mu           sync.RWMutex
	sources      map[Kind][]ReferenceSource
	defaultHooks []DefaultReleaseHook
	doneHooks    []DefaultReleaseDoneHook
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
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS releases (
		name            TEXT PRIMARY KEY,
		device_type     TEXT NOT NULL,
		os_image_digest TEXT NOT NULL,
		apps            TEXT NOT NULL,
		created_ns      INTEGER NOT NULL
	)`); err != nil {
		return nil, fmt.Errorf("creating release table: %w", err)
	}
	if _, err := db.SqlDB.Exec(`CREATE INDEX IF NOT EXISTS releases_device_type ON releases (device_type, name)`); err != nil {
		return nil, fmt.Errorf("creating release index: %w", err)
	}
	s := &Store{db: db, now: now}
	s.RegisterReferences(KindDeviceType, releasesOfDeviceType)
	s.RegisterReferences(KindRelease, deviceTypesDefaultingTo)
	return s, nil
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

// rowScanner is a row of a query, one of *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// deviceTypeColumns are the columns scanDeviceType reads, in its order.
const deviceTypeColumns = `name, os_image_repository, architecture, default_release, created_ns`

// scanDeviceType reads a device type from row, whose columns are
// deviceTypeColumns.
func scanDeviceType(row rowScanner) (DeviceType, error) {
	var (
		dt         DeviceType
		defaultRel sql.NullString
		createdNS  int64
	)
	if err := row.Scan(&dt.Name, &dt.OSImageRepository, &dt.Architecture, &defaultRel, &createdNS); err != nil {
		return DeviceType{}, err
	}
	if defaultRel.Valid {
		dt.DefaultRelease = &defaultRel.String
	}
	dt.CreatedAt = time.Unix(0, createdNS).UTC()
	return dt, nil
}

// DeviceType returns the device type name, or ErrUnknownDeviceType.
func (s *Store) DeviceType(ctx context.Context, name string) (DeviceType, error) {
	dt, err := scanDeviceType(s.db.SqlDB.QueryRowContext(ctx,
		`SELECT `+deviceTypeColumns+` FROM device_types WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return DeviceType{}, ErrUnknownDeviceType
	}
	if err != nil {
		return DeviceType{}, fmt.Errorf("reading device type %q: %w", name, err)
	}
	return dt, nil
}

// ListDeviceTypes returns at most limit device types whose names come after
// after, in the order of their names; an empty after starts at the first.
func (s *Store) ListDeviceTypes(ctx context.Context, after string, limit int) ([]DeviceType, error) {
	rows, err := s.db.SqlDB.QueryContext(ctx,
		`SELECT `+deviceTypeColumns+` FROM device_types WHERE name > ? ORDER BY name LIMIT ?`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("listing device types: %w", err)
	}
	defer rows.Close()
	dts := []DeviceType{}
	for rows.Next() {
		dt, err := scanDeviceType(rows)
		if err != nil {
			return nil, fmt.Errorf("reading device type: %w", err)
		}
		dts = append(dts, dt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing device types: %w", err)
	}
	return dts, nil
}

// SetDefaultRelease makes release the default release of the device type
// name, or clears it when release is nil, and returns the device type as
// stored, read in the same transaction as the change. A device type that
// does not exist is ErrUnknownDeviceType, a release that does not exist
// ErrUnknownRelease, and a release of another device type a
// *TypeMismatchError; each leaves the device type as it is. Every hook
// registered with OnDefaultReleaseChange is called in the transaction of the
// change, after it is written; the error of one undoes the change and is
// returned. Every hook registered with OnDefaultReleaseDone is told how that
// transaction ended.
func (s *Store) SetDefaultRelease(ctx context.Context, name string, release *string) (DeviceType, error) {
	var dt DeviceType
	// told is the transaction the hooks of the change were called in.
	var told *sql.Tx
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := DeviceTypeExists(ctx, tx, name); err != nil {
			return err
		}
		if release != nil {
			if err := ReleaseOfType(ctx, tx, *release, name); err != nil {
				return err
			}
		}
		var value sql.NullString
		if release != nil {
			value = sql.NullString{String: *release, Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE device_types SET default_release = ? WHERE name = ?`, value, name); err != nil {
			return fmt.Errorf("setting the default release of device type %q: %w", name, err)
		}
		told = tx
		if err := s.defaultReleaseChanged(ctx, tx, name); err != nil {
			return err
		}
		var err error
		dt, err = scanDeviceType(tx.QueryRowContext(ctx,
			`SELECT `+deviceTypeColumns+` FROM device_types WHERE name = ?`, name))
		if err != nil {
			return fmt.Errorf("reading device type %q: %w", name, err)
		}
		return nil
	})
	if told != nil {
		s.defaultReleaseDone(told, err == nil)
	}
	if err != nil {
		return DeviceType{}, err
	}
	return dt, nil
}

// DeleteDeviceType removes the device type name. A device type that does not
// exist is ErrUnknownDeviceType; one that something refers to, its releases
// or a reference registered for KindDeviceType, is an *InUseError. It runs in
// one transaction, which holds the database's write lock, so that what is
// checked before the removal still holds when it is made.
func (s *Store) DeleteDeviceType(ctx context.Context, name string) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := DeviceTypeExists(ctx, tx, name); err != nil {
			return err
		}
		if err := s.refuseInUse(ctx, tx, KindDeviceType, name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM device_types WHERE name = ?`, name); err != nil {
			return fmt.Errorf("deleting device type %q: %w", name, err)
		}
		return nil
	})
}

// DeviceTypeExists returns nil when the device type name exists, else
// ErrUnknownDeviceType. It reads through tx, so that the answer holds until
// tx ends; the resources that name a device type check it here.
func DeviceTypeExists(ctx context.Context, tx *sql.Tx, name string) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM device_types WHERE name = ?`, name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnknownDeviceType
	}
	if err != nil {
		return fmt.Errorf("reading device type %q: %w", name, err)
	}
	return nil
}

// ReleaseOfType returns nil when the release name exists and is of the
// device type deviceType; else ErrUnknownRelease, or a *TypeMismatchError
// naming the type it is of. It reads through tx, so that the answer holds
// until tx ends; the resources that name a release check it here.
func ReleaseOfType(ctx context.Context, tx *sql.Tx, name, deviceType string) error {
	var releaseType string
	err := tx.QueryRowContext(ctx, `SELECT device_type FROM releases WHERE name = ?`, name).Scan(&releaseType)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnknownRelease
	}
	if err != nil {
		return fmt.Errorf("reading release %q: %w", name, err)
	}
	if releaseType != deviceType {
		return &TypeMismatchError{Release: name, ReleaseType: releaseType, DeviceType: deviceType}
	}
	return nil
}

// CreateRelease adds r at the clock's time and returns it as stored, with
// every list present, empty when it has no element. A device type that does
// not exist is ErrUnknownDeviceType, and a name a release has already
// ErrReleaseExists, which leaves that release as it is.
func (s *Store) CreateRelease(ctx context.Context, r Release) (Release, error) {
	if r.Apps == nil {
		r.Apps = []App{}
	}
	for i := range r.Apps {
		if r.Apps[i].ConfigFiles == nil {
			r.Apps[i].ConfigFiles = []ConfigFile{}
		}
	}
	r.CreatedAt = s.now().UTC()
	apps, err := json.Marshal(r.Apps)
	if err != nil {
		return Release{}, fmt.Errorf("encoding the apps of release %q: %w", r.Name, err)
	}
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := DeviceTypeExists(ctx, tx, r.DeviceType); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO releases (name, device_type, os_image_digest, apps, created_ns)
			 VALUES (?, ?, ?, ?, ?) ON CONFLICT (name) DO NOTHING`,
			r.Name, r.DeviceType, r.OSImageDigest, string(apps), r.CreatedAt.UnixNano())
		if err != nil {
			return fmt.Errorf("creating release %q: %w", r.Name, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("creating release %q: %w", r.Name, err)
		}
		if n == 0 {
			return ErrReleaseExists
		}
		return nil
	})
	if err != nil {
		return Release{}, err
	}
	return r, nil
}

// releaseColumns are the columns scanRelease reads, in its order.
const releaseColumns = `name, device_type, os_image_digest, apps, created_ns`

// scanRelease reads a release from row, whose columns are releaseColumns.
func scanRelease(row rowScanner) (Release, error) {
	var (
		r         Release
		apps      string
		createdNS int64
	)
	if err := row.Scan(&r.Name, &r.DeviceType, &r.OSImageDigest, &apps, &createdNS); err != nil {
		return Release{}, err
	}
	if err := json.Unmarshal([]byte(apps), &r.Apps); err != nil {
		return Release{}, fmt.Errorf("decoding the apps of release %q: %w", r.Name, err)
	}
	r.CreatedAt = time.Unix(0, createdNS).UTC()
	return r, nil
}

// Release returns the release name, or ErrUnknownRelease.
func (s *Store) Release(ctx context.Context, name string) (Release, error) {
	r, err := scanRelease(s.db.SqlDB.QueryRowContext(ctx,
		`SELECT `+releaseColumns+` FROM releases WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Release{}, ErrUnknownRelease
	}
	if err != nil {
		return Release{}, fmt.Errorf("reading release %q: %w", name, err)
	}
	return r, nil
}

// ReleasesOfType returns every release of the device type deviceType, in
// the order of their names, read through tx, so that they hold until tx
// ends; the resources whose state rests on releases read them here.
func ReleasesOfType(ctx context.Context, tx *sql.Tx, deviceType string) ([]Release, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+releaseColumns+` FROM releases WHERE device_type = ? ORDER BY name`, deviceType)
	if err != nil {
		return nil, fmt.Errorf("reading the releases of device type %q: %w", deviceType, err)
	}
	defer rows.Close()
	var releases []Release
	for rows.Next() {
		r, err := scanRelease(rows)
		if err != nil {
			return nil, fmt.Errorf("reading the releases of device type %q: %w", deviceType, err)
		}
		releases = append(releases, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the releases of device type %q: %w", deviceType, err)
	}
	return releases, nil
}

// ListReleases returns at most limit releases whose names come after after,
// in the order of their names; an empty after starts at the first. A
// deviceType that is not empty keeps the releases of that device type alone,
// and one that does not exist has none.
func (s *Store) ListReleases(ctx context.Context, deviceType, after string, limit int) ([]Release, error) {
	query := `SELECT ` + releaseColumns + ` FROM releases WHERE name > ? ORDER BY name LIMIT ?`
	args := []any{after, limit}
	if deviceType != "" {
		query = `SELECT ` + releaseColumns + ` FROM releases WHERE device_type = ? AND name > ? ORDER BY name LIMIT ?`
		args = []any{deviceType, after, limit}
	}
	rows, err := s.db.SqlDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing releases: %w", err)
	}
	defer rows.Close()
	releases := []Release{}
	for rows.Next() {
		r, err := scanRelease(rows)
		if err != nil {
			return nil, fmt.Errorf("reading release: %w", err)
		}
		releases = append(releases, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing releases: %w", err)
	}
	return releases, nil
}

// DeleteRelease removes the release name. A release that does not exist is
// ErrUnknownRelease; one that something refers to, a device type that has it
// as its default or a reference registered for KindRelease, is an
// *InUseError. It runs in one transaction, as DeleteDeviceType does.
func (s *Store) DeleteRelease(ctx context.Context, name string) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM releases WHERE name = ?`, name).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnknownRelease
		}
		if err != nil {
			return fmt.Errorf("reading release %q: %w", name, err)
		}
		if err := s.refuseInUse(ctx, tx, KindRelease, name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM releases WHERE name = ?`, name); err != nil {
			return fmt.Errorf("deleting release %q: %w", name, err)
		}
		return nil
	})
}
