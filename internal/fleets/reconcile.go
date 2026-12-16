package fleets

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/rhadp/fleetctl/internal/catalog"
)

// The working-out: every change that carries a change number works out the
// fleet, the conditions and the desired state of every device it can affect,
// with WorkOut, and stores them under its number. A change of a fleet or of a
// device does so inside its own transaction, so its answer is already worked
// in, and once that transaction is committed the devices whose desired state
// got another change number are told to whoever registered with
// OnDesiredChange; a change of a device type's default release does so inside the
// catalog's transaction of the change (defaultReleaseChanged); a change of
// what another store keeps, such as a feature added or an entitlement that
// ended, is worked in under a number taken only when a device comes out
// other than stored (WorkIn); and NewStore works in whatever a stop left out
// (catchUp). A test can hold the
// working-out back (HoldWorkingOut).

// HoldWorkingOut holds the working-out of desired state back, for the tests
// of what waits for it, until release is called: meanwhile a change is
// written with its change number as always, but the devices it affects keep
// the fleet, the conditions and the desired state they had, as if the
// working-out were slow. release ends the hold and works in every change
// held back, as a start works in what a stop left out, and returns the error
// of doing so. Holds do not nest. Only tests hold; the fleet service never
// does, and a store that is not held pays one atomic load per working-out.
//
// Call release only after every change made during the hold has been
// answered: a change whose transaction saw the hold, and that commits after
// release has read the devices, is left out of the working-in, and its
// devices stay as they were until a later change of them or a start works
// them out.
func (s *Store) HoldWorkingOut() (release func(context.Context) error) {
	s.held.Store(true)
	return func(ctx context.Context) error {
		s.held.Store(false)
		return s.catchUp(ctx)
	}
}

// workOutDevice works out the device did, inside tx, by the change numbered
// change, and stores the result.
func (s *Store) workOutDevice(ctx context.Context, tx *sql.Tx, change int64, did string) error {
	devices, err := readDevices(ctx, tx, s.now(), `WHERE did = ?`, did)
	if err != nil {
		return err
	}
	return s.workOutAll(ctx, tx, change, devices)
}

// workOutDevices works out every device affected reports true for, inside tx,
// by the change numbered change, and stores the results.
func (s *Store) workOutDevices(ctx context.Context, tx *sql.Tx, change int64, affected func(Device) bool) error {
	all, err := readDevices(ctx, tx, s.now(), ``)
	if err != nil {
		return err
	}
	return s.workOutAll(ctx, tx, change, slices.DeleteFunc(all, func(d Device) bool { return !affected(d) }))
}

// workOutAll works out devices, inside tx, by the change numbered change, and
// stores the results; while the working-out is held, it leaves them as they
// are.
func (s *Store) workOutAll(ctx context.Context, tx *sql.Tx, change int64, devices []Device) error {
	if len(devices) == 0 || s.held.Load() {
		return nil
	}
	in, err := s.readInputs(ctx, tx, devices)
	if err != nil {
		return err
	}
	for _, d := range devices {
		if err := s.storeWorkedOut(ctx, tx, d, WorkOut(d, in, change)); err != nil {
			return err
		}
	}
	return nil
}

// storeWorkedOut stores worked, the device before as it was worked out, and
// keeps for the time after tx whether its desired state got another change
// number: a device that keeps its desired state through a change keeps the
// number as well.
func (s *Store) storeWorkedOut(ctx context.Context, tx *sql.Tx, before, worked Device) error {
	if err := writeWorkedOut(ctx, tx, worked); err != nil {
		return err
	}
	if worked.Desired.Change != before.Desired.Change {
		s.noteWorked(tx, worked.DID)
	}
	return nil
}

// fleetAffects returns what a change of a fleet, from before to after (nil
// for a fleet created or deleted), can affect: every device whose labels
// match its selector before or after the change, of its device type or,
// for a selector with a pair, of another, which a type mismatch concerns,
// and every device that was its member.
func fleetAffects(before, after *Fleet) func(Device) bool {
	name := ""
	if before != nil {
		name = before.Name
	}
	return func(d Device) bool {
		return selects(before, d) || selects(after, d) || (name != "" && d.Fleet != nil && *d.Fleet == name)
	}
}

