package mcpserver

import (
	"net/http"
	"slices"
)

// The arguments of the actions that change a fleet or a device.
var (
	releaseNameArg = Arg{Name: "release", Kind: KindNullableString, Description: "The release of the fleet's members, one of the fleet's device type; null for none."}
	updateModeArg  = Arg{Name: "update_mode", Kind: KindString, Description: "How the fleet's members take an update: automatic or safe."}
	selectorArg    = Arg{Name: "selector", Kind: KindStringMap, Description: "The labels, key to value, a device of the fleet's type must all have to be a member; {} for every device of the type."}
	configArg      = Arg{Name: "config_values", Kind: KindStringMap, Description: "The fleet's config values, key to value, which the config files of its release's apps are rendered with; {} for none."}
)

// appSchema is the JSON schema of one app of a release, as release_create
// takes it.
var appSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"name", "class", "activation"},
	"properties": map[string]any{
		"name": map[string]any{"type": "string", "description": "The app's name, unique in the release."},
		"class": map[string]any{
			"type":        "string",
			"enum":        []string{"platform-bound", "independent", "feature-on-demand"},
			"description": "How the app ships: platform-bound in the OS image, or independent or feature-on-demand as an image of its own.",
		},
		"image": map[string]any{
			"type":        "string",
			"description": "The app's image by digest, ending in @sha256: and 64 hexadecimal characters; required for independent and feature-on-demand apps, refused for platform-bound ones.",
		},
		"config_files": map[string]any{
			"type":        "array",
			"description": "The app's config files.",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"path"},
				"properties": map[string]any{
					"path":    map[string]any{"type": "string", "description": "Where the file goes on the device."},
					"content": map[string]any{"type": "string", "description": "The file's content, a template of the fleet's config values and the device's labels; empty when left out."},
				},
			},
		},
		"activation": map[string]any{
			"type":        "string",
			"enum":        []string{"restart", "reload", "none"},
			"description": "What the device does to the app when its config changes.",
		},
		"min_os_version": map[string]any{"type": "string", "description": "The oldest OS version the app runs on."},
		"signal": map[string]any{
			"type":        "string",
			"description": "The in-device signal that starts and stops a feature-on-demand app, one <name>=<value>: the name a lower-case letter and up to 63 more of a-z, 0-9 and '-', the value 1 to 256 characters. Refused for an app of another class; a feature without one is started when it is installed.",
		},
	},
}

// The arguments of an update on demand, of a device or of a fleet's members.
var (
	nudgeTTLArg = Arg{Name: "ttl_seconds", Kind: KindInteger, Minimum: int64Ptr(1), Maximum: int64Ptr(86400),
		Description: "How many seconds each nudge lives, 1 to 86400; 300 when left out."}
	nudgeWaitArg = Arg{Name: "wait_seconds", Kind: KindInteger, Minimum: int64Ptr(1), Maximum: int64Ptr(300),
		Description: "The longest the fleet service waits for the devices to acknowledge, in seconds, 1 to 300; 10 when left out. A device that has not answered a nudge that still lives by then is returned as Sent."}
)

// int64Ptr returns a pointer to n, for an argument's bounds.
func int64Ptr(n int64) *int64 { return &n }

// updateDescription is what the tool of an update on demand of whom says.
func updateDescription(whom, permission string) string {
	return "Nudge " + whom + " to reconcile now: to fetch the desired state and take it in. Returns nudges, " +
		"each with a device's did and what became of its nudge: Acknowledged when the device answered within the " +
		"nudge's time-to-live, Expired when the time-to-live ended without an answer or the fleet service is not " +
		"connected to the broker, Sent when wait_seconds ended first. The devices' desired state stays as it is. With " +
		"force true, every device nudged activates the changes of its desired state that it holds back in safe mode, or " +
		"would hold back, without the operator's and without its own approval, and each forced change is recorded in the " +
		"audit log; a change an operator denied stays denied. Needs " + permission + ", and approvals:force with force true."
}

// forceArg is the argument force of an update on demand.
var forceArg = Arg{Name: "force", Kind: KindBoolean,
	Description: "true to activate the changes held back in safe mode without either approval; needs approvals:force, and the call is refused whole without it. false or left out for an update that forces nothing."}

// writeActions are the actions that change something: create, set, update
// and delete of device types, releases and fleets; label, override set,
// override clear, update and delete of devices; create and revoke of
// enrollment tokens;
// approve, deny and reopen of enrollment requests; and approve and deny of
// the changes devices hold back. The create actions take
// the object itself as their arguments, as the JSON file of fleetctl's create
// commands holds it.
func writeActions() []Action {
	return slices.Concat(deviceTypeWriteActions(), releaseWriteActions(), fleetWriteActions(),
		deviceWriteActions(), enrollmentWriteActions(), approvalWriteActions())
}

