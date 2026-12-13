package fleetd

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/txsvc/fleetctl/internal/enrollment"
	"github.com/txsvc/fleetctl/internal/fleets"
	"github.com/txsvc/fleetctl/internal/uplink"
)

// How a device renews its certificate: it asks the fleet service's method
// uplink.MethodRenewal with a signing request for a new key, over the
// connection the broker admitted its DID on, and is answered a new
// certificate for that key and every CA certificate the fleet service
// trusts. No operator has a part in it: what stands between a stranger and a
// certificate is that the signing request names the DID the request came
// from, and the broker lets a device publish under its own DID alone.

// DefaultRenewalSignTimeout is how long the renewal of a device's
// certificate waits for the signer when Options.RenewalSignTimeout names no
// other.
const DefaultRenewalSignTimeout = 60 * time.Second

// The events of a renewal in the fleet service's log, each the "event" of
// its line.
const (
	// eventRenewalIssued: a device was issued a new certificate.
	eventRenewalIssued = "renewal-issued"
	// eventRenewalRefused: a renewal request was refused for what it asks,
	// and the signer was not asked. The line names the DID the request came
	// from as did and the DID its signing request names as asked_for, ""
	// when no signing request could be read.
	eventRenewalRefused = "renewal-refused"
	// eventRenewalNotIssued: a renewal request that was in order was not
	// answered with a certificate. With the reason request-expired it was
	// not answered at all.
	eventRenewalNotIssued = "renewal-not-issued"
)

// auditRenewal is the action of the audit entry of a renewal, which is on
// the device and by it.
const auditRenewal = "device.certificate.renew"

// The reasons a renewal request is refused for, each the "reason" of its
// line in the log.
const (
	// reasonNoCSR: the request's payload is not {"csr": <text>}, or the text
	// is not one PEM signing request whose signature verifies.
	reasonNoCSR = "no-csr"
	// reasonWrongDevice: the signing request names another DID than the one
	// the request came from.
	reasonWrongDevice = "wrong-device"
	// reasonRenewalInFlight: the signer is being asked for a certificate of
	// the same device already.
	reasonRenewalInFlight = "renewal-in-flight"
	// reasonRequestExpired: the request's time to live passed before the
	// signer had issued. It is the reason of a line renewal-not-issued.
	reasonRequestExpired = "request-expired"
)

// The payloads of the refusals of a renewal request, beside their status.
var (
	renewalWrongDevice       = []byte(`{"message":"wrong-device"}`)
	renewalSignerUnavailable = []byte(`{"message":"signer-unavailable"}`)
	renewalInFlight          = []byte(`{"message":"renewal-in-flight"}`)
)

// renewalRequest is the payload of a device's request for a new certificate.
type renewalRequest struct {
	CSR *string `json:"csr"`
}

// renewalAnswer is the payload of the answer to a renewal request: the new
// certificate and every CA certificate the fleet service trusts, each PEM.
type renewalAnswer struct {
	Certificate    string `json:"certificate"`
	CACertificates string `json:"ca_certificates"`
}

// renewals are the renewals whose certificates the signer is being asked
// for, at most one for each device: the signer may take as long as a minute,
// so each waits for it beside the connection's reader, which goes on with
// the next message.
type renewals struct {
	mu sync.Mutex
	// open says that renewals may begin; ctx ends when they no longer may.
	open   bool
	ctx    context.Context
	cancel context.CancelFunc
	// asking holds the DID of each device the signer is being asked for.
	asking map[string]bool
	// under counts the renewals under way.
	under sync.WaitGroup
}

func newRenewals() *renewals { return &renewals{asking: map[string]bool{}} }

// start lets renewals begin.
func (r *renewals) start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.open {
		return
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.open = true
}

// begin notes that the signer is about to be asked for the device did, and
// returns the context the renewal runs under, which ends when the fleet
// service stops. It returns false, and notes nothing, while the signer is
// being asked for that device already, and once renewals may no longer
// begin. Whoever was told true calls end.
func (r *renewals) begin(did string) (context.Context, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.open || r.asking[did] {
		return nil, false
	}
	r.asking[did] = true
	r.under.Add(1)
	return r.ctx, true
}

// end notes that the renewal of the device did is over.
func (r *renewals) end(did string) {
	r.mu.Lock()
	delete(r.asking, did)
	r.mu.Unlock()
	r.under.Done()
}

// stop keeps renewals from beginning, ends the wait of those under way, and
// returns once each of them is over.
func (r *renewals) stop() {
	r.mu.Lock()
	if r.open {
		r.open = false
		r.cancel()
	}
	r.mu.Unlock()
	r.under.Wait()
}