// selects reports whether the fleet f, when there is one, makes the device d
// a member or shows it with a type mismatch.
func selects(f *Fleet, d Device) bool {
	return f != nil && matches(f.Selector, d.Labels) && (f.DeviceType == d.DeviceType || len(f.Selector) > 0)
}

// defaultReleaseChanged works out, inside tx, under a new change number,
// every device of the device type deviceType, whose default release was set
// or cleared. The catalog calls it in the transaction of the change, after
// the change is written; its error undoes the change.
func (s *Store) defaultReleaseChanged(ctx context.Context, tx *sql.Tx, deviceType string) error {
	change, err := nextChange(ctx, tx)
	if err != nil {
		return err
	}
	return s.workOutDevices(ctx, tx, change, func(d Device) bool { return d.DeviceType == deviceType })
}

// catchUp works in every change that was written and not worked in, as a
// change of a default release is when the catalog takes it with no fleets
// store registered to work it out. An entitlement that ended while the fleet
// service was stopped is not among them: it ends at the first pass after the
// start, which tells its device.
func (s *Store) catchUp(ctx context.Context) error {
	return s.withTx(ctx, func(tx *sql.Tx) error { return s.workIn(ctx, tx) })
}

// WorkIn runs write, a change of what a working-out rests on that another
// store keeps, in a transaction, and works the change in before the
// transaction ends, so that whoever made it reads devices that have it
// already: every device whose fleet, conditions or desired state come out
// other than stored is worked out under one new change number, and told to
// whoever registered with OnDesiredChange once the transaction is
// committed. A change that leaves every device as it is takes no number. The
// error of write undoes it and is returned; a nil write works in what
// changed by itself, as an entitlement does when it ends. While the
// working-out is held (HoldWorkingOut), write runs and the devices stay as
// they are.
func (s *Store) WorkIn(ctx context.Context, write func(tx *sql.Tx) error) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if write != nil {
			if err := write(tx); err != nil {
				return err
			}
		}
		if s.held.Load() {
			return nil
		}
		return s.workIn(ctx, tx)
	})
}

// workIn works out every device again, inside tx, by the number of its
// stored desired state; a device whose fleet, conditions or desired state
// come out other than stored is behind, and every one behind is worked out
// under one new change number. When none is behind it takes no number.
func (s *Store) workIn(ctx context.Context, tx *sql.Tx) error {
	devices, err := readDevices(ctx, tx, s.now(), ``)
	if err != nil {
		return err
	}
	if len(devices) == 0 {
		return nil
	}
	in, err := s.readInputs(ctx, tx, devices)
	if err != nil {
		return err
	}
	var behind []Device
	for _, d := range devices {
		same, err := sameWorkedOut(d, WorkOut(d, in, d.Desired.Change))
		if err != nil {
			return err
		}
		if !same {
			behind = append(behind, d)
		}
	}
	if len(behind) == 0 {
		return nil
	}
	change, err := nextChange(ctx, tx)
	if err != nil {
		return err
	}
	for _, d := range behind {
		if err := s.storeWorkedOut(ctx, tx, d, WorkOut(d, in, change)); err != nil {
			return err
		}
	}
	return nil
}

// sameWorkedOut reports whether a and b have the same fleet, conditions and
// desired state, as they are stored.
func sameWorkedOut(a, b Device) (bool, error) {
	fa, ca, da, err := encodeWorkedOut(a)
	if err != nil {
		return false, err
	}
	fb, cb, db, err := encodeWorkedOut(b)
	if err != nil {
		return false, err
	}
	return fa == fb && bytes.Equal(ca, cb) && bytes.Equal(da, db), nil
}