// deviceTypeWriteActions create, set the default release of and delete
// device types.
func deviceTypeWriteActions() []Action {
	return []Action{
		{
			Name:        "device_type_create",
			Description: "Create a device type: a kind of device with one OS image repository and one architecture. Needs device_types:write.",
			Method:      http.MethodPost,
			Path:        "/device-types",
			Args: []Arg{
				{Name: "name", Kind: KindString, Required: true, Description: "The device type's name: 1 to 63 characters of a-z, 0-9, '.', '_' and '-', starting with a letter or a digit."},
				{Name: "os_image_repository", Kind: KindString, Required: true, Description: "The repository of the device type's OS images, such as quay.io/ns/os."},
				{Name: "architecture", Kind: KindString, Required: true, Description: "The device type's architecture: aarch64 or x86_64."},
			},
		},
		{
			Name:        "device_type_set",
			Description: "Set or clear the default release of a device type, which its devices run when neither a fleet nor an override names one. Needs device_types:write.",
			Method:      http.MethodPatch,
			Path:        "/device-types/:name",
			Args: []Arg{
				nameArg("device type"),
				{Name: "default_release", Kind: KindNullableString, Required: true, Description: "A release of this device type, or null to clear the default."},
			},
		},
		{
			Name:        "device_type_delete",
			Description: "Delete a device type nothing refers to. Needs device_types:write.",
			Method:      http.MethodDelete,
			Path:        "/device-types/:name",
			Args:        []Arg{nameArg("device type")},
			Confirms:    "device type",
		},
	}
}

// releaseWriteActions create and delete releases.
func releaseWriteActions() []Action {
	return []Action{
		{
			Name:        "release_create",
			Description: "Create a release: an OS image and apps, each image pinned by its digest, for one device type. A release never changes after it is created. Needs releases:write.",
			Method:      http.MethodPost,
			Path:        "/releases",
			Args: []Arg{
				{Name: "name", Kind: KindString, Required: true, Description: "The release's name: 1 to 63 characters of a-z, 0-9, '.', '_' and '-', starting with a letter or a digit."},
				{Name: "device_type", Kind: KindString, Required: true, Description: "The device type the release is for."},
				{Name: "os_image_digest", Kind: KindString, Required: true, Description: "The digest of the OS image: sha256: and 64 hexadecimal characters."},
				{Name: "apps", Kind: KindObjectList, Required: true, Items: appSchema, Description: "The release's apps; [] for none."},
			},
		},
		{
			Name:        "release_delete",
			Description: "Delete a release nothing refers to. Needs releases:write.",
			Method:      http.MethodDelete,
			Path:        "/releases/:name",
			Args:        []Arg{nameArg("release")},
			Confirms:    "release",
		},
	}
}

// fleetWriteActions create, change, update on demand and delete fleets.
func fleetWriteActions() []Action {
	return []Action{
		{
			Name:        "fleet_create",
			Description: "Create a fleet: the devices of one type whose labels match its selector, with the release, update mode and config values they share. Every member's desired state is worked out before the answer. Needs fleets:write.",
			Method:      http.MethodPost,
			Path:        "/fleets",
			Args: []Arg{
				{Name: "name", Kind: KindString, Required: true, Description: "The fleet's name: 1 to 63 characters of a-z, 0-9, '.', '_' and '-', starting with a letter or a digit."},
				{Name: "device_type", Kind: KindString, Required: true, Description: "The device type of the fleet's members."},
				selectorArg,
				releaseNameArg,
				{Name: "update_mode", Kind: KindString, Description: "How the fleet's members take an update: automatic or safe; automatic when left out."},
				configArg,
			},
		},
		{
			Name:        "fleet_set",
			Description: "Change the release, update mode, selector or config values of a fleet; each argument given replaces that part alone, and at least one is needed. Every member's desired state is worked out before the answer, whose change is the change's number. With wait_seconds and a release other than the fleet's, the tool waits until every member's desired state has taken the change in and the member rests (see wait_seconds), and returns {fleet, devices}, or the timeout error with the devices reached so far; otherwise it returns the fleet. Needs fleets:write, and fleets:read and devices:read to wait.",
			Method:      http.MethodPatch,
			Path:        "/fleets/:name",
			Args: []Arg{
				nameArg("fleet"),
				releaseNameArg,
				selectorArg,
				updateModeArg,
				configArg,
			},
			waitsForRelease: true,
		},
		{
			Name:        "fleet_update",
			Description: updateDescription("every member of a fleet", "fleets:write"),
			Method:      http.MethodPost,
			Path:        "/fleets/:name/update",
			Args:        []Arg{nameArg("fleet"), forceArg, nudgeTTLArg, nudgeWaitArg},
			sendsNow:    true,
		},
		{
			Name:        "fleet_delete",
			Description: "Delete a fleet; its members are left in no fleet. Needs fleets:write.",
			Method:      http.MethodDelete,
			Path:        "/fleets/:name",
			Args:        []Arg{nameArg("fleet")},
			Confirms:    "fleet",
		},
	}
}

