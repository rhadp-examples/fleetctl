package fleets

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/catalog"
)

// The lists this package serves, named as their collections. A cursor
// carries the name of the list that issued it.
const (
	fleetList  = "fleets"
	deviceList = "devices"
)

// deviceStates are the states a device can be in, which a device list may
// filter by.
var deviceStates = []string{StateEnrolled, StateOnline, StateOffline}

// Label is one pair of a device's labels: its key and its value.
type Label struct {
	Key, Value string
}

// DeviceFilter chooses the devices of a list: those that are members of the
// fleet Fleet, of the device type DeviceType, have every pair of Labels and
// are in the state State at the time of the list. A part that is empty
// chooses every device.
type DeviceFilter struct {
	Fleet      string
	DeviceType string
	Labels     []Label
	State      string
}

// ListFleets returns at most limit fleets whose names come after after, in
// the order of their names; an empty after starts at the first. It waits for
// no change that is being written.
func (s *Store) ListFleets(ctx context.Context, after string, limit int) ([]Fleet, error) {
	rows, err := s.db.SqlDB.QueryContext(ctx,
		`SELECT `+fleetColumns+` FROM fleets WHERE name > ? ORDER BY name LIMIT ?`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("listing fleets: %w", err)
	}
	defer rows.Close()
	fleets := []Fleet{}
	for rows.Next() {
		f, err := scanFleet(rows)
		if err != nil {
			return nil, fmt.Errorf("reading fleet: %w", err)
		}
		fleets = append(fleets, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing fleets: %w", err)
	}
	// The rows are closed before the next read, which a database of one
	// connection could not make beside them.
	rows.Close()
	shown := make([]*Fleet, len(fleets))
	for i := range fleets {
		shown[i] = &fleets[i]
	}
	if err := s.fleetFeatures(ctx, s.db.SqlDB, shown...); err != nil {
		return nil, err
	}
	return fleets, nil
}

// ListDevices returns at most limit devices that filter chooses and whose
// DIDs come after after, in the order of their DIDs; an empty after starts
// at the first. The devices' states, and those a state filter chooses by,
// are the ones at the clock's time when the list is read. It waits for no
// change that is being written.
func (s *Store) ListDevices(ctx context.Context, filter DeviceFilter, after string, limit int) ([]Device, error) {
	now := s.now()
	where, args, some := devicesWhere(filter, after, now)
	if !some {
		return []Device{}, nil
	}
	rows, err := s.db.SqlDB.QueryContext(ctx,
		`SELECT `+deviceColumns+` FROM devices WHERE `+where+` ORDER BY did LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("listing devices: %w", err)
	}
	defer rows.Close()
	devices := []Device{}
	for rows.Next() {
		d, err := scanDevice(rows, now)
		if err != nil {
			return nil, fmt.Errorf("reading device: %w", err)
		}
		devices = append(devices, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing devices: %w", err)
	}
	rows.Close()
	shown := make([]*Device, len(devices))
	for i := range devices {
		shown[i] = &devices[i]
	}
	if err := s.deviceFeatures(ctx, s.db.SqlDB, shown...); err != nil {
		return nil, err
	}
	return devices, nil
}

// ListDIDs returns the DIDs of the devices ListDevices returns for the same
// arguments, in their order. It reads nothing else of a device: a caller
// that needs the DIDs alone does not read every device's last report for
// them.
func (s *Store) ListDIDs(ctx context.Context, filter DeviceFilter, after string, limit int) ([]string, error) {
	where, args, some := devicesWhere(filter, after, s.now())
	if !some {
		return []string{}, nil
	}
	rows, err := s.db.SqlDB.QueryContext(ctx,
		`SELECT did FROM devices WHERE `+where+` ORDER BY did LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("listing devices: %w", err)
	}
	defer rows.Close()
	dids := []string{}
	for rows.Next() {
		var did string
		if err := rows.Scan(&did); err != nil {
			return nil, fmt.Errorf("reading device: %w", err)
		}
		dids = append(dids, did)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing devices: %w", err)
	}
	return dids, nil
}

// devicesWhere is the condition, with its arguments, that chooses the
// devices of filter whose DIDs come after after, at the time now. some is
// false for a filter no device passes.
func devicesWhere(filter DeviceFilter, after string, now time.Time) (condition string, args []any, some bool) {
	where := []string{"did > ?"}
	args = []any{after}
	if filter.Fleet != "" {
		where = append(where, "fleet = ?")
		args = append(args, filter.Fleet)
	}
	if filter.DeviceType != "" {
		where = append(where, "device_type = ?")
		args = append(args, filter.DeviceType)
	}
	for _, l := range filter.Labels {
		where = append(where, "EXISTS (SELECT 1 FROM json_each(devices.labels) WHERE json_each.key = ? AND json_each.value = ?)")
		args = append(args, l.Key, l.Value)
	}
	// The state is not stored: it follows from when the last report
	// arrived, so the filter is on that, and chooses before the page is cut.
	switch filter.State {
	case "":
	case StateEnrolled:
		where = append(where, "last_seen_ns IS NULL")
	case StateOnline:
		where = append(where, "last_seen_ns > ?")
		args = append(args, onlineSince(now).UnixNano())
	case StateOffline:
		where = append(where, "last_seen_ns <= ?")
		args = append(args, onlineSince(now).UnixNano())
	default:
		return "", nil, false
	}
	return strings.Join(where, " AND "), args, true
}

// listFleets serves GET /fleets for credentials with fleets:read: a page of
// the fleets in the order of their names, as limit and cursor ask.
func (h *handlers) listFleets(c echo.Context) error {
	if err := apikit.RequirePermission(c, "fleets", "read"); err != nil {
		return err
	}
	q, err := catalog.ParseListQuery(c.QueryParams(), fleetList)
	if err != nil {
		return invalidRequest(c, err)
	}
	fleets, err := h.store.ListFleets(c.Request().Context(), q.After, q.Limit+1)
	if err != nil {
		return readFailed(c, err)
	}
	return c.JSON(http.StatusOK, catalog.NewPage(fleetList, q, fleets, func(f Fleet) string { return f.Name }))
}

// listDevices serves GET /devices for credentials with devices:read: a page
// of the devices the filters fleet, type, label (repeatable, key=value) and
// state choose together, in the order of their DIDs, as limit and cursor
// ask.
func (h *handlers) listDevices(c echo.Context) error {
	if err := apikit.RequirePermission(c, "devices", "read"); err != nil {
		return err
	}
	params := c.QueryParams()
	q, err := catalog.ParseListQuery(params, deviceList)
	if err != nil {
		return invalidRequest(c, err)
	}
	filter, err := parseDeviceFilter(params)
	if err != nil {
		return invalidRequest(c, err)
	}
	devices, err := h.store.ListDevices(c.Request().Context(), filter, q.After, q.Limit+1)
	if err != nil {
		return readFailed(c, err)
	}
	return c.JSON(http.StatusOK, catalog.NewPage(deviceList, q, devices, func(d Device) string { return d.DID }))
}

// parseDeviceFilter reads the filters of a device list from params: fleet,
// type, each label, which must be key=value with neither empty, and state,
// which must be a device state. Its error names the parameter it cannot use.
func parseDeviceFilter(params url.Values) (DeviceFilter, error) {
	filter := DeviceFilter{Fleet: params.Get("fleet"), DeviceType: params.Get("type")}
	for _, l := range params["label"] {
		k, v, ok := strings.Cut(l, "=")
		if !ok || k == "" || v == "" {
			return DeviceFilter{}, fmt.Errorf("invalid label: %q is not key=value", l)
		}
		filter.Labels = append(filter.Labels, Label{Key: k, Value: v})
	}
	if params.Has("state") {
		filter.State = params.Get("state")
		if !slices.Contains(deviceStates, filter.State) {
			return DeviceFilter{}, fmt.Errorf("invalid state: %q is not a device state (%s)", filter.State, strings.Join(deviceStates, ", "))
		}
	}
	return filter, nil
}
