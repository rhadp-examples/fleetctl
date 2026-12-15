package mcpserver

import (
	"net/http"
	"slices"
)

// The arguments every list action takes, to page through what it lists.
var (
	limitArg  = Arg{Name: "limit", Kind: KindInteger, Description: "Most items to return, 1 to 1000; the fleet service's default when left out."}
	cursorArg = Arg{Name: "cursor", Kind: KindString, Description: "The next_cursor of the previous page, to continue after it."}
)

// nameArg is the required name of the device type, release or fleet an action
// is on.
func nameArg(noun string) Arg {
	return Arg{Name: "name", Kind: KindString, Required: true, Description: "The name of the " + noun + "."}
}

// didArg is the required DID of the device an action is on.
var didArg = Arg{Name: "did", Kind: KindString, Required: true, Description: "The device's DID, 32 hexadecimal characters."}

// changeArg is the required id of the held change an action decides.
var changeArg = Arg{Name: "change", Kind: KindString, Required: true,
	Description: "The id of the held change, as approval_list gives it, such as app-web-0123456789ab or os-0123456789ab."}

// readActions are the actions that only read: the CA, the status, the audit log, and
// the list and show of device types, releases, fleets, devices, enrollment
// tokens and enrollment requests, and the lists of the held changes and of
// the entitlements.
func readActions() []Action {
	return slices.Concat(serviceReadActions(), deviceTypeReadActions(), releaseReadActions(),
		fleetReadActions(), deviceReadActions(), enrollmentReadActions(), approvalReadActions(), entitlementReadActions())
}

// serviceReadActions read the fleet service's own: its CA, its status and
// its audit log.
func serviceReadActions() []Action {
	return []Action{
		{
			Name:        "ca_show",
			Description: "Show every CA certificate the fleet service trusts, in PEM form, with when each expires, and whether a CA is being replaced (replacing). While one is, overlap holds when the overlap started and ends, the fingerprints of the old and the new CA and how many devices are still under the old one (devices_under_old_ca); else it is null. Any credential may call it.",
			Method:      http.MethodGet,
			Path:        "/ca",
		},
		{
			Name:        "status",
			Description: "Show whether the fleet service is connected to the broker (broker: connected or unreachable) and how many devices are in each state (devices: online, offline, enrolled). Needs devices:read.",
			Method:      http.MethodGet,
			Path:        "/status",
		},
		{
			Name:        "audit_list",
			Description: "List audit log entries, newest first: who changed what, with which credential, and the request id. Needs audit:read.",
			Method:      http.MethodGet,
			Path:        "/audit",
			Args: []Arg{
				{Name: "since", Kind: KindString, Description: "Only entries made at or after this time, in RFC 3339."},
				{Name: "user", Kind: KindString, Description: "Only entries made by this user id, or admin-token."},
				{Name: "resource", Kind: KindString, Description: "Only entries on this resource, such as fleets/prod, or below it."},
				limitArg, cursorArg,
			},
		},
	}
}

// deviceTypeReadActions list and show device types.
func deviceTypeReadActions() []Action {
	return []Action{
		{
			Name:        "device_type_list",
			Description: "List device types in the order of their names. Needs device_types:read.",
			Method:      http.MethodGet,
			Path:        "/device-types",
			Args:        []Arg{limitArg, cursorArg},
		},
		{
			Name:        "device_type_show",
			Description: "Show a device type: its OS image repository, architecture and default release. Needs device_types:read.",
			Method:      http.MethodGet,
			Path:        "/device-types/:name",
			Args:        []Arg{nameArg("device type")},
		},
	}
}

// releaseReadActions list and show releases.
func releaseReadActions() []Action {
	return []Action{
		{
			Name:        "release_list",
			Description: "List releases in the order of their names. Needs releases:read.",
			Method:      http.MethodGet,
			Path:        "/releases",
			Args: []Arg{
				{Name: "type", Kind: KindString, Description: "Only releases of this device type."},
				limitArg, cursorArg,
			},
		},
		{
			Name:        "release_show",
			Description: "Show a release: its device type, OS image digest and apps. Needs releases:read.",
			Method:      http.MethodGet,
			Path:        "/releases/:name",
			Args:        []Arg{nameArg("release")},
		},
	}
}

