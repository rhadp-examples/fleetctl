// Package fleets is the fleet service's devices and fleets: groups of
// devices of one device type, chosen by their labels, with the release,
// update mode and config values they share. It keeps its tables in the fleet
// service's database and serves them under /api/v1.
package fleets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/txsvc/apikit"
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
// type's default) in its update mode, with its config values, and record
// resource metrics as its metrics setting says, unless a member's own
// setting holds in its place. Change is the number of the fleet's last
// change, its creation or a later one.
type Fleet struct {
	Name         string            `json:"name"`
	DeviceType   string            `json:"device_type"`
	Selector     map[string]string `json:"selector"`
	Release      *string           `json:"release"`
	UpdateMode   string            `json:"update_mode"`
	ConfigValues map[string]string `json:"config_values"`
	// Features are the features an operator added to the fleet, for its
	// members, in the order of their names; empty for none.
	Features  []AddedFeature `json:"features"`
	Metrics   Metrics        `json:"metrics"`
	Change    int64          `json:"change"`
	CreatedAt time.Time      `json:"created_at"`
}

// Metrics is a metrics setting: whether a device records resource metrics
// in QM, and the interval it samples them at, in whole seconds from
// MinMetricsInterval to MaxMetricsInterval.
type Metrics struct {
	Enabled         bool  `json:"enabled"`
	IntervalSeconds int64 `json:"interval_seconds"`
}

// The bounds of a metrics setting's interval, in seconds, and the interval
// of a setting that names none.
const (
	MinMetricsInterval     = 1
	MaxMetricsInterval     = 10
	DefaultMetricsInterval = 10
)

// ErrInvalidMetrics is what errors.Is finds in the error of a metrics
// setting whose interval is out of its bounds.
var ErrInvalidMetrics = errors.New("invalid metrics setting")

// DefaultMetrics is the metrics setting of a new fleet, and of a device
// without a fleet and without a setting of its own: off, at the default
// interval.
func DefaultMetrics() Metrics {
	return Metrics{Enabled: false, IntervalSeconds: DefaultMetricsInterval}
}

// CheckMetrics returns nil when m can be stored, an error of
// ErrInvalidMetrics naming interval_seconds otherwise.
func CheckMetrics(m Metrics) error {
	if m.IntervalSeconds < MinMetricsInterval || m.IntervalSeconds > MaxMetricsInterval {
		return fmt.Errorf("%w: invalid interval_seconds: %d, want a whole number of seconds from %d to %d",
			ErrInvalidMetrics, m.IntervalSeconds, MinMetricsInterval, MaxMetricsInterval)
	}
	return nil
}

// orDefault is m, or DefaultMetrics for a setting without an interval, such
// as one stored before there were metrics settings.
func (m Metrics) orDefault() Metrics {
	if m.IntervalSeconds == 0 {
		return DefaultMetrics()
	}
	return m
}

// AddedFeature is a feature an operator added to a fleet or to a device, and
// whether the add asked for it to be pre-staged.
type AddedFeature struct {
	Feature  string `json:"feature"`
	Prestage bool   `json:"prestage"`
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
	// Metrics, when not nil, is the new metrics setting.
	Metrics *Metrics
}

// Store is the fleets and the devices in the fleet service's database.
type Store struct {
	db *apikit.DB
	// cat is the catalog, whose device types and releases fleets name.
	cat *catalog.Store
	now func() time.Time

	// mu guards deleteHooks, what DeleteDevice tells of every device it
	// removes, changeHooks, what is told once a device was added or deleted,
	// and desiredHooks, what is told once the desired state of devices
	// changed.
	mu               sync.RWMutex
	deleteHooks      []DeviceDeleteHook
	fleetDeleteHooks []FleetDeleteHook
	changeHooks      []func()
	desiredHooks     []func(dids []string)

	// features reads the feature adds and the entitlements a working-out
	// rests on; nil for a store without features.
	features FeatureReader
	// registry is the registry front devices pull through, the zero value
	// for none.
	registry Registry
	// added reads the features added to the fleets and the devices that are
	// shown; nil for a store without features.
	added AddedReader

	// workedMu guards worked: for each transaction that is working devices
	// out, the devices whose desired state it gave another change number,
	// kept until the transaction has ended (settle).
	workedMu sync.Mutex
	worked   map[*sql.Tx][]string

	// held is set while HoldWorkingOut holds the working-out of desired
	// state back.
	held atomic.Bool
}

// DeviceDeleteHook is told, inside the transaction of a deletion, that the
// device did was removed. Its error undoes the deletion.
type DeviceDeleteHook func(ctx context.Context, tx *sql.Tx, did string) error

// OnDeviceDelete adds fn to what DeleteDevice tells of every device it
// removes. The resources kept for a device elsewhere, such as its enrollment
// request, register here so that they go with it.
func (s *Store) OnDeviceDelete(fn DeviceDeleteHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteHooks = append(s.deleteHooks, fn)
}

// FleetDeleteHook is told, inside the transaction of a deletion, that the
// fleet name was removed, before its members are worked out without it. Its
// error undoes the deletion.
type FleetDeleteHook func(ctx context.Context, tx *sql.Tx, name string) error

// OnFleetDelete adds fn to what DeleteFleet tells of the fleet it removes.
// What is kept for a fleet elsewhere, such as the features added to it,
// registers here so that it goes with the fleet.
func (s *Store) OnFleetDelete(fn FleetDeleteHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fleetDeleteHooks = append(s.fleetDeleteHooks, fn)
}

// FeatureReader reads, through tx, every feature added to a fleet or to a
// device and every entitlement that is stored, which is what a working-out
// rests on beside the fleets and the catalog.
type FeatureReader func(ctx context.Context, tx *sql.Tx) ([]FeatureAdd, []FeatureEntitlement, error)

// Querier is what a read is made through: the database, for a read that
// waits for no change being written, or the transaction of a change.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// AddedReader reads, through q, the features added to the fleets named
// fleets and to the devices with the DIDs dids, and no others: it is what
// showing those fleets and devices needs.
type AddedReader func(ctx context.Context, q Querier, fleets, dids []string) ([]FeatureAdd, error)

// Option is a part of a Store that NewStore is told of.
type Option func(*Store)

// WithFeatures has the store read the feature adds and the entitlements with
// read whenever it works devices out, the first time when NewStore works in
// what the last stop left out: so read must be usable before NewStore is
// called. added reads the features that were added to the fleets and the
// devices the store shows. Without the option no device has a feature.
func WithFeatures(read FeatureReader, added AddedReader) Option {
	return func(s *Store) { s.features, s.added = read, added }
}