// deviceWriteActions label devices, set and clear their overrides, update
// them on demand, and delete them.
func deviceWriteActions() []Action {
	return []Action{
		{
			Name:        "device_label",
			Description: "Set or remove labels of a device; the labels not named stay. Needs devices:write.",
			Method:      http.MethodPatch,
			Path:        "/devices/:did/labels",
			Args: []Arg{
				didArg,
				{Name: "labels", Kind: KindNullableStringMap, Required: true, Body: true, Description: "The label changes, key to value: a value sets the label, null removes it; at least one."},
			},
		},
		{
			Name:        "device_override_set",
			Description: "Replace the override of a device: the release and update mode it runs whatever its fleet says. A part left out or null is not set. Needs devices:write.",
			Method:      http.MethodPut,
			Path:        "/devices/:did/override",
			Args: []Arg{
				didArg,
				{Name: "release", Kind: KindNullableString, Description: "The release the device runs, one of its device type; null or left out for none."},
				{Name: "update_mode", Kind: KindNullableString, Description: "How the device takes an update: automatic or safe; null or left out for none."},
			},
		},
		{
			Name:        "device_override_clear",
			Description: "Clear the override of a device, so that its fleet's release and update mode apply again. Needs devices:write.",
			Method:      http.MethodDelete,
			Path:        "/devices/:did/override",
			Args:        []Arg{didArg},
		},
		{
			Name:        "device_update",
			Description: updateDescription("a device", "devices:write"),
			Method:      http.MethodPost,
			Path:        "/devices/:did/update",
			Args:        []Arg{didArg, forceArg, nudgeTTLArg, nudgeWaitArg},
			sendsNow:    true,
		},
		{
			Name:        "device_delete",
			Description: "Delete a device; it must enroll again, with a new enrollment token, to come back. Needs devices:write.",
			Method:      http.MethodDelete,
			Path:        "/devices/:did",
			Args:        []Arg{didArg},
			Confirms:    "device",
		},
	}
}

// enrollmentWriteActions issue and revoke enrollment tokens, and approve,
// deny and reopen enrollment requests.
func enrollmentWriteActions() []Action {
	return []Action{
		{
			Name:        "enrollment_token_create",
			Description: "Issue one-time enrollment tokens, each admitting one enrollment request; the answer holds their plaintexts, which no later answer shows. Needs enrollments:write.",
			Method:      http.MethodPost,
			Path:        "/enrollment-tokens",
			Args: []Arg{
				{Name: "count", Kind: KindInteger, Description: "How many tokens to issue, 1 to 100; 1 when left out."},
				{Name: "ttl", Kind: KindString, Description: "How long each token stays valid, as a duration such as 90m or 48h or as days such as 7d, from 1 minute to 7 days; 24h when left out."},
			},
		},
		{
			Name:        "enrollment_token_revoke",
			Description: "Revoke an unused enrollment token, so that it admits no request. Needs enrollments:write.",
			Method:      http.MethodDelete,
			Path:        "/enrollment-tokens/:id",
			Args: []Arg{
				{Name: "id", Kind: KindString, Required: true, Description: "The id of the enrollment token."},
			},
		},
		{
			Name:        "enrollment_approve",
			Description: "Approve a pending enrollment request: the device's certificate is signed and the device is added, with the labels given, in state Enrolled. Needs enrollments:write.",
			Method:      http.MethodPost,
			Path:        "/enrollments/:did/approve",
			Args: []Arg{
				didArg,
				{Name: "labels", Kind: KindStringMap, Description: "The labels the device gets, key to value."},
			},
		},
		{
			Name:        "enrollment_deny",
			Description: "Reject a pending enrollment request with a reason; it stays rejected until it is reopened. Needs enrollments:write.",
			Method:      http.MethodPost,
			Path:        "/enrollments/:did/deny",
			Args: []Arg{
				didArg,
				{Name: "reason", Kind: KindString, Required: true, Description: "Why the request is rejected, 1 to 500 characters."},
			},
		},
		{
			Name:        "enrollment_reopen",
			Description: "Make a rejected enrollment request pending again, with no new token. Needs enrollments:write.",
			Method:      http.MethodPost,
			Path:        "/enrollments/:did/reopen",
			Args:        []Arg{didArg},
		},
	}
}

// approvalWriteActions approve and deny the changes devices hold back.
func approvalWriteActions() []Action {
	return []Action{
		{
			Name: "approval_approve",
			Description: "Approve a change a device in safe mode holds back: the operator's approval is stored with who gave it " +
				"and when, and the device is nudged; it activates the change once the device approves too (its signal " +
				"safe-to-update is true). The approval holds until the device's report no longer lists the change. Returns " +
				"the change as approval_list lists it. Needs approvals:write.",
			Method: http.MethodPost,
			Path:   "/approvals/:did/:change/approve",
			Args:   []Arg{didArg, changeArg},
		},
		{
			Name: "approval_deny",
			Description: "Deny a change a device in safe mode holds back: the denial is stored with who gave it and when, and " +
				"the device is nudged; the change stays staged in Denied until it is approved or leaves the desired state, " +
				"and an update with force does not activate it. Returns the change as approval_list lists it. Needs " +
				"approvals:write.",
			Method: http.MethodPost,
			Path:   "/approvals/:did/:change/deny",
			Args:   []Arg{didArg, changeArg},
		},
	}
}
