package fleetd

import (
	"testing"
	"time"
)

func TestWaitsBetweenAttemptsToConnectDoubleFromOneSecondUpToTheCap(t *testing.T) {
	backoff := brokerBackoff(DefaultBrokerRetryCap)
	want := []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 60 * time.Second, 60 * time.Second}
	for attempt, w := range want {
		if got := backoff(attempt); got != w {
			t.Errorf("the wait before attempt %d is %s, want %s", attempt, got, w)
		}
	}
	// However many attempts failed, the wait stays at the cap.
	for _, attempt := range []int{64, 1000, 1 << 40} {
		if got := backoff(attempt); got != DefaultBrokerRetryCap {
			t.Errorf("the wait before attempt %d is %s, want the cap %s", attempt, got, DefaultBrokerRetryCap)
		}
	}
	if got := brokerBackoff(2 * time.Second)(5); got != 2*time.Second {
		t.Errorf("the wait with a cap of 2s is %s, want 2s", got)
	}
}