// WithRegistry tells the store of the registry front devices pull through:
// the desired state a device is given then names the front, and a device is
// kept from a desired state the front cannot serve. Without the option, or
// with the zero value, there is no front.
func WithRegistry(r Registry) Option {
	return func(s *Store) { s.registry = r }
}

// ApplyRegistry gives every device a new change number, in one change, when
// the store's registry front is another than the one the database remembers,
// and remembers the store's. changed says whether it did.
//
// A device is given its image references by the front that is set, so that
// each must fetch its desired state anew when the front changes: the number
// is written whether or not working out is held, since nothing is worked
// out. A database that remembers no front counts as one without. The
// functions registered with OnDesiredChange are told every device once the
// change is committed.
func (s *Store) ApplyRegistry(ctx context.Context) (changed bool, err error) {
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var last Registry
		err := tx.QueryRowContext(ctx, `SELECT public_url, credential_url FROM registry_settings WHERE id = 1`).Scan(&last.PublicURL, &last.CredentialURL)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading the registry settings: %w", err)
		}
		if last == s.registry {
			return nil
		}
		devices, err := readDevices(ctx, tx, s.now(), ``)
		if err != nil {
			return err
		}
		if len(devices) > 0 {
			change, err := nextChange(ctx, tx)
			if err != nil {
				return err
			}
			for _, d := range devices {
				d.Desired.Change = change
				if err := writeWorkedOut(ctx, tx, d); err != nil {
					return err
				}
				s.noteWorked(tx, d.DID)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO registry_settings (id, public_url, credential_url) VALUES (1, ?, ?)
			 ON CONFLICT (id) DO UPDATE SET public_url = excluded.public_url, credential_url = excluded.credential_url`,
			s.registry.PublicURL, s.registry.CredentialURL); err != nil {
			return fmt.Errorf("remembering the registry settings: %w", err)
		}
		changed = len(devices) > 0
		return nil
	})
	return changed, err
}

// OnDevicesChanged adds fn to what is told once a device was added or
// deleted and the change is committed, so that fn reads the devices as they
// are now. fn must not block.
func (s *Store) OnDevicesChanged(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changeHooks = append(s.changeHooks, fn)
}

// DevicesChanged tells every function registered with OnDevicesChanged. It is
// for a caller that added a device with AddDeviceIn in a transaction of its
// own, after that transaction is committed.
func (s *Store) DevicesChanged() {
	s.mu.RLock()
	hooks := slices.Clone(s.changeHooks)
	s.mu.RUnlock()
	for _, fn := range hooks {
		fn()
	}
}

// OnDesiredChange adds fn to what is told once the desired state of devices
// got another change number and the change that did it is committed: the
// DIDs of those devices, in ascending order. A device that keeps its desired
// state through a change, as one in a fleet conflict does, is not among
// them, and neither is a device that was just added. fn must not block.
func (s *Store) OnDesiredChange(fn func(dids []string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.desiredHooks = append(s.desiredHooks, fn)
}

// noteWorked keeps, for the time after tx, that tx gave the desired state of
// the device did another change number.
func (s *Store) noteWorked(tx *sql.Tx, did string) {
	s.workedMu.Lock()
	defer s.workedMu.Unlock()
	if s.worked == nil {
		s.worked = map[*sql.Tx][]string{}
	}
	s.worked[tx] = append(s.worked[tx], did)
}

// settle ends what noteWorked kept for tx, which has ended: when it was
// committed, it tells every function registered with OnDesiredChange the
// devices whose desired state tx changed. Every transaction that works
// devices out is settled, committed or not.
func (s *Store) settle(tx *sql.Tx, committed bool) {
	s.workedMu.Lock()
	dids := s.worked[tx]
	delete(s.worked, tx)
	s.workedMu.Unlock()
	if !committed || len(dids) == 0 {
		return
	}
	slices.Sort(dids)
	s.mu.RLock()
	hooks := slices.Clone(s.desiredHooks)
	s.mu.RUnlock()
	for _, fn := range hooks {
		fn(slices.Clone(dids))
	}
}

// withTx runs fn in a transaction, as the database's WithTx does, and
// settles what the working-out kept for it once it has ended.
func (s *Store) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	var ran *sql.Tx
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ran = tx
		return fn(tx)
	})
	if ran != nil {
		s.settle(ran, err == nil)
	}
	return err
}

// NewStore returns the fleets and the devices in db, creating their tables
// and the change counter's when they do not exist. cat is the catalog in the same database;
// now is the clock creation times and the arrival of a device's report are
// taken from and a device's state is worked out by, nil for time.Now. A
// fleet table made before fleets had a metrics setting gets its columns, with
// metrics off at the default interval, and a device table made before
// devices reported or had a metrics setting gets the columns of the report
// and of the setting. opts are the parts of the store beyond these, such as WithFeatures.
//
// It works in every change that was written and not worked in before the
// last stop, registers with cat to work out the devices of a device type
// whose default release changes, and registers with cat the fleets and the
// devices that refer to a device type or a release, so that cat refuses to
// delete it.
func NewStore(db *apikit.DB, cat *catalog.Store, now func() time.Time, opts ...Option) (*Store, error) {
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
	if err := addFleetColumns(db.SqlDB); err != nil {
		return nil, err
	}
	if _, err := db.SqlDB.Exec(`CREATE INDEX IF NOT EXISTS fleets_device_type ON fleets (device_type, name)`); err != nil {
		return nil, fmt.Errorf("creating fleet index: %w", err)
	}
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS devices (
		did                  TEXT PRIMARY KEY,
		device_type          TEXT NOT NULL,
		labels               TEXT NOT NULL,
		state                TEXT NOT NULL,
		fleet                TEXT,
		override_release     TEXT,
		override_update_mode TEXT,
		conditions           TEXT NOT NULL,
		desired              TEXT NOT NULL,
		last_change          INTEGER NOT NULL,
		created_ns           INTEGER NOT NULL
	)`); err != nil {
		return nil, fmt.Errorf("creating device table: %w", err)
	}
	if err := addDeviceColumns(db.SqlDB); err != nil {
		return nil, err
	}
	// The registry front the fleet service last started with: one row, none
	// in a database that was never started with one.
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS registry_settings (
		id             INTEGER PRIMARY KEY CHECK (id = 1),
		public_url     TEXT NOT NULL,
		credential_url TEXT NOT NULL
	)`); err != nil {
		return nil, fmt.Errorf("creating registry settings table: %w", err)
	}
	// A database made while the states were capitalized holds Enrolled.
	if _, err := db.SqlDB.Exec(`UPDATE devices SET state = ? WHERE state = 'Enrolled'`, StateEnrolled); err != nil {
		return nil, fmt.Errorf("lowercasing the states of the devices: %w", err)
	}
	s := &Store{db: db, cat: cat, now: now}
	for _, opt := range opts {
		opt(s)
	}
	if err := s.catchUp(context.Background()); err != nil {
		return nil, fmt.Errorf("working in the changes left before the last stop: %w", err)
	}
	if cat != nil {
		cat.OnDefaultReleaseChange(s.defaultReleaseChanged)
		// The catalog's transaction is the one the devices were worked out
		// in.
		cat.OnDefaultReleaseDone(s.settle)
		registerReferences(cat)
	}
	return s, nil
}

// addDeviceColumns adds the columns that came to the device table after it:
// those of a device's last report, the report as it came and the time it
// arrived, each NULL until the device reports, those of the certificate
// last issued to the device, when it expires and the fingerprint of the CA it
// is under, each NULL until one is recorded, and those of the device's own
// metrics setting, each NULL while it has none.
func addDeviceColumns(db *sql.DB) error {
	return addColumns(db, "devices", "device", []column{
		{"actual", "TEXT"}, {"last_seen_ns", "INTEGER"},
		{"cert_not_after_ns", "INTEGER"}, {"cert_ca", "TEXT"},
		{"metrics_enabled", "INTEGER"}, {"metrics_interval", "INTEGER"},
	})
}

// addFleetColumns adds the columns that came to the fleet table after it:
// those of the fleet's metrics setting, which a fleet made before them has
// off at the default interval.
func addFleetColumns(db *sql.DB) error {
	return addColumns(db, "fleets", "fleet", []column{
		{"metrics_enabled", "INTEGER NOT NULL DEFAULT 0"},
		{"metrics_interval", fmt.Sprintf("INTEGER NOT NULL DEFAULT %d", DefaultMetricsInterval)},
	})
}

// column is a column of a table: its name and the rest of its definition.
type column struct{ name, kind string }

// addColumns adds to table, the table of the things what names, each of
// columns that it does not have.
func addColumns(db *sql.DB, table, what string, columns []column) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('` + table + `')`)
	if err != nil {
		return fmt.Errorf("reading the columns of the %s table: %w", what, err)
	}
	defer rows.Close()
	has := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("reading the columns of the %s table: %w", what, err)
		}
		has[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading the columns of the %s table: %w", what, err)
	}
	for _, c := range columns {
		if has[c.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + c.name + ` ` + c.kind); err != nil {
			return fmt.Errorf("adding the column %s to the %s table: %w", c.name, what, err)
		}
	}
	return nil
}

