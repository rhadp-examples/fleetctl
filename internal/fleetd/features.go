package fleetd

import (
	"context"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/txsvc/fleetctl/internal/features"
)

// DefaultEntitlementPassInterval is how often the fleet service looks for
// entitlements that ended when Options.EntitlementPassInterval names no
// other: a feature leaves its device's desired state within that long of its
// entitlement's end.
const DefaultEntitlementPassInterval = 60 * time.Second

// entitlementPass ends the entitlements whose time has come when it starts
// and every interval after, until it is stopped: each pass works the desired
// state of the devices that held one out again, and the store tells whoever
// nudges them.
type entitlementPass struct {
	store    *features.Store
	interval time.Duration
	stop     chan struct{}
	done     chan struct{}
	start    sync.Once
	end      sync.Once
}

// newEntitlementPass returns a pass over store that repeats every interval,
// DefaultEntitlementPassInterval when it is 0.
func newEntitlementPass(store *features.Store, interval time.Duration) *entitlementPass {
	if interval <= 0 {
		interval = DefaultEntitlementPassInterval
	}
	return &entitlementPass{store: store, interval: interval, stop: make(chan struct{}), done: make(chan struct{})}
}

// run starts the passes in the background; only its first call does.
func (p *entitlementPass) run() {
	p.start.Do(func() {
		go func() {
			defer close(p.done)
			ticker := time.NewTicker(p.interval)
			defer ticker.Stop()
			for {
				p.pass()
				select {
				case <-p.stop:
					return
				case <-ticker.C:
				}
			}
		}()
	})
}

// halt stops the passes and waits until the one under way has ended. It
// returns at once when run was never called, and may be called more than
// once.
func (p *entitlementPass) halt() {
	p.end.Do(func() {
		close(p.stop)
		// A run after halt starts nothing.
		p.start.Do(func() { close(p.done) })
	})
	<-p.done
}

// pass ends the entitlements whose time has come once, and logs what it did.
func (p *entitlementPass) pass() {
	ended, err := p.store.EndEntitlements(context.Background())
	if err != nil {
		logrus.WithFields(logrus.Fields{"error": err.Error()}).Error("entitlements that ended not worked in")
		return
	}
	if ended > 0 {
		logrus.WithFields(logrus.Fields{"ended": ended}).Info("entitlements ended")
	}
}
