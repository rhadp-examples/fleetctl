// Package devkit is what the devkit command does: it builds the device image
// from the manifest and the units under device/, with Podman and the image
// builder as the only tools, and starts devices from that image in QEMU on
// the machine it runs on.
package devkit

import (
	"fmt"
	"regexp"
)

// The exit codes of devkit.
const (
	// ExitFailure is the exit code of something that went wrong.
	ExitFailure = 1
	// ExitUsage is the exit code of a mistake in how devkit was called.
	ExitUsage = 2
)

// Error is a refusal or a failure of devkit: Type is what the one line on
// stderr, `devkit: <type>: <message>`, names it by, and Code the exit code.
type Error struct {
	Type    string
	Message string
	Code    int
}

func (e *Error) Error() string {
	return fmt.Sprintf("devkit: %s: %s", e.Type, e.Message)
}

// failure is an Error that exits with ExitFailure.
func failure(typ, format string, args ...any) *Error {
	return &Error{Type: typ, Message: fmt.Sprintf(format, args...), Code: ExitFailure}
}

// deviceTypePattern is the rule of the catalog's names, which a device type
// is one of. It is written out here so that devkit does not link the fleet
// service's packages.
var deviceTypePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// CheckDeviceType refuses a device type that is not a name of the catalog.
func CheckDeviceType(deviceType string) error {
	if !deviceTypePattern.MatchString(deviceType) {
		return &Error{
			Type: "invalid-device-type",
			Message: fmt.Sprintf(`%q is not 1 to 63 characters of a-z, 0-9, ".", "_" and "-", starting with a letter or a digit`,
				deviceType),
			Code: ExitUsage,
		}
	}
	return nil
}