// fleetReadActions list and show fleets.
func fleetReadActions() []Action {
	return []Action{
		{
			Name:        "fleet_list",
			Description: "List fleets in the order of their names. Needs fleets:read.",
			Method:      http.MethodGet,
			Path:        "/fleets",
			Args:        []Arg{limitArg, cursorArg},
		},
		{
			Name:        "fleet_show",
			Description: "Show a fleet: its device type, selector, release, update mode and config values. Needs fleets:read.",
			Method:      http.MethodGet,
			Path:        "/fleets/:name",
			Args:        []Arg{nameArg("fleet")},
		},
	}
}

// deviceReadActions list and show devices.
func deviceReadActions() []Action {
	return []Action{
		{
			Name:        "device_list",
			Description: "List devices in the order of their DIDs; the filters given must all match. Needs devices:read.",
			Method:      http.MethodGet,
			Path:        "/devices",
			Args: []Arg{
				{Name: "fleet", Kind: KindString, Description: "Only the members of this fleet."},
				{Name: "type", Kind: KindString, Description: "Only devices of this device type."},
				{Name: "label", Kind: KindStringList, Description: "Only devices with every one of these labels, each k=v."},
				{Name: "state", Kind: KindString, Description: "Only devices in this state: enrolled (never reported), online (reported less than 180 s ago) or offline."},
				limitArg, cursorArg,
			},
		},
		{
			Name:        "device_show",
			Description: "Show a device with its state, labels, override and desired state, and beside it actual, the last inventory the device reported (null before the first), with last_seen, the time that report arrived, and certificate, when the certificate last issued to the device expires (not_after) and the SHA-256 fingerprint of the CA it is under (ca), null when none was recorded. Needs devices:read.",
			Method:      http.MethodGet,
			Path:        "/devices/:did",
			Args:        []Arg{didArg},
		},
	}
}

// enrollmentReadActions list enrollment tokens and enrollment requests.
func enrollmentReadActions() []Action {
	return []Action{
		{
			Name:        "enrollment_token_list",
			Description: "List enrollment tokens, newest first, without their plaintexts. Needs enrollments:read.",
			Method:      http.MethodGet,
			Path:        "/enrollment-tokens",
			Args:        []Arg{limitArg, cursorArg},
		},
		{
			Name:        "enrollment_list",
			Description: "List enrollment requests, newest first. Needs enrollments:read.",
			Method:      http.MethodGet,
			Path:        "/enrollments",
			Args: []Arg{
				{Name: "state", Kind: KindString, Description: "Only requests in this state: pending, approved or rejected."},
				limitArg, cursorArg,
			},
		},
	}
}

// approvalReadActions list the changes devices hold back.
func approvalReadActions() []Action {
	return []Action{
		{
			Name: "approval_list",
			Description: "List the changes devices in safe mode hold back, in the order of their DIDs and then the changes' ids: " +
				"each an app restart, an app removal, the stop of a running feature the device is to have no more or a reboot " +
				"into an OS image that waits for the operator's approval and the device's own. Returns approvals, each with " +
				"did, id, kind (app, os or feature), target, summary, state " +
				"(awaiting-approval or denied), reason (why it waits: device-state-unavailable, device-not-safe, " +
				"operator-approval-missing or operator-denied), and the operator's decision (approved, denied or null) with " +
				"decided_by and decided_at; and next_cursor when more remain. Needs approvals:read.",
			Method: http.MethodGet,
			Path:   "/approvals",
			Args: []Arg{
				{Name: "did", Kind: KindString, Description: "Only the changes of the device with this DID."},
				limitArg, cursorArg,
			},
		},
	}
}

// entitlementReadActions list the devices' entitlements to features on
// demand.
func entitlementReadActions() []Action {
	return []Action{
		{
			Name: "entitlement_list",
			Description: "List the entitlements in force, in the order of their DIDs and then their features: each a device's right to " +
				"a feature on demand, without those that have ended. Returns entitlements, each with did, feature, until (null for " +
				"no end), granted_by and granted_at; and next_cursor when more remain. Needs entitlements:read.",
			Method: http.MethodGet,
			Path:   "/entitlements",
			Args: []Arg{
				{Name: "did", Kind: KindString, Description: "Only the entitlements of the device with this DID."},
				limitArg, cursorArg,
			},
		},
	}
}
