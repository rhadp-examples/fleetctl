package fleets

import (
	"context"
	"database/sql"

	"github.com/rhadp/fleetctl/internal/catalog"
)

// fleetResource is the path the audit log and a refused delete name the
// fleet name by.
func fleetResource(name string) string { return "fleets/" + name }

// deviceResource is the path the audit log and a refused delete name the
// device did by.
func deviceResource(did string) string { return "devices/" + did }

// registerReferences registers with cat what refers to its objects from
// here, so that it refuses to delete them: a fleet and a device refer to
// their device type, a fleet to its release, and a device to its override's
// release and to the release of its desired state, which it keeps while a
// fleet conflict or a render error stops it from being worked out again.
func registerReferences(cat *catalog.Store) {
	cat.RegisterReferences(catalog.KindDeviceType, fleetsOfDeviceType)
	cat.RegisterReferences(catalog.KindDeviceType, devicesOfDeviceType)
	cat.RegisterReferences(catalog.KindRelease, fleetsOfRelease)
	cat.RegisterReferences(catalog.KindRelease, devicesOverriddenToRelease)
	cat.RegisterReferences(catalog.KindRelease, devicesDesiringRelease)
}

// fleetsOfDeviceType reports the fleets of the device type name.
func fleetsOfDeviceType(ctx context.Context, tx *sql.Tx, name string) ([]string, error) {
	return queryReferrers(ctx, tx, fleetResource, `SELECT name FROM fleets WHERE device_type = ? ORDER BY name`, name)
}

// devicesOfDeviceType reports the devices of the device type name.
func devicesOfDeviceType(ctx context.Context, tx *sql.Tx, name string) ([]string, error) {
	return queryReferrers(ctx, tx, deviceResource, `SELECT did FROM devices WHERE device_type = ? ORDER BY did`, name)
}

// fleetsOfRelease reports the fleets whose release is the release name.
func fleetsOfRelease(ctx context.Context, tx *sql.Tx, name string) ([]string, error) {
	return queryReferrers(ctx, tx, fleetResource, `SELECT name FROM fleets WHERE release_name = ? ORDER BY name`, name)
}

// devicesOverriddenToRelease reports the devices whose override names the
// release name.
func devicesOverriddenToRelease(ctx context.Context, tx *sql.Tx, name string) ([]string, error) {
	return queryReferrers(ctx, tx, deviceResource, `SELECT did FROM devices WHERE override_release = ? ORDER BY did`, name)
}

// devicesDesiringRelease reports the devices whose stored desired state
// names the release name.
func devicesDesiringRelease(ctx context.Context, tx *sql.Tx, name string) ([]string, error) {
	return queryReferrers(ctx, tx, deviceResource,
		`SELECT did FROM devices WHERE json_extract(desired, '$.release') = ? ORDER BY did`, name)
}

// queryReferrers runs query, which selects names, with name through tx, and
// returns each as resource gives its path.
func queryReferrers(ctx context.Context, tx *sql.Tx, resource func(string) string, query, name string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		refs = append(refs, resource(n))
	}
	return refs, rows.Err()
}
