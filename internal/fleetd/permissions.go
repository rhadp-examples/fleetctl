package fleetd

import "github.com/txsvc/apikit"

// Permissions are the permissions of the fleet's resources that a personal
// access token may carry, besides apikit's own.
func Permissions() []apikit.Permission {
	return []apikit.Permission{
		{Resource: "device_types", Action: "read"},
		{Resource: "device_types", Action: "write"},
		{Resource: "fleets", Action: "read"},
		{Resource: "fleets", Action: "write"},
		{Resource: "releases", Action: "read"},
		{Resource: "releases", Action: "write"},
		{Resource: "devices", Action: "read"},
		{Resource: "devices", Action: "write"},
		{Resource: "enrollments", Action: "read"},
		{Resource: "enrollments", Action: "write"},
		{Resource: "audit", Action: "read"},
		{Resource: "approvals", Action: "read"},
		{Resource: "approvals", Action: "write"},
		{Resource: "approvals", Action: "force"},
		{Resource: "entitlements", Action: "read"},
		{Resource: "entitlements", Action: "write"},
	}
}