// CreateFleet adds f at the clock's time under a new change number, works
// out every device it can affect by that change, and returns it as stored: a nil selector or config values are empty, an
// empty update mode is automatic, and a metrics setting without an interval
// is DefaultMetrics. A device type that does not exist is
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
	f.Metrics = f.Metrics.orDefault()
	if err := CheckMetrics(f.Metrics); err != nil {
		return Fleet{}, err
	}
	f.CreatedAt = s.now().UTC()
	f.Features = []AddedFeature{}
	selector, values, err := encodeMaps(f)
	if err != nil {
		return Fleet{}, err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if err := catalog.DeviceTypeExists(ctx, tx, f.DeviceType); err != nil {
			return err
		}
		if f.Release != nil {
			if err := catalog.ReleaseOfType(ctx, tx, *f.Release, f.DeviceType); err != nil {
				return err
			}
		}
		change, err := nextChange(ctx, tx)
		if err != nil {
			return err
		}
		f.Change = change
		res, err := tx.ExecContext(ctx,
			`INSERT INTO fleets (name, device_type, selector, release_name, update_mode, config_values, metrics_enabled, metrics_interval, last_change, created_ns)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (name) DO NOTHING`,
			f.Name, f.DeviceType, selector, nullString(f.Release), f.UpdateMode, values, f.Metrics.Enabled, f.Metrics.IntervalSeconds, f.Change, f.CreatedAt.UnixNano())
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
		return s.workOutDevices(ctx, tx, f.Change, fleetAffects(nil, &f))
	})
	if err != nil {
		return Fleet{}, err
	}
	return f, nil
}

// Fleet returns the fleet name, or ErrUnknownFleet. It waits for no change
// that is being written.
func (s *Store) Fleet(ctx context.Context, name string) (Fleet, error) {
	f, err := scanFleet(s.db.SqlDB.QueryRowContext(ctx, `SELECT `+fleetColumns+` FROM fleets WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Fleet{}, ErrUnknownFleet
	}
	if err != nil {
		return Fleet{}, fmt.Errorf("reading fleet %q: %w", name, err)
	}
	if err := s.fleetFeatures(ctx, s.db.SqlDB, &f); err != nil {
		return Fleet{}, err
	}
	return f, nil
}

// fleetFeatures gives each of fleets the features added to it, in the order
// of their names, read through q with the store's reader of added features;
// a store without one leaves them as they are.
func (s *Store) fleetFeatures(ctx context.Context, q Querier, fleets ...*Fleet) error {
	if s.added == nil || len(fleets) == 0 {
		return nil
	}
	names := make([]string, len(fleets))
	for i, f := range fleets {
		names[i] = f.Name
	}
	adds, err := s.added(ctx, q, names, nil)
	if err != nil {
		return err
	}
	to := map[string][]AddedFeature{}
	for _, add := range adds {
		to[add.Fleet] = append(to[add.Fleet], AddedFeature{Feature: add.Feature, Prestage: add.Prestage})
	}
	for _, f := range fleets {
		if features := to[f.Name]; features != nil {
			f.Features = sortedByFeature(features)
		}
	}
	return nil
}

// deviceFeatures gives each of devices the features added to it, as
// fleetFeatures does for fleets.
func (s *Store) deviceFeatures(ctx context.Context, q Querier, devices ...*Device) error {
	if s.added == nil || len(devices) == 0 {
		return nil
	}
	dids := make([]string, len(devices))
	for i, d := range devices {
		dids[i] = d.DID
	}
	adds, err := s.added(ctx, q, nil, dids)
	if err != nil {
		return err
	}
	to := map[string][]AddedFeature{}
	for _, add := range adds {
		to[add.DID] = append(to[add.DID], AddedFeature{Feature: add.Feature, Prestage: add.Prestage})
	}
	for _, d := range devices {
		if features := to[d.DID]; features != nil {
			d.Features = sortedByFeature(features)
		}
	}
	return nil
}

// sortedByFeature returns features in the order of their names.
func sortedByFeature(features []AddedFeature) []AddedFeature {
	slices.SortFunc(features, func(x, y AddedFeature) int { return strings.Compare(x.Feature, y.Feature) })
	return features
}

// SetFleet applies ch to the fleet name under a new change number, works out
// every device the change can affect by it, and returns the fleet as stored, read in the same transaction as the change.
// A change that leaves the fleet as it was takes a number all the same. A
// fleet that does not exist is ErrUnknownFleet, a release that does not exist
// catalog.ErrUnknownRelease, a release of another device type than the
// fleet's a *catalog.TypeMismatchError, and a metrics setting whose interval
// is out of its bounds an error of ErrInvalidMetrics; each changes nothing.
func (s *Store) SetFleet(ctx context.Context, name string, ch FleetChange) (Fleet, error) {
	if ch.Metrics != nil {
		if err := CheckMetrics(*ch.Metrics); err != nil {
			return Fleet{}, err
		}
	}
	var f Fleet
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		f, err = scanFleet(tx.QueryRowContext(ctx, `SELECT `+fleetColumns+` FROM fleets WHERE name = ?`, name))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnknownFleet
		}
		if err != nil {
			return fmt.Errorf("reading fleet %q: %w", name, err)
		}
		before := f
		if ch.SetRelease {
			if ch.Release != nil {
				if err := catalog.ReleaseOfType(ctx, tx, *ch.Release, f.DeviceType); err != nil {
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
		if ch.Metrics != nil {
			f.Metrics = *ch.Metrics
		}
		selector, values, err := encodeMaps(f)
		if err != nil {
			return err
		}
		if f.Change, err = nextChange(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE fleets SET selector = ?, release_name = ?, update_mode = ?, config_values = ?, metrics_enabled = ?, metrics_interval = ?, last_change = ? WHERE name = ?`,
			selector, nullString(f.Release), f.UpdateMode, values, f.Metrics.Enabled, f.Metrics.IntervalSeconds, f.Change, name); err != nil {
			return fmt.Errorf("changing fleet %q: %w", name, err)
		}
		if err := s.fleetFeatures(ctx, tx, &f); err != nil {
			return err
		}
		return s.workOutDevices(ctx, tx, f.Change, fleetAffects(&before, &f))
	})
	if err != nil {
		return Fleet{}, err
	}
	return f, nil
}

