package fleetd

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/txsvc/fleetctl/internal/enrollment"
	"github.com/txsvc/fleetctl/internal/fleets"
	"github.com/txsvc/fleetctl/internal/pki"
	"github.com/txsvc/fleetctl/internal/uplink"
)

// CAOverlapEnv names the environment variable that holds how long an overlap
// lasts, as a duration such as 720h, when Options.CAOverlap names none.
const CAOverlapEnv = "FLEETD_CA_OVERLAP"

// DefaultCAOverlap is how long an overlap lasts when neither
// Options.CAOverlap nor FLEETD_CA_OVERLAP names another length: for 30 days
// after the CA was replaced, certificates under the old and the new CA both
// count.
const DefaultCAOverlap = enrollment.DefaultCAOverlap

// DefaultCAPollInterval is how often the fleet service reads the file of the
// CA certificates when Options.CAPollInterval names no other: an overlap
// starts within that long of the file holding a new CA.
const DefaultCAPollInterval = 60 * time.Second

// renewToldAgain is how long the fleet service waits, by its clock, before
// it tells a device to renew again that it told already and that reports
// again under the old CA: a told device that renews takes seconds, and one
// whose notification was lost is told with a later inventory.
const renewToldAgain = 60 * time.Second

// caReadTimeout bounds one look at the CA file with what follows from it.
const caReadTimeout = 30 * time.Second

// The events of the CA and its replacement in the fleet service's log, each
// the "event" of its line.
const (
	// eventCARecorded: the first start on a database recorded the CA of the
	// file, "ca".
	eventCARecorded = "ca-recorded"
	// eventCAOverlapStarted: the file holds another CA, and an overlap runs
	// from "old_ca" to "new_ca" until "ends_at".
	eventCAOverlapStarted = "ca-overlap-started"
	// eventCAReplacedDuringOverlap: the file holds yet another CA, "ca",
	// while an overlap runs, which stays as it is.
	eventCAReplacedDuringOverlap = "ca-replaced-during-overlap"
	// eventCANotRead: the CA file, or the recorded CA, could not be read.
	eventCANotRead = "ca-not-read"
)

// renewPayload is the payload of the notification that tells a device to
// renew its certificate.
var renewPayload = []byte(`{"renew":true}`)

// overlapLengthOf reads the length of an overlap from opts and the environment: 0
// when neither names one, which is DefaultCAOverlap. A FLEETD_CA_OVERLAP
// that is no duration above 0 is an error naming it.
func overlapLengthOf(opts Options) (time.Duration, error) {
	if opts.CAOverlap > 0 {
		return opts.CAOverlap, nil
	}
	raw := os.Getenv(CAOverlapEnv)
	if raw == "" {
		return 0, nil
	}
	length, err := time.ParseDuration(raw)
	if err != nil || length <= 0 {
		return 0, fmt.Errorf("%s: %q is not a duration above 0, such as 720h", CAOverlapEnv, raw)
	}
	return length, nil
}

// overlapPass watches the CA of the fleet service's file when it starts and
// every interval after, until it is stopped: it records the CA, starts an
// overlap when the CA was replaced (enrollment.Store.WatchCA), has the
// broker told whenever the CAs the fleet service trusts are others than
// before, and tells the devices under the old CA to renew, at the overlap's
// start and when their inventories arrive.
type overlapPass struct {
	enrollment *enrollment.Store
	fleets     *fleets.Store
	// broker is the connection the devices are told over and the broker is
	// told the CAs with; nil without one.
	broker *brokerClient
	// now is the clock a device is told again by.
	now func() time.Time
	// length is how long an overlap that starts lasts.
	length   time.Duration
	interval time.Duration
	stop     chan struct{}
	done     chan struct{}
	start    sync.Once
	end      sync.Once

	mu sync.Mutex
	// old is the fingerprint of the old CA of the overlap that runs, as the
	// last pass found it; "" without one.
	old string
	// trusted names the CAs the fleet service trusted at the last pass, and
	// looked says that a pass has found them.
	trusted string
	looked  bool
	// told is when each device was last told to renew during this overlap.
	told map[string]time.Time
}

// newOverlapPass returns a pass that repeats every interval,
// DefaultCAPollInterval when it is 0, and starts overlaps of length,
// DefaultCAOverlap when it is 0. now is the fleet service's clock, time.Now
// when nil, and broker its connection to the broker, nil without one.
func newOverlapPass(enroll *enrollment.Store, fl *fleets.Store, broker *brokerClient, now func() time.Time, length, interval time.Duration) *overlapPass {
	if now == nil {
		now = time.Now
	}
	if interval <= 0 {
		interval = DefaultCAPollInterval
	}
	return &overlapPass{
		enrollment: enroll, fleets: fl, broker: broker, now: now, length: length, interval: interval,
		stop: make(chan struct{}), done: make(chan struct{}), told: map[string]time.Time{},
	}
}

// run makes the first pass and starts the later ones in the background; only
// its first call does. The first pass is over when it returns: a fleet
// service that serves has recorded the CA it started under, so that a CA
// replaced a moment later is seen as replaced.
func (p *overlapPass) run() {
	p.start.Do(func() {
		p.pass()
		go func() {
			defer close(p.done)
			ticker := time.NewTicker(p.interval)
			defer ticker.Stop()
			for {
				select {
				case <-p.stop:
					return
				case <-ticker.C:
				}
				p.pass()
			}
		}()
	})
}

// halt stops the passes and waits until the one under way has ended. It
// returns at once when run was never called, and may be called more than
// once.
func (p *overlapPass) halt() {
	p.end.Do(func() {
		close(p.stop)
		// A run after halt starts nothing.
		p.start.Do(func() { close(p.done) })
	})
	<-p.done
}

