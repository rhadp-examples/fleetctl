package fleets

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// The types of a device's conditions: why its desired state is not, or not
// only, what its fleet says.
const (
	// ConditionFleetConflict is a device whose labels match the selectors of
	// two or more fleets of its device type; it belongs to none of them and
	// keeps its last desired state.
	ConditionFleetConflict = "fleet-conflict"
	// ConditionTypeMismatch is a device whose labels match the selector, of
	// at least one pair, of a fleet of another device type; it is not that
	// fleet's member.
	ConditionTypeMismatch = "type-mismatch"
	// ConditionRenderError is a device a config file of whose desired
	// release cannot be rendered; it keeps its last desired state.
	ConditionRenderError = "render-error"
	// ConditionUpstreamPort is a device whose desired state would name an
	// image of a registry with a port, which a registry front cannot serve:
	// the device keeps the desired state it had.
	ConditionUpstreamPort = "upstream-port"
	// ConditionUnknownFeature is a device that a feature was added to, or to
	// whose fleet, which its desired release does not list; the feature is
	// left out of its desired state.
	ConditionUnknownFeature = "UnknownFeature"
)

// Membership returns the fleet among fleets the device d belongs to, nil for
// none, and the conditions its labels give it. It rests on d's device type
// and labels and on the fleets alone, in any order.
//
// A device matches a selector when it has every pair of it; an empty
// selector matches every device. The device belongs to the one fleet of its
// device type whose selector it matches, and to none when none does. When
// two or more do, it belongs to none of them and has a fleet-conflict
// condition naming them. Each fleet of another device type whose selector
// has a pair and matches gives it a type-mismatch condition naming that
// fleet.
func Membership(d Device, fleets []Fleet) (*Fleet, []Condition) {
	sorted := slices.SortedFunc(slices.Values(fleets), func(a, b Fleet) int { return cmp.Compare(a.Name, b.Name) })
	var (
		matching   []Fleet
		mismatches []Condition
	)
	for _, f := range sorted {
		if !matches(f.Selector, d.Labels) {
			continue
		}
		switch {
		case f.DeviceType == d.DeviceType:
			matching = append(matching, f)
		case len(f.Selector) > 0:
			mismatches = append(mismatches, Condition{
				Type: ConditionTypeMismatch,
				Message: fmt.Sprintf("the device's labels match the selector of fleet %q, which is of device type %q, not %q; it is not a member",
					f.Name, f.DeviceType, d.DeviceType),
			})
		}
	}
	conditions := []Condition{}
	var fleet *Fleet
	switch len(matching) {
	case 0:
	case 1:
		fleet = &matching[0]
	default:
		names := make([]string, len(matching))
		for i, f := range matching {
			names[i] = fmt.Sprintf("%q", f.Name)
		}
		conditions = append(conditions, Condition{
			Type: ConditionFleetConflict,
			Message: fmt.Sprintf("the device's labels match the selectors of the fleets %s and %s; it belongs to neither and keeps its last desired state",
				strings.Join(names[:len(names)-1], ", "), names[len(names)-1]),
		})
	}
	return fleet, append(conditions, mismatches...)
}

// matches reports whether labels have every pair of selector; every labels
// match an empty selector.
func matches(selector, labels map[string]string) bool {
	for k, v := range selector {
		if l, ok := labels[k]; !ok || l != v {
			return false
		}
	}
	return true
}