// DeleteFleet removes the fleet name under a new change number, since its
// members leave it, and works out every device it can affect by that change:
// its members remain, in no fleet. Every hook registered with OnFleetDelete
// is told in the same transaction, before the members are worked out; the
// error of one undoes the deletion and is returned. A fleet that does not
// exist is ErrUnknownFleet.
func (s *Store) DeleteFleet(ctx context.Context, name string) error {
	s.mu.RLock()
	hooks := slices.Clone(s.fleetDeleteHooks)
	s.mu.RUnlock()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		before, err := scanFleet(tx.QueryRowContext(ctx, `SELECT `+fleetColumns+` FROM fleets WHERE name = ?`, name))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnknownFleet
		}
		if err != nil {
			return fmt.Errorf("reading fleet %q: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM fleets WHERE name = ?`, name); err != nil {
			return fmt.Errorf("deleting fleet %q: %w", name, err)
		}
		for _, fn := range hooks {
			if err := fn(ctx, tx, name); err != nil {
				return err
			}
		}
		change, err := nextChange(ctx, tx)
		if err != nil {
			return err
		}
		return s.workOutDevices(ctx, tx, change, fleetAffects(&before, nil))
	})
}

// rowScanner is a row of a query, one of *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// fleetColumns are the columns scanFleet reads, in its order.
const fleetColumns = `name, device_type, selector, release_name, update_mode, config_values, metrics_enabled, metrics_interval, last_change, created_ns`