// log is a line of the fleet service's log about its CA, with event as its
// "event", and the broker it is connected to when there is one.
func (p *overlapPass) log(event string) *logrus.Entry {
	if p.broker != nil {
		return p.broker.log(event)
	}
	return logrus.WithField("event", event)
}

// pass looks at the CA file once. A fleet service without a CA file has
// nothing to watch, and says nothing; a file that cannot be read is logged,
// and what is recorded stays.
func (p *overlapPass) pass() {
	ctx, cancel := context.WithTimeout(context.Background(), caReadTimeout)
	defer cancel()

	change, ca, err := p.enrollment.WatchCA(ctx, p.length)
	if errors.Is(err, enrollment.ErrNoCAFile) {
		return
	}
	if err != nil {
		p.log(eventCANotRead).WithField("error", err.Error()).Warn("the CA of the fleet service was not read")
	}
	overlap, err := p.enrollment.Overlap(ctx)
	if err != nil {
		p.log(eventCANotRead).WithField("error", err.Error()).Warn("the overlap of the CAs was not read")
		return
	}
	old := ""
	if overlap != nil {
		old = pki.Fingerprint(overlap.OldCA)
	}
	p.mu.Lock()
	if p.old != old {
		// Another overlap, or none: nobody was told for it yet.
		p.old, p.told = old, map[string]time.Time{}
	}
	p.mu.Unlock()

	switch change {
	case enrollment.CARecorded:
		p.log(eventCARecorded).WithField("ca", pki.Fingerprint(ca)).Info("recorded the CA device certificates are issued under")
	case enrollment.CAOverlapStarted:
		p.log(eventCAOverlapStarted).WithFields(logrus.Fields{
			"old_ca": old, "new_ca": pki.Fingerprint(ca), "ends_at": overlap.EndsAt.Format(time.RFC3339),
		}).Info("the CA was replaced: certificates under the old and the new CA both count until the overlap ends")
	case enrollment.CAReplacedDuringOverlap:
		p.log(eventCAReplacedDuringOverlap).WithField("ca", pki.Fingerprint(ca)).
			Warn("the CA was replaced again during an overlap, whose old CA and end stay")
	}

	p.publishTrusted()
	if change == enrollment.CAOverlapStarted {
		p.tellOnline(ctx, old)
	}
}

// publishTrusted has the broker told the CAs the fleet service trusts when
// they are others than at the pass before: the list of the devices carries
// them. The first pass only notes them, since every connection publishes the
// list.
func (p *overlapPass) publishTrusted() {
	if p.broker == nil {
		return
	}
	cas, err := p.enrollment.TrustedCAs()
	if err != nil {
		return
	}
	trusted := fingerprints(cas)
	p.mu.Lock()
	changed := p.looked && p.trusted != trusted
	p.trusted, p.looked = trusted, true
	p.mu.Unlock()
	if changed {
		p.broker.devicesChanged()
	}
}

// fingerprints names the certificates cas, in their order.
func fingerprints(cas []*x509.Certificate) string {
	names := make([]string, 0, len(cas))
	for _, ca := range cas {
		names = append(names, pki.Fingerprint(ca))
	}
	return strings.Join(names, " ")
}

// tellOnline tells every device to renew that is Online and whose recorded
// certificate is under the old CA, with the fingerprint old: the fleet
// service sees no connections, and a device that reported within the last
// three minutes is as good as connected. Every other device is told when its
// inventory arrives (reported).
func (p *overlapPass) tellOnline(ctx context.Context, old string) {
	dids, err := p.fleets.OnlineDIDsUnderCA(ctx, old)
	if err != nil {
		p.log(eventCANotRead).WithField("error", err.Error()).Warn("the devices under the old CA were not told to renew")
		return
	}
	for _, did := range dids {
		p.tell(did)
	}
}

// reported tells the device did, whose inventory just arrived, to renew when
// an overlap runs and the device's recorded certificate is under its old CA,
// unless it was told within the last renewToldAgain: an inventory is the
// sign of a connection the fleet service has, and a device sends one
// whenever it connects. A device under any other CA is told nothing.
func (p *overlapPass) reported(ctx context.Context, did string) {
	p.mu.Lock()
	old := p.old
	p.mu.Unlock()
	if old == "" {
		return
	}
	cert, err := p.fleets.DeviceCertificate(ctx, did)
	if err != nil {
		return
	}
	if cert == nil || cert.CA != old {
		p.mu.Lock()
		delete(p.told, did)
		p.mu.Unlock()
		return
	}
	p.tell(did)
}

// tell sends the device did the word to renew, unless it was sent it within
// the last renewToldAgain or the fleet service does not reach the devices
// now.
func (p *overlapPass) tell(did string) {
	if p.broker == nil {
		return
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if last, ok := p.told[did]; ok && now.Sub(last) < renewToldAgain {
		return
	}
	if p.broker.tellToRenew(did) {
		p.told[did] = now
	}
}

// tellToRenew sends the device did the notification that it is to renew its
// certificate: from //fleet/1/1/8002 to the device, with the payload
// {"renew": true}. It returns at once, and false when nothing was sent
// because the fleet service does not reach the devices now. Whatever keeps
// the nudges of desired-state changes back does not keep it back.
func (c *brokerClient) tellToRenew(did string) bool {
	if !c.reachesDevices() {
		return false
	}
	c.outbox.put(outgoing{message: uplink.NewNotification(
		uplink.Fleet(uplink.ResourceRenew), uplink.Device(did, uplink.ResourceResponse), renewPayload)})
	return true
}
