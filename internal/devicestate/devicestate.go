// Package devicestate reads the states a device reports: of an app's or the
// OS image's update, of a feature, of the metrics collection, and of a
// change held back in safe mode. A device writes them lowercase, with a
// hyphen between words (awaiting-approval, rolled-back); a app agent of
// before then wrote them capitalized (AwaitingApproval, RolledBack), and a
// device keeps that agent until it runs an OS image with a later one.
package devicestate

import (
	"strings"
	"unicode"
)

// Normalize returns state as a device writes it now: a capitalized state of
// an earlier agent lowercase, with a hyphen before each word but the first,
// so RolledBack is rolled-back; a state that is lowercase already is
// returned as it is.
func Normalize(state string) string {
	if state == "" || !unicode.IsUpper(rune(state[0])) {
		return state
	}
	var b strings.Builder
	for i, r := range state {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('-')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}