// scanFleet reads a fleet from row, whose columns are fleetColumns.
func scanFleet(row rowScanner) (Fleet, error) {
	var (
		f                Fleet
		selector, values string
		release          sql.NullString
		createdNS        int64
	)
	if err := row.Scan(&f.Name, &f.DeviceType, &selector, &release, &f.UpdateMode, &values, &f.Metrics.Enabled, &f.Metrics.IntervalSeconds, &f.Change, &createdNS); err != nil {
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
	// The features added to the fleet are another store's: whoever shows
	// the fleet reads them (fleetFeatures).
	f.Features = []AddedFeature{}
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

// ErrDeviceExists is the error of AddDevice for a DID a device has already.
var ErrDeviceExists = errors.New("device exists")

// ErrUnknownDevice is the error for a DID no device has.
var ErrUnknownDevice = errors.New("unknown device")

// ErrInvalidDevice is what errors.Is finds in the error of a device or a
// change of one that cannot be stored: a DID that is not one, a label key or
// value that breaks the rule for them, or an override that names nothing or
// an unknown update mode. The error's own message names what it cannot use.
var ErrInvalidDevice = errors.New("invalid device")

// The states of a device. A device is enrolled from its addition until its
// first report, then online while its last report arrived less than
// OnlineFor ago, and offline otherwise. The state is worked out when a
// device is read, from the time its last report arrived and the clock; the
// state column of the device table holds enrolled for every device.
const (
	StateEnrolled = "enrolled"
	StateOnline   = "online"
	StateOffline  = "offline"
)

// OnlineFor is how long after its last report a device is Online.
const OnlineFor = 180 * time.Second

// stateAt is the state at now of a device whose last report arrived at
// lastSeen, nil for a device that never reported.
func stateAt(lastSeen *time.Time, now time.Time) string {
	switch {
	case lastSeen == nil:
		return StateEnrolled
	case lastSeen.After(onlineSince(now)):
		return StateOnline
	default:
		return StateOffline
	}
}

// onlineSince is the time after which a report must have arrived for its
// device to be Online at now.
func onlineSince(now time.Time) time.Time { return now.Add(-OnlineFor) }

// didPattern is what a DID is: 32 lowercase hexadecimal characters.
var didPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Device is one device of the fleet: its DID, its device type and labels, its
// state, the fleet it belongs to (nil for none), its override of release and
// update mode (nil for none), its own metrics setting, which holds in place of
// its fleet's (nil for none), the conditions that keep its desired state from being worked out,
// its desired state, and beside it its actual state: the last report the
// device sent, as it came (nil before the first), and the time that report
// arrived (nil before the first), and the certificate last issued to it (nil
// when none was recorded). Change is the number of the device's last
// change, its addition or a later one; neither a report nor a certificate is
// a change.
type Device struct {
	DID             string            `json:"did"`
	DeviceType      string            `json:"device_type"`
	Labels          map[string]string `json:"labels"`
	State           string            `json:"state"`
	Fleet           *string           `json:"fleet"`
	Override        *Override         `json:"override"`
	MetricsOverride *Metrics          `json:"metrics_override"`
	Conditions      []Condition       `json:"conditions"`
	// Features are the features an operator added to this device, in the
	// order of their names, empty for none: those added to its fleet are the
	// fleet's.
	Features []AddedFeature  `json:"features"`
	Desired  Desired         `json:"desired"`
	Actual   json.RawMessage `json:"actual"`
	LastSeen *time.Time      `json:"last_seen"`
	// Certificate is what the fleet service recorded of the certificate last
	// issued to the device, at its enrollment or at a renewal.
	Certificate *Certificate `json:"certificate"`
	Change      int64        `json:"change"`
	CreatedAt   time.Time    `json:"created_at"`
}

// Certificate is what the fleet service records of the certificate last
// issued to a device: when it expires, and the CA it is under, as the
// hexadecimal SHA-256 fingerprint of the CA's certificate, which is "" for a
// certificate under no CA the fleet service trusted when it recorded it.
type Certificate struct {
	NotAfter time.Time `json:"not_after"`
	CA       string    `json:"ca"`
}

// Override is the release and the update mode set for one device, each nil
// when the override does not set it; at least one is set.
type Override struct {
	Release    *string `json:"release"`
	UpdateMode *string `json:"update_mode"`
}

// Condition is a reason a device's desired state is not what its fleet says:
// its type and a message naming what is wrong.
type Condition struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Desired is what a device should run: its release (nil for none), its
// update mode, the release's apps that are no features, with their config
// files filled in, the release's features the device should have, and the
// others, which it could ask for, and its metrics setting, as worked out by
// the change numbered Change (0 before the first). Each list is empty for
// none.
type Desired struct {
	Release           *string            `json:"release"`
	UpdateMode        string             `json:"update_mode"`
	Apps              []catalog.App      `json:"apps"`
	Features          []Feature          `json:"features"`
	AvailableFeatures []AvailableFeature `json:"available_features"`
	Metrics           Metrics            `json:"metrics"`
	Change            int64              `json:"change"`
}

// invalidDeviceError is an error of ErrInvalidDevice with a message of its
// own.
type invalidDeviceError struct{ err error }

func (e *invalidDeviceError) Error() string { return e.err.Error() }

// Is makes errors.Is find ErrInvalidDevice in e.
func (e *invalidDeviceError) Is(target error) bool { return target == ErrInvalidDevice }

// invalidDevice returns err as an error of ErrInvalidDevice.
func invalidDevice(err error) error { return &invalidDeviceError{err: err} }

// validDID reports whether did is a DID, 32 lowercase hexadecimal characters.
func validDID(did string) bool { return didPattern.MatchString(did) }

// AddDevice adds the device d.DID of the device type d.DeviceType with the
// labels d.Labels (nil for none), under a new change number, works out its
// fleet, conditions and desired state by that change, and returns it as
// stored: in state Enrolled, created at the clock's time, with no override.
// Every other field of d is ignored. It is how
// a device comes to exist; no request of the REST API adds one.
//
// A DID that is not 32 lowercase hexadecimal characters, or a label key or
// value that is empty or longer than 63 characters, is an error of
// ErrInvalidDevice naming it; a device type that does not exist is
// catalog.ErrUnknownDeviceType; a DID a device has already is
// ErrDeviceExists. Each adds nothing.
func (s *Store) AddDevice(ctx context.Context, d Device) (Device, error) {
	var dev Device
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		dev, err = s.AddDeviceIn(ctx, tx, d)
		return err
	})
	if err != nil {
		return Device{}, err
	}
	s.DevicesChanged()
	return dev, nil
}

// AddDeviceIn adds the device d as AddDevice does, inside tx, so that a
// caller can add it in one transaction with a change of its own: an
// approved enrollment request adds its device so. Its errors are those of
// AddDevice; on one, the caller rolls tx back. Once tx is committed, the
// caller calls DevicesChanged.
func (s *Store) AddDeviceIn(ctx context.Context, tx *sql.Tx, d Device) (Device, error) {
	if !validDID(d.DID) {
		return Device{}, invalidDevice(fmt.Errorf("invalid did: %q is not 32 lowercase hexadecimal characters", d.DID))
	}
	labels := maps.Clone(d.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	if err := CheckLabels(labels); err != nil {
		return Device{}, err
	}
	dev := Device{
		DID:        d.DID,
		DeviceType: d.DeviceType,
		Labels:     labels,
		State:      StateEnrolled,
		Conditions: []Condition{},
		Desired: Desired{
			UpdateMode: UpdateModeAutomatic, Apps: []catalog.App{},
			Features: []Feature{}, AvailableFeatures: []AvailableFeature{},
			Metrics: DefaultMetrics(),
		},
		CreatedAt: s.now().UTC(),
	}
	labelsJSON, err := json.Marshal(dev.Labels)
	if err != nil {
		return Device{}, fmt.Errorf("encoding the labels of device %s: %w", dev.DID, err)
	}
	conditions, err := json.Marshal(dev.Conditions)
	if err != nil {
		return Device{}, fmt.Errorf("encoding the conditions of device %s: %w", dev.DID, err)
	}
	desired, err := json.Marshal(dev.Desired)
	if err != nil {
		return Device{}, fmt.Errorf("encoding the desired state of device %s: %w", dev.DID, err)
	}
	if err := catalog.DeviceTypeExists(ctx, tx, dev.DeviceType); err != nil {
		return Device{}, err
	}
	change, err := nextChange(ctx, tx)
	if err != nil {
		return Device{}, err
	}
	dev.Change = change
	res, err := tx.ExecContext(ctx,
		`INSERT INTO devices (did, device_type, labels, state, fleet, override_release, override_update_mode, conditions, desired, last_change, created_ns)
		 VALUES (?, ?, ?, ?, NULL, NULL, NULL, ?, ?, ?, ?) ON CONFLICT (did) DO NOTHING`,
		dev.DID, dev.DeviceType, string(labelsJSON), dev.State, string(conditions), string(desired), dev.Change, dev.CreatedAt.UnixNano())
	if err != nil {
		return Device{}, fmt.Errorf("adding device %s: %w", dev.DID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Device{}, fmt.Errorf("adding device %s: %w", dev.DID, err)
	}
	if n == 0 {
		// The caller rolls the transaction back, and the change number with it.
		return Device{}, ErrDeviceExists
	}
	if err := s.workOutDevice(ctx, tx, change, dev.DID); err != nil {
		return Device{}, err
	}
	// A device that was just added has no connection to be told over, and
	// asks for its desired state when it makes one: its first working-out
	// is kept for nobody.
	s.settle(tx, false)
	stored, err := scanDevice(tx.QueryRowContext(ctx, `SELECT `+deviceColumns+` FROM devices WHERE did = ?`, dev.DID), s.now())
	if err != nil {
		return Device{}, fmt.Errorf("reading device %s: %w", dev.DID, err)
	}
	return stored, nil
}

// CheckLabels returns nil when labels may be a device's labels: each key and
// each value 1 to 63 characters. Its error, of ErrInvalidDevice, names the
// field labels and the first key, in sorted order, that breaks the rule.
func CheckLabels(labels map[string]string) error {
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		if err := checkPair("labels", k, labels[k]); err != nil {
			return invalidDevice(err)
		}
	}
	return nil
}

// Device returns the device did, or ErrUnknownDevice. It waits for no change
// that is being written.
func (s *Store) Device(ctx context.Context, did string) (Device, error) {
	d, err := scanDevice(s.db.SqlDB.QueryRowContext(ctx, `SELECT `+deviceColumns+` FROM devices WHERE did = ?`, did), s.now())
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, ErrUnknownDevice
	}
	if err != nil {
		return Device{}, fmt.Errorf("reading device %s: %w", did, err)
	}
	if err := s.deviceFeatures(ctx, s.db.SqlDB, &d); err != nil {
		return Device{}, err
	}
	return d, nil
}

