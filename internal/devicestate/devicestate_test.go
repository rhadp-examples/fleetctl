package devicestate_test

import (
	"testing"

	"github.com/rhadp/fleetctl/internal/devicestate"
)

func TestNormalizeWritesAnEarlierAgentsStatesAsADeviceWritesThemNow(t *testing.T) {
	for state, want := range map[string]string{
		"Staging":           "staging",
		"ReadyToActivate":   "ready-to-activate",
		"RolledBack":        "rolled-back",
		"AwaitingApproval":  "awaiting-approval",
		"NotEntitled":       "not-entitled",
		"Unknown":           "unknown",
		"rolled-back":       "rolled-back",
		"awaiting-approval": "awaiting-approval",
		"updated":           "updated",
		"":                  "",
	} {
		if got := devicestate.Normalize(state); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", state, got, want)
		}
	}
}
