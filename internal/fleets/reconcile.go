package fleets

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/sirupsen/logrus"
	"github.com/txsvc/fleetctl/internal/catalog"
)

// The working-out: every change that carries a change number works out the
// fleet, the conditions and the desired state of every device it can affect,
// with WorkOut, and stores them under its number. A change of a fleet or of a
// device does so inside its own transaction, so its answer is already worked
// in; a change of a device type's default release does so in a transaction
// of its own right after it (defaultReleaseChanged); and NewStore works in
// whatever a stop left out (catchUp).

// workOutDevice works out the device did, inside tx, by the change numbered
// change, and stores the result.
func workOutDevice(ctx context.Context, tx *sql.Tx, change int64, did string) error {
	devices, err := readDevices(ctx, tx, `WHERE did = ?`, did)
	if err != nil {
		return err
	}
	return workOutAll(ctx, tx, change, devices)
}

// workOutDevices works out every device affected reports true for, inside tx,
// by the change numbered change, and stores the results.
func workOutDevices(ctx context.Context, tx *sql.Tx, change int64, affected func(Device) bool) error {
	all, err := readDevices(ctx, tx, ``)
	if err != nil {
		return err
	}
	return workOutAll(ctx, tx, change, slices.DeleteFunc(all, func(d Device) bool { return !affected(d) }))
}

// workOutAll works out devices, inside tx, by the change numbered change, and
// stores the results.
func workOutAll(ctx context.Context, tx *sql.Tx, change int64, devices []Device) error {
	if len(devices) == 0 {
		return nil
	}
	in, err := readInputs(ctx, tx, devices)
	if err != nil {
		return err
	}
	for _, d := range devices {
		if err := writeWorkedOut(ctx, tx, WorkOut(d, in, change)); err != nil {
			return err
		}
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

// defaultReleaseChanged works out, under a new change number, every device of
// the device type deviceType, whose default release was set or cleared. The
// catalog calls it after the change is written; a failure is logged, and
// NewStore works the change in at the next start.
func (s *Store) defaultReleaseChanged(ctx context.Context, deviceType string) {
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		change, err := nextChange(ctx, tx)
		if err != nil {
			return err
		}
		return workOutDevices(ctx, tx, change, func(d Device) bool { return d.DeviceType == deviceType })
	})
	if err != nil {
		logrus.WithFields(logrus.Fields{
			"device_type": deviceType,
			"error":       err.Error(),
		}).Error("devices not worked out after a default release changed")
	}
}

// catchUp works in every change that was written and not worked in, as when
// the fleet service stopped between a change of a default release and its
// working-out. It works out every device again by the number of its stored
// desired state; a device whose fleet, conditions or desired state come out
// other than stored is behind, and every one behind is worked out under one
// new change number. When none is behind it takes no number.
func (s *Store) catchUp(ctx context.Context) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		devices, err := readDevices(ctx, tx, ``)
		if err != nil {
			return err
		}
		if len(devices) == 0 {
			return nil
		}
		in, err := readInputs(ctx, tx, devices)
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
			if err := writeWorkedOut(ctx, tx, WorkOut(d, in, change)); err != nil {
				return err
			}
		}
		return nil
	})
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
// chooses, through tx, in the order of their DIDs.
func readDevices(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]Device, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+deviceColumns+` FROM devices `+where+` ORDER BY did`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading devices: %w", err)
	}
	defer rows.Close()
	var devices []Device
	for rows.Next() {
		d, err := scanDevice(rows)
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
// device type with its default release, every fleet, and the releases of the
// device types of devices, the only ones a device of those types can run.
func readInputs(ctx context.Context, tx *sql.Tx, devices []Device) (Inputs, error) {
	var in Inputs
	rows, err := tx.QueryContext(ctx, `SELECT name, default_release FROM device_types`)
	if err != nil {
		return Inputs{}, fmt.Errorf("reading device types: %w", err)
	}
	for rows.Next() {
		var (
			dt         catalog.DeviceType
			defaultRel sql.NullString
		)
		if err := rows.Scan(&dt.Name, &defaultRel); err != nil {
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
		releases, err := readReleases(ctx, tx, t)
		if err != nil {
			return Inputs{}, err
		}
		in.Releases = append(in.Releases, releases...)
	}
	return in, nil
}

// readReleases reads the name and the apps of every release of the device
// type deviceType, through tx.
func readReleases(ctx context.Context, tx *sql.Tx, deviceType string) ([]catalog.Release, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name, apps FROM releases WHERE device_type = ? ORDER BY name`, deviceType)
	if err != nil {
		return nil, fmt.Errorf("reading the releases of device type %q: %w", deviceType, err)
	}
	defer rows.Close()
	var releases []catalog.Release
	for rows.Next() {
		r := catalog.Release{DeviceType: deviceType}
		var apps string
		if err := rows.Scan(&r.Name, &apps); err != nil {
			return nil, fmt.Errorf("reading the releases of device type %q: %w", deviceType, err)
		}
		if err := json.Unmarshal([]byte(apps), &r.Apps); err != nil {
			return nil, fmt.Errorf("decoding the apps of release %q: %w", r.Name, err)
		}
		releases = append(releases, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the releases of device type %q: %w", deviceType, err)
	}
	return releases, nil
}