// DeviceExists reports whether a device has the DID did. It reads through
// tx, so that the answer holds until tx ends; enrollment checks a DID here
// before it accepts a request for it.
func DeviceExists(ctx context.Context, tx *sql.Tx, did string) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM devices WHERE did = ?`, did).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading device %s: %w", did, err)
	}
	return true, nil
}

// FleetExists reports whether a fleet has the name name. It reads through
// tx, so that the answer holds until tx ends; what is kept for a fleet
// elsewhere checks its name here.
func FleetExists(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM fleets WHERE name = ?`, name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading fleet %q: %w", name, err)
	}
	return true, nil
}

// SetCertificateIn records c as the certificate last issued to the device
// did, inside tx: an approved enrollment request records its device's
// certificate in the transaction that adds the device. It is no change of
// the device. A device that does not exist is ErrUnknownDevice.
func (s *Store) SetCertificateIn(ctx context.Context, tx *sql.Tx, did string, c Certificate) error {
	return setCertificate(ctx, tx, did, c)
}

// SetCertificate records c as the certificate last issued to the device did,
// in place of the one before, as a renewal does. It is no change of the
// device: its change number and its desired state stay. A device that does
// not exist is ErrUnknownDevice, and nothing is recorded.
func (s *Store) SetCertificate(ctx context.Context, did string, c Certificate) error {
	return setCertificate(ctx, s.db.SqlDB, did, c)
}

// setCertificate records c with the device did through db.
func setCertificate(ctx context.Context, db interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, did string, c Certificate) error {
	res, err := db.ExecContext(ctx, `UPDATE devices SET cert_not_after_ns = ?, cert_ca = ? WHERE did = ?`,
		c.NotAfter.UnixNano(), c.CA, did)
	if err != nil {
		return fmt.Errorf("recording the certificate of device %s: %w", did, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("recording the certificate of device %s: %w", did, err)
	}
	if n == 0 {
		return ErrUnknownDevice
	}
	return nil
}

// DeviceCertificate returns what is recorded of the certificate last issued
// to the device did, nil when nothing is, or ErrUnknownDevice. It reads
// neither the device's report nor its desired state, and waits for no change
// that is being written.
func (s *Store) DeviceCertificate(ctx context.Context, did string) (*Certificate, error) {
	var (
		notAfterNS sql.NullInt64
		ca         sql.NullString
	)
	err := s.db.SqlDB.QueryRowContext(ctx, `SELECT cert_not_after_ns, cert_ca FROM devices WHERE did = ?`, did).Scan(&notAfterNS, &ca)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnknownDevice
	}
	if err != nil {
		return nil, fmt.Errorf("reading the certificate of device %s: %w", did, err)
	}
	return certificateOf(notAfterNS, ca), nil
}

// CountDevicesUnderCA counts the devices whose recorded certificate is under
// the CA with the fingerprint ca, whether or not they are online. It reads
// neither a report nor a desired state, and waits for no change that is
// being written.
func (s *Store) CountDevicesUnderCA(ctx context.Context, ca string) (int, error) {
	var n int
	if err := s.db.SqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices WHERE cert_ca = ?`, ca).Scan(&n); err != nil {
		return 0, fmt.Errorf("counting the devices under the CA %s: %w", ca, err)
	}
	return n, nil
}

// OnlineDIDsUnderCA returns the DIDs of the devices that are Online at the
// clock's time and whose recorded certificate is under the CA with the
// fingerprint ca, in ascending order. It reads no report and waits for no
// change that is being written.
func (s *Store) OnlineDIDsUnderCA(ctx context.Context, ca string) ([]string, error) {
	rows, err := s.db.SqlDB.QueryContext(ctx,
		`SELECT did FROM devices WHERE cert_ca = ? AND last_seen_ns > ? ORDER BY did`, ca, onlineSince(s.now()).UnixNano())
	if err != nil {
		return nil, fmt.Errorf("listing the online devices under the CA %s: %w", ca, err)
	}
	defer rows.Close()
	dids := []string{}
	for rows.Next() {
		var did string
		if err := rows.Scan(&did); err != nil {
			return nil, fmt.Errorf("listing the online devices under the CA %s: %w", ca, err)
		}
		dids = append(dids, did)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing the online devices under the CA %s: %w", ca, err)
	}
	return dids, nil
}

// DIDsWithoutCertificate returns the DIDs of the devices no certificate is
// recorded for, in ascending order: those of a database that was made before
// certificates were recorded, and those that were issued none.
func (s *Store) DIDsWithoutCertificate(ctx context.Context) ([]string, error) {
	rows, err := s.db.SqlDB.QueryContext(ctx, `SELECT did FROM devices WHERE cert_not_after_ns IS NULL ORDER BY did`)
	if err != nil {
		return nil, fmt.Errorf("listing the devices without a certificate: %w", err)
	}
	defer rows.Close()
	dids := []string{}
	for rows.Next() {
		var did string
		if err := rows.Scan(&did); err != nil {
			return nil, fmt.Errorf("listing the devices without a certificate: %w", err)
		}
		dids = append(dids, did)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing the devices without a certificate: %w", err)
	}
	return dids, nil
}

// certificateOf is the certificate the two columns of a device hold, nil
// when they hold none.
func certificateOf(notAfterNS sql.NullInt64, ca sql.NullString) *Certificate {
	if !notAfterNS.Valid {
		return nil
	}
	return &Certificate{NotAfter: time.Unix(0, notAfterNS.Int64).UTC(), CA: ca.String}
}

// KeepReport keeps report, a JSON object, as the last report of the device
// did, as it is, in place of the one before, with the clock's time as the
// time it arrived, which it returns. It is no change of the device: its
// change number and its desired state stay. A device that does not exist is
// ErrUnknownDevice, and nothing is kept.
func (s *Store) KeepReport(ctx context.Context, did string, report json.RawMessage) (time.Time, error) {
	seen := s.now().UTC()
	res, err := s.db.SqlDB.ExecContext(ctx, `UPDATE devices SET actual = ?, last_seen_ns = ? WHERE did = ?`,
		string(report), seen.UnixNano(), did)
	if err != nil {
		return time.Time{}, fmt.Errorf("keeping the report of device %s: %w", did, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return time.Time{}, fmt.Errorf("keeping the report of device %s: %w", did, err)
	}
	if n == 0 {
		return time.Time{}, ErrUnknownDevice
	}
	return seen, nil
}

// DeviceCounts is how many devices are in each state.
type DeviceCounts struct {
	Online   int `json:"online"`
	Offline  int `json:"offline"`
	Enrolled int `json:"enrolled"`
}

// CountDevices counts the devices of each state at the clock's time, in one
// read.
func (s *Store) CountDevices(ctx context.Context) (DeviceCounts, error) {
	since := onlineSince(s.now()).UnixNano()
	var c DeviceCounts
	err := s.db.SqlDB.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(last_seen_ns > ?), 0), COALESCE(SUM(last_seen_ns <= ?), 0), COALESCE(SUM(last_seen_ns IS NULL), 0) FROM devices`,
		since, since).Scan(&c.Online, &c.Offline, &c.Enrolled)
	if err != nil {
		return DeviceCounts{}, fmt.Errorf("counting devices: %w", err)
	}
	return c, nil
}

