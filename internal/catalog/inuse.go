package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// Kind is a kind of object of the catalog that something can refer to.
type Kind string

// The kinds of object a reference can be registered for. A Kind is also how
// a refusal names the object.
const (
	KindDeviceType Kind = "device type"
	KindRelease    Kind = "release"
)

// maxNamedReferrers is how many of the references a refused delete names.
const maxNamedReferrers = 10

// ReferenceSource reports what refers to the object name of the kind it is
// registered for, each as the resource path the audit log names it by
// (releases/r1, device-types/demo-a, fleets/f1); none is nil or empty. It is
// asked inside the transaction of the delete, and reads through tx, so that
// no reference can be added between the question and the delete.
type ReferenceSource func(ctx context.Context, tx *sql.Tx, name string) ([]string, error)

// InUseError is the error of a delete refused because something refers to
// the object.
type InUseError struct {
	// Kind is the kind of the object.
	Kind Kind
	// Name is the object's name.
	Name string
	// Referrers is every reference, sorted, without duplicates.
	Referrers []string
}

// Error names the object, at most ten of its references and how many there
// are.
func (e *InUseError) Error() string {
	n := len(e.Referrers)
	noun := "references"
	if n == 1 {
		noun = "reference"
	}
	named := e.Referrers
	more := ""
	if len(named) > maxNamedReferrers {
		named = named[:maxNamedReferrers]
		more = fmt.Sprintf(" and %d more", n-maxNamedReferrers)
	}
	return fmt.Sprintf("%s %q is in use by %d %s: %s%s", e.Kind, e.Name, n, noun, strings.Join(named, ", "), more)
}

// RegisterReferences adds src to the references asked before an object of
// kind is deleted: a delete is refused while any registered source reports
// a reference. The catalog registers its own, the releases of a device type
// and the device types whose default a release is; the resources that later
// refer to the catalog's objects register theirs here, without a change to
// the deletes.
func (s *Store) RegisterReferences(kind Kind, src ReferenceSource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sources == nil {
		s.sources = map[Kind][]ReferenceSource{}
	}
	s.sources[kind] = append(s.sources[kind], src)
}

// refuseInUse asks every source registered for kind what refers to name,
// within tx, and returns an *InUseError when any reports a reference.
func (s *Store) refuseInUse(ctx context.Context, tx *sql.Tx, kind Kind, name string) error {
	s.mu.RLock()
	sources := slices.Clone(s.sources[kind])
	s.mu.RUnlock()

	var referrers []string
	for _, src := range sources {
		refs, err := src(ctx, tx, name)
		if err != nil {
			return fmt.Errorf("asking what refers to %s %q: %w", kind, name, err)
		}
		referrers = append(referrers, refs...)
	}
	if len(referrers) == 0 {
		return nil
	}
	slices.Sort(referrers)
	return &InUseError{Kind: kind, Name: name, Referrers: slices.Compact(referrers)}
}

// releasesOfDeviceType reports the releases of the device type name.
func releasesOfDeviceType(ctx context.Context, tx *sql.Tx, name string) ([]string, error) {
	return queryReferrers(ctx, tx, releaseResource,
		`SELECT name FROM releases WHERE device_type = ? ORDER BY name`, name)
}

// deviceTypesDefaultingTo reports the device types whose default release is
// the release name.
func deviceTypesDefaultingTo(ctx context.Context, tx *sql.Tx, name string) ([]string, error) {
	return queryReferrers(ctx, tx, deviceTypeResource,
		`SELECT name FROM device_types WHERE default_release = ? ORDER BY name`, name)
}

// queryReferrers runs query, which selects names, with name, and returns each
// as resource gives its path.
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