// answerRenewal answers the request m, a device asking for a new
// certificate with {"csr": <PEM signing request>} for a new key. The device
// is the authority of the request's source, which is the DID the broker let
// it publish under, and the signing request must name that DID as its
// common name.
//
// A payload that is not exactly that object with one PEM signing request for
// an ECDSA P-256 key whose signature verifies is answered with the status
// INVALID_ARGUMENT, and a signing request that names another DID with
// PERMISSION_DENIED and the message wrong-device. Each is logged as
// renewal-refused with the DID the request came from and the DID asked for;
// the signer is not asked and nothing is recorded.
//
// A request that is in order is handed to renew, which answers it when the
// signer has, if the request still lives then: this returns at once, so that
// the messages of the other devices are not kept waiting. A request lives
// its time to live from when the fleet service read it: the device's clock
// is not asked. While the signer is being asked for the
// device already, a second request is answered UNAVAILABLE with the message
// renewal-in-flight and dropped.
func (c *brokerClient) answerRenewal(_ context.Context, m uplink.Message) (string, error) {
	read := time.Now()
	did := m.Source.Authority
	if m.Source != uplink.Device(did, uplink.ResourceResponse) {
		return reasonUnknownSource, fmt.Errorf("%s is not where a device asks from", m.Source)
	}
	var asked renewalRequest
	decoder := json.NewDecoder(bytes.NewReader(m.Payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&asked); err != nil || asked.CSR == nil || decoder.More() {
		c.refuseRenewal(m, did, "", reasonNoCSR, errors.New(`the request is not {"csr": <PEM certificate signing request>}`))
		return "", nil
	}
	csr, err := enrollment.ReadRenewalCSR(*asked.CSR)
	if err != nil {
		askedFor := ""
		if csr != nil {
			askedFor = csr.Subject.CommonName
		}
		c.refuseRenewal(m, did, askedFor, reasonNoCSR, err)
		return "", nil
	}
	if csr.Subject.CommonName != did {
		c.refuseRenewal(m, did, csr.Subject.CommonName, reasonWrongDevice,
			fmt.Errorf("the signing request is for %q, not for the DID the request came from", csr.Subject.CommonName))
		return "", nil
	}
	ctx, begun := c.renewals.begin(did)
	if !begun {
		c.outbox.put(outgoing{message: m.Refuse(uplink.StatusUnavailable, renewalInFlight)})
		return reasonRenewalInFlight, fmt.Errorf("the signer is being asked for a certificate of %s already, or the fleet service is stopping", did)
	}
	go c.renew(ctx, m, did, csr, read)
	return "", nil
}

// refuseRenewal answers the renewal request m of the device did that it is
// refused for reason, and logs the refusal with the DID that was asked for
// and what is wrong with the request: PERMISSION_DENIED with the message
// wrong-device for a signing request of another DID, and INVALID_ARGUMENT
// for a request that cannot be read.
func (c *brokerClient) refuseRenewal(m uplink.Message, did, askedFor, reason string, err error) {
	c.log(eventRenewalRefused).WithField("did", did).WithField("asked_for", askedFor).
		WithField("reason", reason).WithField("error", err.Error()).
		Warn("refused a renewal request")
	if reason == reasonWrongDevice {
		c.outbox.put(outgoing{message: m.Refuse(uplink.StatusPermissionDenied, renewalWrongDevice)})
		return
	}
	c.outbox.put(outgoing{message: m.Fail(uplink.StatusInvalidArgument)})
}

// renew issues the device did the certificate its request m asks for, for
// the key of csr, and answers the request: with the certificate and every CA
// certificate the fleet service trusts, once the certificate's expiry and
// its CA are recorded with the device and the audit log has the entry
// device.certificate.renew on the device, by the device. A signer that
// refuses or does not issue within the limit, and one that issues under a CA
// the fleet service does not trust, is answered UNAVAILABLE with the message
// signer-unavailable, a DID no device has NOT_FOUND, and a certificate that
// could not be recorded INTERNAL; each leaves what is recorded for the
// device as it was. A fleet service that stops meanwhile answers nothing:
// the device asks the one that is started then.
//
// The request was read at the time read, and lives its time to live from
// then. A device waits no longer for the answer, and makes a new key for its
// next request: a certificate the signer issues after that would be recorded
// for a key the device threw away. So the wait for the signer ends with the
// request, and what the signer issues later is neither recorded nor audited
// nor answered; the line renewal-not-issued has the reason request-expired.
func (c *brokerClient) renew(stopping context.Context, m uplink.Message, did string, csr *x509.CertificateRequest, read time.Time) {
	defer c.renewals.end(did)
	ctx := stopping
	if m.TTL > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(stopping, read.Add(m.TTL))
		defer cancel()
	}
	renewal, err := c.enrollment.Renew(ctx, did, csr, c.cfg.renewalSignTimeout)
	if err != nil {
		switch {
		case stopping.Err() != nil:
		case ctx.Err() != nil:
			c.log(eventRenewalNotIssued).WithField("did", did).WithField("reason", reasonRequestExpired).WithField("error", err.Error()).
				Warn("a renewal request ended before the signer had issued; nothing is recorded or answered")
		case errors.Is(err, fleets.ErrUnknownDevice):
			c.outbox.put(outgoing{message: m.Fail(uplink.StatusNotFound)})
		case errors.Is(err, enrollment.ErrSignerUnavailable):
			c.renewalNotIssued(did, err)
			c.outbox.put(outgoing{message: m.Refuse(uplink.StatusUnavailable, renewalSignerUnavailable)})
		default:
			c.renewalNotIssued(did, err)
			c.outbox.put(outgoing{message: m.Fail(uplink.StatusInternal)})
		}
		return
	}
	payload, err := json.Marshal(renewalAnswer{Certificate: renewal.Certificate, CACertificates: renewal.CACertificates})
	if err != nil {
		c.renewalNotIssued(did, fmt.Errorf("encoding the answer: %w", err))
		c.outbox.put(outgoing{message: m.Fail(uplink.StatusInternal)})
		return
	}
	c.audit.recordReported(stopping, did, auditRenewal, "devices/"+did)
	c.log(eventRenewalIssued).WithField("did", did).Info("issued a device a new certificate")
	c.outbox.put(outgoing{message: m.Respond(payload)})
}

// renewalNotIssued logs that the device did was not answered a certificate,
// and why.
func (c *brokerClient) renewalNotIssued(did string, err error) {
	c.log(eventRenewalNotIssued).WithField("did", did).WithField("error", err.Error()).
		Warn("a renewal request was not answered with a certificate")
}