// LabelDevice changes the labels of the device did under a new change number:
// each key of labels with a value sets that label, each with nil removes it,
// and the device's other labels are left as they are. It returns the device
// as stored. A device that does not exist is ErrUnknownDevice; no key, or a
// key or a value that breaks the rule for labels, is an error of
// ErrInvalidDevice naming it. Either changes no label.
func (s *Store) LabelDevice(ctx context.Context, did string, labels map[string]*string) (Device, error) {
	if len(labels) == 0 {
		return Device{}, invalidDevice(errors.New("missing labels: give one or more label keys, each with a value to set or null to remove"))
	}
	keys := slices.Sorted(maps.Keys(labels))
	for _, k := range keys {
		var err error
		if v := labels[k]; v != nil {
			err = checkPair("labels", k, *v)
		} else {
			err = checkKey("labels", k)
		}
		if err != nil {
			return Device{}, invalidDevice(err)
		}
	}
	return s.changeDevice(ctx, did, func(_ *sql.Tx, d *Device) error {
		for _, k := range keys {
			if v := labels[k]; v != nil {
				d.Labels[k] = *v
			} else {
				delete(d.Labels, k)
			}
		}
		return nil
	})
}

// SetOverride replaces the override of the device did with o under a new
// change number, and returns the device as stored. A device that does not
// exist is ErrUnknownDevice; an o that sets neither part, or an update mode
// other than automatic and safe, an error of ErrInvalidDevice; a release
// that does not exist catalog.ErrUnknownRelease, and a release of another
// device type than the device's a *catalog.TypeMismatchError. Each leaves
// the override as it was.
func (s *Store) SetOverride(ctx context.Context, did string, o Override) (Device, error) {
	if o.Release == nil && o.UpdateMode == nil {
		return Device{}, invalidDevice(errors.New("missing release and update_mode: an override needs a release, an update mode or both"))
	}
	if o.UpdateMode != nil && *o.UpdateMode != UpdateModeAutomatic && *o.UpdateMode != UpdateModeSafe {
		return Device{}, invalidDevice(fmt.Errorf("invalid update_mode: %q is not %s or %s", *o.UpdateMode, UpdateModeAutomatic, UpdateModeSafe))
	}
	return s.changeDevice(ctx, did, func(tx *sql.Tx, d *Device) error {
		if o.Release != nil {
			if err := catalog.ReleaseOfType(ctx, tx, *o.Release, d.DeviceType); err != nil {
				return err
			}
		}
		d.Override = &Override{Release: o.Release, UpdateMode: o.UpdateMode}
		return nil
	})
}

// ClearOverride removes the override of the device did, if it has one, under
// a new change number, and returns the device as stored. A device that does
// not exist is ErrUnknownDevice.
func (s *Store) ClearOverride(ctx context.Context, did string) (Device, error) {
	return s.changeDevice(ctx, did, func(_ *sql.Tx, d *Device) error {
		d.Override = nil
		return nil
	})
}

// SetMetricsOverride replaces the metrics setting of the device did, which
// holds in place of its fleet's, with m under a new change number, also
// when it changes nothing, and returns the device as stored; its override
// of release and update mode stays as it is. A device that does not exist
// is ErrUnknownDevice; an m whose interval is out of its bounds an error of
// ErrInvalidDevice naming interval_seconds. Either changes nothing.
func (s *Store) SetMetricsOverride(ctx context.Context, did string, m Metrics) (Device, error) {
	if err := CheckMetrics(m); err != nil {
		return Device{}, invalidDevice(err)
	}
	return s.changeDevice(ctx, did, func(_ *sql.Tx, d *Device) error {
		d.MetricsOverride = &m
		return nil
	})
}

// ClearMetricsOverride removes the metrics setting of the device did, if it
// has one, under a new change number, so that it follows its fleet's again,
// and returns the device as stored; its override of release and update mode
// stays as it is. A device that does not exist is ErrUnknownDevice.
func (s *Store) ClearMetricsOverride(ctx context.Context, did string) (Device, error) {
	return s.changeDevice(ctx, did, func(_ *sql.Tx, d *Device) error {
		d.MetricsOverride = nil
		return nil
	})
}

