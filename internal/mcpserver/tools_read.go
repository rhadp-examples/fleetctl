package mcpserver

import "net/http"

// The arguments every list action takes, to page through what it lists.
var (
	limitArg  = arg{name: "limit", kind: kindInteger, description: "Most items to return, 1 to 1000; the fleet service's default when left out."}
	cursorArg = arg{name: "cursor", kind: kindString, description: "The next_cursor of the previous page, to continue after it."}
)

// nameArg is the required name of the device type, release or fleet an action
// is on.
func nameArg(noun string) arg {
	return arg{name: "name", kind: kindString, required: true, description: "The name of the " + noun + "."}
}

// didArg is the required DID of the device an action is on.
var didArg = arg{name: "did", kind: kindString, required: true, description: "The device's DID, 32 hexadecimal characters."}

// readActions are the actions that only read: the CA, the audit log, and
// the list and show of device types, releases, fleets, devices, enrollment
// tokens and enrollment requests.
func readActions() []action {
	return []action{
		{
			name:        "ca_show",
			description: "Show the CA certificates the fleet service runs under, in PEM form, with when each expires. Any credential may call it.",
			method:      http.MethodGet,
			path:        "/ca",
		},
		{
			name:        "audit_list",
			description: "List audit log entries, newest first: who changed what, with which credential, and the request id. Needs audit:read.",
			method:      http.MethodGet,
			path:        "/audit",
			args: []arg{
				{name: "since", kind: kindString, description: "Only entries made at or after this time, in RFC 3339."},
				{name: "user", kind: kindString, description: "Only entries made by this user id, or admin-token."},
				{name: "resource", kind: kindString, description: "Only entries on this resource, such as fleets/prod, or below it."},
				limitArg, cursorArg,
			},
		},
		{
			name:        "device_type_list",
			description: "List device types in the order of their names. Needs device_types:read.",
			method:      http.MethodGet,
			path:        "/device-types",
			args:        []arg{limitArg, cursorArg},
		},
		{
			name:        "device_type_show",
			description: "Show a device type: its OS image repository, architecture and default release. Needs device_types:read.",
			method:      http.MethodGet,
			path:        "/device-types/:name",
			args:        []arg{nameArg("device type")},
		},
		{
			name:        "release_list",
			description: "List releases in the order of their names. Needs releases:read.",
			method:      http.MethodGet,
			path:        "/releases",
			args: []arg{
				{name: "type", kind: kindString, description: "Only releases of this device type."},
				limitArg, cursorArg,
			},
		},
		{
			name:        "release_show",
			description: "Show a release: its device type, OS image digest and apps. Needs releases:read.",
			method:      http.MethodGet,
			path:        "/releases/:name",
			args:        []arg{nameArg("release")},
		},
		{
			name:        "fleet_list",
			description: "List fleets in the order of their names. Needs fleets:read.",
			method:      http.MethodGet,
			path:        "/fleets",
			args:        []arg{limitArg, cursorArg},
		},
		{
			name:        "fleet_show",
			description: "Show a fleet: its device type, selector, release, update mode and config values. Needs fleets:read.",
			method:      http.MethodGet,
			path:        "/fleets/:name",
			args:        []arg{nameArg("fleet")},
		},
		{
			name:        "device_list",
			description: "List devices in the order of their DIDs; the filters given must all match. Needs devices:read.",
			method:      http.MethodGet,
			path:        "/devices",
			args: []arg{
				{name: "fleet", kind: kindString, description: "Only the members of this fleet."},
				{name: "type", kind: kindString, description: "Only devices of this device type."},
				{name: "label", kind: kindStringList, description: "Only devices with every one of these labels, each k=v."},
				{name: "state", kind: kindString, description: "Only devices in this state."},
				limitArg, cursorArg,
			},
		},
		{
			name:        "device_show",
			description: "Show a device with its labels, override and desired state. Needs devices:read.",
			method:      http.MethodGet,
			path:        "/devices/:did",
			args:        []arg{didArg},
		},
		{
			name:        "enrollment_token_list",
			description: "List enrollment tokens, newest first, without their plaintexts. Needs enrollments:read.",
			method:      http.MethodGet,
			path:        "/enrollment-tokens",
			args:        []arg{limitArg, cursorArg},
		},
		{
			name:        "enrollment_list",
			description: "List enrollment requests, newest first. Needs enrollments:read.",
			method:      http.MethodGet,
			path:        "/enrollments",
			args: []arg{
				{name: "state", kind: kindString, description: "Only requests in this state: Pending, Approved or Rejected."},
				limitArg, cursorArg,
			},
		},
	}
}
