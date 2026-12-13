package fleetd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/txsvc/fleetctl/internal/features"
	"github.com/txsvc/fleetctl/internal/fleets"
	"github.com/txsvc/fleetctl/internal/uplink"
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

// featureRequest is the payload of a device's request for a feature.
type featureRequest struct {
	Feature *string `json:"feature"`
}

// featureGranted is the payload of the answer to a request for a feature the
// device may have, and featureRefused that of the refusal of any other.
var (
	featureGranted = []byte(`{"state":"granted"}`)
	featureRefused = []byte(`{"message":"not-entitled"}`)
)

// answerFeature answers the request m, a device asking for a feature whose
// signal turned on: {"state": "granted"} when the feature is one of the
// desired state the fleet service holds for the device the request came
// from, which it is when an operator added it or the device holds an
// entitlement for it, and else the status PERMISSION_DENIED with the message
// not-entitled, also for a feature no release lists. The device is the
// authority of the request's source, which is the DID the broker let it
// publish under. A request whose payload is not {"feature": <name>} is
// answered with the status INVALID_ARGUMENT and dropped, and a DID no device
// has with NOT_FOUND. It stores nothing: the device that was granted a
// feature asks for its desired state, which names it.
func (c *brokerClient) answerFeature(ctx context.Context, m uplink.Message) (string, error) {
	did := m.Source.Authority
	if m.Source != uplink.Device(did, uplink.ResourceResponse) {
		return reasonUnknownSource, fmt.Errorf("%s is not where a device asks from", m.Source)
	}
	var asked featureRequest
	decoder := json.NewDecoder(bytes.NewReader(m.Payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&asked); err != nil || asked.Feature == nil || decoder.More() {
		c.outbox.put(outgoing{message: m.Fail(uplink.StatusInvalidArgument)})
		return reasonNoFeature, errors.New(`the request is not {"feature": <name>}`)
	}
	granted, err := c.fleets.DesiredFeature(ctx, did, *asked.Feature)
	switch {
	case errors.Is(err, fleets.ErrUnknownDevice):
		c.outbox.put(outgoing{message: m.Fail(uplink.StatusNotFound)})
	case err != nil:
		c.outbox.put(outgoing{message: m.Fail(uplink.StatusInternal)})
		return reasonNotRead, err
	case granted:
		c.outbox.put(outgoing{message: m.Respond(featureGranted)})
	default:
		c.outbox.put(outgoing{message: m.Refuse(uplink.StatusPermissionDenied, featureRefused)})
	}
	return "", nil
}