// DeleteDevice removes the device did, and tells every hook registered with
// OnDeviceDelete in the same transaction; the error of one undoes the
// deletion and is returned. A device that does not exist is
// ErrUnknownDevice. Once the deletion is committed, it tells what
// OnDevicesChanged registered.
func (s *Store) DeleteDevice(ctx context.Context, did string) error {
	s.mu.RLock()
	hooks := slices.Clone(s.deleteHooks)
	s.mu.RUnlock()
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM devices WHERE did = ?`, did)
		if err != nil {
			return fmt.Errorf("deleting device %s: %w", did, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("deleting device %s: %w", did, err)
		}
		if n == 0 {
			return ErrUnknownDevice
		}
		for _, fn := range hooks {
			if err := fn(ctx, tx, did); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.DevicesChanged()
	return nil
}

// changeDevice reads the device did in one transaction, lets change alter its
// labels, its override or its metrics setting, writes them back under a new change number, and works
// out the device's fleet, conditions and desired state by that change. It
// returns the device as written. A device that does not exist is
// ErrUnknownDevice, and an error of change is returned as it is; either
// writes nothing.
func (s *Store) changeDevice(ctx context.Context, did string, change func(tx *sql.Tx, d *Device) error) (Device, error) {
	var d Device
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		d, err = scanDevice(tx.QueryRowContext(ctx, `SELECT `+deviceColumns+` FROM devices WHERE did = ?`, did), s.now())
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnknownDevice
		}
		if err != nil {
			return fmt.Errorf("reading device %s: %w", did, err)
		}
		if err := change(tx, &d); err != nil {
			return err
		}
		labels, err := json.Marshal(d.Labels)
		if err != nil {
			return fmt.Errorf("encoding the labels of device %s: %w", did, err)
		}
		var release, mode sql.NullString
		if d.Override != nil {
			release, mode = nullString(d.Override.Release), nullString(d.Override.UpdateMode)
		}
		var metricsEnabled sql.NullBool
		var metricsInterval sql.NullInt64
		if m := d.MetricsOverride; m != nil {
			metricsEnabled = sql.NullBool{Bool: m.Enabled, Valid: true}
			metricsInterval = sql.NullInt64{Int64: m.IntervalSeconds, Valid: true}
		}
		if d.Change, err = nextChange(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE devices SET labels = ?, override_release = ?, override_update_mode = ?, metrics_enabled = ?, metrics_interval = ?, last_change = ? WHERE did = ?`,
			string(labels), release, mode, metricsEnabled, metricsInterval, d.Change, did); err != nil {
			return fmt.Errorf("changing device %s: %w", did, err)
		}
		if err := s.workOutDevice(ctx, tx, d.Change, did); err != nil {
			return err
		}
		d, err = scanDevice(tx.QueryRowContext(ctx, `SELECT `+deviceColumns+` FROM devices WHERE did = ?`, did), s.now())
		if err != nil {
			return fmt.Errorf("reading device %s: %w", did, err)
		}
		return s.deviceFeatures(ctx, tx, &d)
	})
	if err != nil {
		return Device{}, err
	}
	return d, nil
}

// deviceColumns are the columns scanDevice reads, in its order.
const deviceColumns = `did, device_type, labels, fleet, override_release, override_update_mode, metrics_enabled, metrics_interval, conditions, desired, actual, last_seen_ns, cert_not_after_ns, cert_ca, last_change, created_ns`

// deviceColumnsWithoutReport are deviceColumns for a reader that does not
// need the device's last report, which can be large: scanDevice reads the
// device as one that has none.
const deviceColumnsWithoutReport = `did, device_type, labels, fleet, override_release, override_update_mode, metrics_enabled, metrics_interval, conditions, desired, NULL, last_seen_ns, cert_not_after_ns, cert_ca, last_change, created_ns`

// scanDevice reads a device from row, whose columns are deviceColumns, in
// the state it is in at now.
func scanDevice(row rowScanner, now time.Time) (Device, error) {
	var (
		d                            Device
		labels, conditions, desired  string
		fleet, release, mode, actual sql.NullString
		lastSeenNS, certNotAfterNS   sql.NullInt64
		certCA                       sql.NullString
		metricsEnabled               sql.NullBool
		metricsInterval              sql.NullInt64
		createdNS                    int64
	)
	if err := row.Scan(&d.DID, &d.DeviceType, &labels, &fleet, &release, &mode, &metricsEnabled, &metricsInterval, &conditions, &desired, &actual, &lastSeenNS, &certNotAfterNS, &certCA, &d.Change, &createdNS); err != nil {
		return Device{}, err
	}
	d.Certificate = certificateOf(certNotAfterNS, certCA)
	if actual.Valid {
		d.Actual = json.RawMessage(actual.String)
	}
	if lastSeenNS.Valid {
		seen := time.Unix(0, lastSeenNS.Int64).UTC()
		d.LastSeen = &seen
	}
	d.State = stateAt(d.LastSeen, now)
	if fleet.Valid {
		d.Fleet = &fleet.String
	}
	if release.Valid || mode.Valid {
		d.Override = &Override{}
		if release.Valid {
			d.Override.Release = &release.String
		}
		if mode.Valid {
			d.Override.UpdateMode = &mode.String
		}
	}
	if metricsEnabled.Valid && metricsInterval.Valid {
		d.MetricsOverride = &Metrics{Enabled: metricsEnabled.Bool, IntervalSeconds: metricsInterval.Int64}
	}
	if err := json.Unmarshal([]byte(labels), &d.Labels); err != nil {
		return Device{}, fmt.Errorf("decoding the labels of device %s: %w", d.DID, err)
	}
	if err := json.Unmarshal([]byte(conditions), &d.Conditions); err != nil {
		return Device{}, fmt.Errorf("decoding the conditions of device %s: %w", d.DID, err)
	}
	if err := json.Unmarshal([]byte(desired), &d.Desired); err != nil {
		return Device{}, fmt.Errorf("decoding the desired state of device %s: %w", d.DID, err)
	}
	if d.Labels == nil {
		d.Labels = map[string]string{}
	}
	if d.Conditions == nil {
		d.Conditions = []Condition{}
	}
	// The features added to the device are another store's: whoever shows
	// the device reads them (deviceFeatures).
	d.Features = []AddedFeature{}
	if d.Desired.Apps == nil {
		d.Desired.Apps = []catalog.App{}
	}
	// A desired state stored before there were features names none.
	if d.Desired.Features == nil {
		d.Desired.Features = []Feature{}
	}
	if d.Desired.AvailableFeatures == nil {
		d.Desired.AvailableFeatures = []AvailableFeature{}
	}
	// A desired state stored before there were metrics settings is off at
	// the default interval, as a working-out of it gives.
	d.Desired.Metrics = d.Desired.Metrics.orDefault()
	d.CreatedAt = time.Unix(0, createdNS).UTC()
	return d, nil
}