// encodeWorkedOut returns the fleet, the conditions and the desired state of
// d as they are stored.
func encodeWorkedOut(d Device) (fleet sql.NullString, conditions, desired []byte, err error) {
	if conditions, err = json.Marshal(d.Conditions); err != nil {
		return fleet, nil, nil, fmt.Errorf("encoding the conditions of device %s: %w", d.DID, err)
	}
	if desired, err = json.Marshal(d.Desired); err != nil {
		return fleet, nil, nil, fmt.Errorf("encoding the desired state of device %s: %w", d.DID, err)
	}
	return nullString(d.Fleet), conditions, desired, nil
}

// writeWorkedOut stores the fleet, the conditions and the desired state of d.
func writeWorkedOut(ctx context.Context, tx *sql.Tx, d Device) error {
	fleet, conditions, desired, err := encodeWorkedOut(d)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE devices SET fleet = ?, conditions = ?, desired = ? WHERE did = ?`,
		fleet, string(conditions), string(desired), d.DID); err != nil {
		return fmt.Errorf("storing the desired state of device %s: %w", d.DID, err)
	}
	return nil
}

// readDevices reads the devices the clause where (empty for all) with args
// chooses, through tx, in the order of their DIDs, each in the state it is
// in at now and without its last report: a desired state rests on nothing a
// device reports, and working one out reads every device.
func readDevices(ctx context.Context, tx *sql.Tx, now time.Time, where string, args ...any) ([]Device, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+deviceColumnsWithoutReport+` FROM devices `+where+` ORDER BY did`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading devices: %w", err)
	}
	defer rows.Close()
	var devices []Device
	for rows.Next() {
		d, err := scanDevice(rows, now)
		if err != nil {
			return nil, fmt.Errorf("reading devices: %w", err)
		}
		devices = append(devices, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading devices: %w", err)
	}
	return devices, nil
}

// readInputs reads, through tx, what working out devices rests on: every
// device type with its default release, every fleet, the releases of the
// device types of devices, the only ones a device of those types can run,
// and, from a store with features, the feature adds and the entitlements
// that are stored.
func (s *Store) readInputs(ctx context.Context, tx *sql.Tx, devices []Device) (Inputs, error) {
	in := Inputs{Registry: s.registry}
	if s.features != nil {
		var err error
		if in.FeatureAdds, in.Entitlements, err = s.features(ctx, tx); err != nil {
			return Inputs{}, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT name, os_image_repository, default_release FROM device_types`)
	if err != nil {
		return Inputs{}, fmt.Errorf("reading device types: %w", err)
	}
	for rows.Next() {
		var (
			dt         catalog.DeviceType
			defaultRel sql.NullString
		)
		if err := rows.Scan(&dt.Name, &dt.OSImageRepository, &defaultRel); err != nil {
			rows.Close()
			return Inputs{}, fmt.Errorf("reading device types: %w", err)
		}
		if defaultRel.Valid {
			dt.DefaultRelease = &defaultRel.String
		}
		in.DeviceTypes = append(in.DeviceTypes, dt)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Inputs{}, fmt.Errorf("reading device types: %w", err)
	}

	rows, err = tx.QueryContext(ctx, `SELECT `+fleetColumns+` FROM fleets`)
	if err != nil {
		return Inputs{}, fmt.Errorf("reading fleets: %w", err)
	}
	for rows.Next() {
		f, err := scanFleet(rows)
		if err != nil {
			rows.Close()
			return Inputs{}, fmt.Errorf("reading fleets: %w", err)
		}
		in.Fleets = append(in.Fleets, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Inputs{}, fmt.Errorf("reading fleets: %w", err)
	}

	types := map[string]bool{}
	for _, d := range devices {
		types[d.DeviceType] = true
	}
	for _, t := range slices.Sorted(maps.Keys(types)) {
		releases, err := catalog.ReleasesOfType(ctx, tx, t)
		if err != nil {
			return Inputs{}, err
		}
		in.Releases = append(in.Releases, releases...)
	}
	return in, nil
}
