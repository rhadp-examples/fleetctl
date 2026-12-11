package mcpserver

import "net/http"

// The arguments of the actions that change a fleet or a device.
var (
	releaseNameArg = arg{name: "release", kind: kindNullableString, description: "The release of the fleet's members, one of the fleet's device type; null for none."}
	updateModeArg  = arg{name: "update_mode", kind: kindString, description: "How the fleet's members take an update: automatic or safe."}
	selectorArg    = arg{name: "selector", kind: kindStringMap, description: "The labels, key to value, a device of the fleet's type must all have to be a member; {} for every device of the type."}
	configArg      = arg{name: "config_values", kind: kindStringMap, description: "The fleet's config values, key to value, which the config files of its release's apps are rendered with; {} for none."}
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
	},
}

// writeActions are the actions that change something: create, set and
// delete of device types, releases and fleets; label, override set, override
// clear and delete of devices; create and revoke of enrollment tokens; and
// approve, deny and reopen of enrollment requests. The create actions take
// the object itself as their arguments, as the JSON file of fleetctl's create
// commands holds it.
func writeActions() []action {
	return []action{
		{
			name:        "device_type_create",
			description: "Create a device type: a kind of device with one OS image repository and one architecture. Needs device_types:write.",
			method:      http.MethodPost,
			path:        "/device-types",
			args: []arg{
				{name: "name", kind: kindString, required: true, description: "The device type's name: 1 to 63 characters of a-z, 0-9, '.', '_' and '-', starting with a letter or a digit."},
				{name: "os_image_repository", kind: kindString, required: true, description: "The repository of the device type's OS images, such as quay.io/ns/os."},
				{name: "architecture", kind: kindString, required: true, description: "The device type's architecture: aarch64 or x86_64."},
			},
		},
		{
			name:        "device_type_set",
			description: "Set or clear the default release of a device type, which its devices run when neither a fleet nor an override names one. Needs device_types:write.",
			method:      http.MethodPatch,
			path:        "/device-types/:name",
			args: []arg{
				nameArg("device type"),
				{name: "default_release", kind: kindNullableString, required: true, description: "A release of this device type, or null to clear the default."},
			},
		},
		{
			name:        "device_type_delete",
			description: "Delete a device type nothing refers to. Needs device_types:write.",
			method:      http.MethodDelete,
			path:        "/device-types/:name",
			args:        []arg{nameArg("device type")},
			confirms:    "device type",
		},
		{
			name:        "release_create",
			description: "Create a release: an OS image and apps, each image pinned by its digest, for one device type. A release never changes after it is created. Needs releases:write.",
			method:      http.MethodPost,
			path:        "/releases",
			args: []arg{
				{name: "name", kind: kindString, required: true, description: "The release's name: 1 to 63 characters of a-z, 0-9, '.', '_' and '-', starting with a letter or a digit."},
				{name: "device_type", kind: kindString, required: true, description: "The device type the release is for."},
				{name: "os_image_digest", kind: kindString, required: true, description: "The digest of the OS image: sha256: and 64 hexadecimal characters."},
				{name: "apps", kind: kindObjectList, required: true, items: appSchema, description: "The release's apps; [] for none."},
			},
		},
		{
			name:        "release_delete",
			description: "Delete a release nothing refers to. Needs releases:write.",
			method:      http.MethodDelete,
			path:        "/releases/:name",
			args:        []arg{nameArg("release")},
			confirms:    "release",
		},
		{
			name:        "fleet_create",
			description: "Create a fleet: the devices of one type whose labels match its selector, with the release, update mode and config values they share. Every member's desired state is worked out before the answer. Needs fleets:write.",
			method:      http.MethodPost,
			path:        "/fleets",
			args: []arg{
				{name: "name", kind: kindString, required: true, description: "The fleet's name: 1 to 63 characters of a-z, 0-9, '.', '_' and '-', starting with a letter or a digit."},
				{name: "device_type", kind: kindString, required: true, description: "The device type of the fleet's members."},
				selectorArg,
				releaseNameArg,
				{name: "update_mode", kind: kindString, description: "How the fleet's members take an update: automatic or safe; automatic when left out."},
				configArg,
			},
		},
		{
			name:        "fleet_set",
			description: "Change the release, update mode, selector or config values of a fleet; each argument given replaces that part alone, and at least one is needed. Every member's desired state is worked out before the answer, whose change is the change's number. Needs fleets:write.",
			method:      http.MethodPatch,
			path:        "/fleets/:name",
			args: []arg{
				nameArg("fleet"),
				releaseNameArg,
				selectorArg,
				updateModeArg,
				configArg,
			},
		},
		{
			name:        "fleet_delete",
			description: "Delete a fleet; its members are left in no fleet. Needs fleets:write.",
			method:      http.MethodDelete,
			path:        "/fleets/:name",
			args:        []arg{nameArg("fleet")},
			confirms:    "fleet",
		},
		{
			name:        "device_label",
			description: "Set or remove labels of a device; the labels not named stay. Needs devices:write.",
			method:      http.MethodPatch,
			path:        "/devices/:did/labels",
			args: []arg{
				didArg,
				{name: "labels", kind: kindNullableStringMap, required: true, body: true, description: "The label changes, key to value: a value sets the label, null removes it; at least one."},
			},
		},
		{
			name:        "device_override_set",
			description: "Replace the override of a device: the release and update mode it runs whatever its fleet says. A part left out or null is not set. Needs devices:write.",
			method:      http.MethodPut,
			path:        "/devices/:did/override",
			args: []arg{
				didArg,
				{name: "release", kind: kindNullableString, description: "The release the device runs, one of its device type; null or left out for none."},
				{name: "update_mode", kind: kindNullableString, description: "How the device takes an update: automatic or safe; null or left out for none."},
			},
		},
		{
			name:        "device_override_clear",
			description: "Clear the override of a device, so that its fleet's release and update mode apply again. Needs devices:write.",
			method:      http.MethodDelete,
			path:        "/devices/:did/override",
			args:        []arg{didArg},
		},
		{
			name:        "device_delete",
			description: "Delete a device; it must enroll again, with a new enrollment token, to come back. Needs devices:write.",
			method:      http.MethodDelete,
			path:        "/devices/:did",
			args:        []arg{didArg},
			confirms:    "device",
		},
		{
			name:        "enrollment_token_create",
			description: "Issue one-time enrollment tokens, each admitting one enrollment request; the answer holds their plaintexts, which no later answer shows. Needs enrollments:write.",
			method:      http.MethodPost,
			path:        "/enrollment-tokens",
			args: []arg{
				{name: "count", kind: kindInteger, description: "How many tokens to issue, 1 to 100; 1 when left out."},
				{name: "ttl", kind: kindString, description: "How long each token stays valid, as a duration such as 90m or 48h or as days such as 7d, from 1 minute to 7 days; 24h when left out."},
			},
		},
		{
			name:        "enrollment_token_revoke",
			description: "Revoke an unused enrollment token, so that it admits no request. Needs enrollments:write.",
			method:      http.MethodDelete,
			path:        "/enrollment-tokens/:id",
			args: []arg{
				{name: "id", kind: kindString, required: true, description: "The id of the enrollment token."},
			},
		},
		{
			name:        "enrollment_approve",
			description: "Approve a pending enrollment request: the device's certificate is signed and the device is added, with the labels given, in state Enrolled. Needs enrollments:write.",
			method:      http.MethodPost,
			path:        "/enrollments/:did/approve",
			args: []arg{
				didArg,
				{name: "labels", kind: kindStringMap, description: "The labels the device gets, key to value."},
			},
		},
		{
			name:        "enrollment_deny",
			description: "Reject a pending enrollment request with a reason; it stays rejected until it is reopened. Needs enrollments:write.",
			method:      http.MethodPost,
			path:        "/enrollments/:did/deny",
			args: []arg{
				didArg,
				{name: "reason", kind: kindString, required: true, description: "Why the request is rejected, 1 to 500 characters."},
			},
		},
		{
			name:        "enrollment_reopen",
			description: "Make a rejected enrollment request pending again, with no new token. Needs enrollments:write.",
			method:      http.MethodPost,
			path:        "/enrollments/:did/reopen",
			args:        []arg{didArg},
		},
	}
}
