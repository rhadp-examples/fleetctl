package fleetd

import (
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/rhadp/fleetctl/internal/enrollment"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/rhadp/fleetctl/internal/kube"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/uplink"
)

// CAOverlapEnv names the environment variable that holds how long an overlap
// lasts, as a duration such as 720h, when Options.CAOverlap names none.
const CAOverlapEnv = "FLEETD_CA_OVERLAP"

// ServerCertificatesEnv names the environment variable that holds the names
// of the cert-manager Certificates that are issued anew when an overlap ends,
// separated by commas, when Options.ServerCertificates names none.
const ServerCertificatesEnv = "FLEETD_SERVER_CERTIFICATES"

// DefaultServerCertificates are the cert-manager Certificates that are
// issued anew when an overlap ends, unless Options.ServerCertificates or
// FLEETD_SERVER_CERTIFICATES name others: the two of the manifests in
// deploy/openshift, the broker's server certificate and the fleet service's
// certificate as the broker's client. The Certificate of the fleet service's
// Route is asked for beside them, whatever they are (routeCertificate).
var DefaultServerCertificates = []string{"fleetd-broker", "fleetd-broker-client"}

// RouteEnv names the environment variable that holds the name of the fleet
// service's Route, when Options.Route names none.
const RouteEnv = "FLEETD_ROUTE"

// DefaultRoute is the fleet service's Route when neither Options.Route nor
// FLEETD_ROUTE names another: the one of the manifests in deploy/openshift,
// whose certificate cert-manager's openshift-routes controller writes from
// the Route's annotations.
const DefaultRoute = "fleetd"

// BrokerClientCertificateEnv names the environment variable that holds the
// name of the cert-manager Certificate of the fleet service's own certificate
// as the broker's client, when Options.BrokerClientCertificate names none.
const BrokerClientCertificateEnv = "FLEETD_BROKER_CLIENT_CERTIFICATE"

// DefaultBrokerClientCertificate is the cert-manager Certificate that is
// issued anew when the broker refuses the fleet service during an overlap,
// unless Options.BrokerClientCertificate or FLEETD_BROKER_CLIENT_CERTIFICATE
// name another: the one of the manifests in deploy/openshift.
const DefaultBrokerClientCertificate = "fleetd-broker-client"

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

// reissueAgain is how long the fleet service waits, by its clock, before it
// looks again at the server certificates that are to be issued anew, and
// asks cert-manager again for each that was not.
const reissueAgain = 60 * time.Second

// caReadTimeout bounds one look at the CA file with what follows from it.
const caReadTimeout = 30 * time.Second

// The Certificates of cert-manager and the condition that has one issued
// anew, as `cmctl renew` sets it.
const (
	// certificateAPI is the API group and version of cert-manager's
	// resources.
	certificateAPI = "cert-manager.io/v1"
	// conditionIssuing is the type of the condition, and the others its
	// reason and message.
	conditionIssuing        = "Issuing"
	conditionIssuingReason  = "ManuallyTriggered"
	conditionIssuingMessage = "Certificate re-issuance manually triggered"
)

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
	// eventCAOverlapEnded: the overlap from "old_ca" to "new_ca" is over,
	// and the old CA is trusted no more.
	eventCAOverlapEnded = "ca-overlap-ended"
	// eventServerCertificateAsked: cert-manager was asked to issue the
	// Certificate "certificate" anew, to be under "ca".
	eventServerCertificateAsked = "server-certificate-renewal-asked"
	// eventServerCertificatesNotRenewed: the Certificate "certificate" is
	// not under "ca" yet, and the fleet service asks again a minute later:
	// with the "reason" not-asked and the "error", cert-manager could not be
	// asked; with not-issued, it was asked before and has not issued.
	eventServerCertificatesNotRenewed = "server-certificates-not-renewed"
	// eventServerCertificatesRenewed: every server certificate is issued
	// since "ca", the Route's among them, and nothing more is asked.
	eventServerCertificatesRenewed = "server-certificates-renewed"
	// eventRouteCertificateEmptied: the Route "route" held a certificate
	// that is not under "ca", and the fleet service took it away, with its
	// key, for cert-manager's openshift-routes controller to fill the Route
	// anew.
	eventRouteCertificateEmptied = "route-certificate-emptied"
)

// routeAPI is the API group and version of OpenShift's Routes.
const routeAPI = "route.openshift.io/v1"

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

// serverCertificatesOf reads the names of the Certificates that are issued
// anew when an overlap ends from opts and the environment:
// DefaultServerCertificates when neither names one.
func serverCertificatesOf(opts Options) []string {
	names := opts.ServerCertificates
	if len(names) == 0 {
		names = strings.Split(os.Getenv(ServerCertificatesEnv), ",")
	}
	var found []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(found, name) {
			found = append(found, name)
		}
	}
	if len(found) == 0 {
		return slices.Clone(DefaultServerCertificates)
	}
	return found
}

// routeOf reads the name of the fleet service's Route from opts and the
// environment: DefaultRoute when neither names one.
func routeOf(opts Options) string {
	return cmp.Or(strings.TrimSpace(opts.Route), strings.TrimSpace(os.Getenv(RouteEnv)), DefaultRoute)
}

// routeCertificate is the name cert-manager's openshift-routes controller
// gives the Certificate it keeps for the Route route: the Route's name and
// "-cert". The controller writes that Certificate's Secret into the Route.
func routeCertificate(route string) string {
	return route + "-cert"
}

// brokerClientCertificateOf reads the name of the Certificate of the fleet
// service's certificate as the broker's client from opts and the environment:
// DefaultBrokerClientCertificate when neither names one.
func brokerClientCertificateOf(opts Options) string {
	return cmp.Or(strings.TrimSpace(opts.BrokerClientCertificate), strings.TrimSpace(os.Getenv(BrokerClientCertificateEnv)), DefaultBrokerClientCertificate)
}

// certManagerOf returns the Kubernetes API the fleet service asks
// cert-manager through when an overlap ends: the one opts names, else the
// pod's own when cert-manager is the signer of device certificates, which is
// how the fleet service runs on OpenShift, and nil otherwise: locally nobody
// replaces the CA and nobody is asked.
func certManagerOf(opts Options) *kube.Client {
	switch {
	case opts.Kube != nil:
		return kube.New(*opts.Kube)
	case opts.Signer == nil && os.Getenv(enrollment.SignerEnv) == enrollment.SignerCertManager:
		return kube.New(kube.Config{})
	}
	return nil
}

// overlapPass watches the CA of the fleet service's file when it starts and
// every interval after, until it is stopped: it records the CA, starts an
// overlap when the CA was replaced (enrollment.Store.WatchCA), has the
// broker told whenever the CAs the fleet service trusts are others than
// before, and tells the devices under the old CA to renew, at the overlap's
// start, when the connection to the broker is subscribed during it, and when
// their inventories arrive. It is also the one place an
// overlap ends: once its end is reached by the clock the old CA is dropped
// (enrollment.Store.EndOverlap), the broker is told the CAs that are left,
// and, with a Kubernetes API, cert-manager is asked to issue the server
// certificates anew, every minute until each is.
//
// While an overlap runs it asks for one of them alone, and only when the
// broker refused the fleet service (brokerRefused): the fleet service's own
// certificate as the broker's client.
type overlapPass struct {
	enrollment *enrollment.Store
	fleets     *fleets.Store
	// broker is the connection the devices are told over and the broker is
	// told the CAs with; nil without one.
	broker *brokerClient
	// now is the clock a device is told again by, and cert-manager asked
	// again.
	now func() time.Time
	// kube is the Kubernetes API cert-manager is asked through when an
	// overlap ends, nil without one, and certificates the names of the
	// Certificates it is asked for.
	kube         *kube.Client
	certificates []string
	// route is the name of the fleet service's Route, which holds the
	// certificate cert-manager's openshift-routes controller writes; its
	// Certificate is among certificates.
	route string
	// clientCertificate is the name of the Certificate of the fleet service's
	// certificate as the broker's client, which cert-manager is asked for
	// when the broker refuses the fleet service during an overlap.
	clientCertificate string
	// refused holds one token while a refusal of the broker was not looked
	// at yet.
	refused chan struct{}
	// length is how long an overlap that starts lasts.
	length time.Duration
	periodic

	// passing holds one pass at a time: the ticker's, and the one a
	// certificate asks for that tells of a CA not seen yet.
	passing sync.Mutex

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
	// reissueTried is when the server certificates were last looked at, by
	// the clock; zero before the first look of this process.
	reissueTried time.Time
	// clientAsked is when cert-manager was last asked for the client
	// certificate because the broker refused the fleet service, by the
	// clock; zero before the first time of this process.
	clientAsked time.Time
}

// newOverlapPass returns a pass that repeats every interval,
// DefaultCAPollInterval when it is 0, and starts overlaps of length,
// DefaultCAOverlap when it is 0. now is the fleet service's clock, time.Now
// when nil, and broker its connection to the broker, nil without one. With
// api, at an overlap's end cert-manager is asked through it to issue the
// Certificates certificates and the Certificate of the Route route anew, and
// the Route is then filled anew; and to issue clientCertificate among them
// anew when the broker refuses the fleet service during an overlap. Without,
// nobody is asked.
func newOverlapPass(enroll *enrollment.Store, fl *fleets.Store, broker *brokerClient, now func() time.Time, length, interval time.Duration, api *kube.Client, certificates []string, route, clientCertificate string) *overlapPass {
	if now == nil {
		now = time.Now
	}
	if interval <= 0 {
		interval = DefaultCAPollInterval
	}
	if !slices.Contains(certificates, routeCertificate(route)) {
		certificates = append(slices.Clone(certificates), routeCertificate(route))
	}
	return &overlapPass{
		enrollment: enroll, fleets: fl, broker: broker, now: now, length: length, periodic: newPeriodic(interval),
		kube: api, certificates: certificates, route: route, clientCertificate: clientCertificate,
		refused: make(chan struct{}, 1), told: map[string]time.Time{},
	}
}

// run makes the first pass and starts the later ones in the background; only
// its first call does. The first pass is over when it returns: a fleet
// service that serves has recorded the CA it started under, so that a CA
// replaced a moment later is seen as replaced. cert-manager is asked in the
// background alone, after each pass: neither the start nor the end of an
// overlap waits for it.
func (p *overlapPass) run() {
	p.start.Do(func() {
		p.pass()
		go func() {
			defer close(p.done)
			ticker := time.NewTicker(p.interval)
			defer ticker.Stop()
			for {
				p.reissue()
				select {
				case <-p.stop:
					return
				case <-ticker.C:
					p.pass()
				case <-p.refused:
					// The broker may know of a CA the fleet service has not
					// seen in its file yet: the look comes first.
					p.pass()
					p.reissueClient()
				}
			}
		}()
	})
}

// log is a line of the fleet service's log about its CA, with event as its
// "event", and the broker it is connected to when there is one.
func (p *overlapPass) log(event string) *logrus.Entry {
	if p.broker != nil {
		return p.broker.log(event)
	}
	return logrus.WithField("event", event)
}

// pass ends the overlap whose end is reached, and looks at the CA file once.
// A fleet service without a CA file has nothing to watch, and says nothing;
// a file that cannot be read is logged, and what is recorded stays.
//
// The end comes first: an overlap whose time is over is over whatever the
// file holds by then, and a CA that replaced the current one at that moment
// starts an overlap of its own. Nothing of the end waits for cert-manager,
// which is asked after the pass (reissue); where nobody is asked, nothing is
// left to ask either.
//
// It is also the look at the file that is made at once when a certificate
// was issued that tells of a CA not seen in it yet
// (enrollment.Store.OnUnseenCA): one pass runs at a time.
func (p *overlapPass) pass() {
	p.passing.Lock()
	defer p.passing.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), caReadTimeout)
	defer cancel()

	ended, err := p.enrollment.EndOverlap(ctx)
	if err != nil {
		p.log(eventCANotRead).WithField("error", err.Error()).Warn("the overlap of the CAs was not ended")
	}
	if ended != nil {
		p.log(eventCAOverlapEnded).WithFields(logrus.Fields{
			"old_ca": pki.Fingerprint(ended.OldCA), "new_ca": pki.Fingerprint(ended.NewCA),
		}).Info("the overlap ended: certificates under the old CA count no more")
		if p.kube == nil {
			// The end marked the server certificates as to be issued anew.
			// Nobody is asked for them here, and the mark must not wait for
			// a fleet service that is started with cert-manager later.
			if err := p.enrollment.Reissued(ctx, ended.NewCA); err != nil {
				p.log(eventCANotRead).WithField("error", err.Error()).Warn("that nobody is asked to issue the server certificates anew was not recorded")
			}
		}
	}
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

// publishTrusted has the broker told the CAs it is to admit certificates
// under (enrollment.Store.AdmittedCAs) when they are others than at the pass
// before: the list of the devices carries them. The first pass only notes
// them, since every connection publishes the list. CAs that cannot be read
// are logged, and the broker keeps those it was told.
func (p *overlapPass) publishTrusted() {
	if p.broker == nil {
		return
	}
	cas, err := p.enrollment.AdmittedCAs()
	if err != nil {
		p.log(eventCANotRead).WithField("error", err.Error()).Warn("the CAs the broker is to admit certificates under were not read")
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

// reissue has cert-manager issue the server certificates anew while an
// overlap ended and they are not all under the CA that is current since:
// after the pass that ended the overlap, and every reissueAgain after by the
// clock, until each Certificate was issued since that CA and the Route holds
// a certificate under it (fillRoute). It does nothing
// without a Kubernetes API and nothing while an overlap runs, in which the
// server certificates stay under the old CA, and a fleet service that was
// started again goes on where the one before it stopped: what is due is in
// the database.
//
// A Certificate counts as under the CA when the certificate its status
// names is from no earlier than the CA's own: cert-manager signs with the CA
// its Issuer holds at that moment, and the status says nothing else of the
// CA. The fleet service reads no Secret.
func (p *overlapPass) reissue() {
	if p.kube == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), caReadTimeout)
	defer cancel()
	ca, err := p.enrollment.ReissueDue(ctx)
	if err != nil {
		p.log(eventCANotRead).WithField("error", err.Error()).Warn("whether the server certificates are to be issued anew was not read")
		return
	}
	if ca == nil {
		return
	}
	now := p.now()
	p.mu.Lock()
	wait := !p.reissueTried.IsZero() && now.Sub(p.reissueTried) < reissueAgain
	if !wait {
		p.reissueTried = now
	}
	p.mu.Unlock()
	if wait {
		return
	}

	under := pki.Fingerprint(ca)
	left := 0
	for _, name := range p.certificates {
		asked, err := p.issueAnew(ctx, name, ca, now)
		line := logrus.Fields{"certificate": name, "ca": under}
		switch {
		case err != nil:
			left++
			line["reason"], line["error"] = "not-asked", err.Error()
			p.log(eventServerCertificatesNotRenewed).WithFields(line).Warn("cert-manager was not asked to issue the server certificate anew; asking again in a minute")
		case asked == askedAgain:
			left++
			line["reason"] = "not-issued"
			p.log(eventServerCertificatesNotRenewed).WithFields(line).Warn("cert-manager has not issued the server certificate anew; asked again")
		case asked == askedFirst:
			left++
			p.log(eventServerCertificateAsked).WithFields(line).Info("asked cert-manager to issue the server certificate anew")
		}
	}
	if left > 0 {
		return
	}
	filled, err := p.fillRoute(ctx, ca)
	line := logrus.Fields{"route": p.route, "ca": under}
	switch {
	case err != nil:
		line["reason"], line["error"] = "not-asked", err.Error()
		p.log(eventServerCertificatesNotRenewed).WithFields(line).Warn("the Route's certificate was not looked at; looking again in a minute")
		return
	case filled == routeEmptied:
		p.log(eventRouteCertificateEmptied).WithFields(line).Info("the Route's certificate is not under the CA: took it and its key away for cert-manager's openshift-routes controller to fill the Route anew")
		return
	case filled == routeNotFilled:
		line["reason"] = "not-filled"
		p.log(eventServerCertificatesNotRenewed).WithFields(line).Warn("the Route holds no certificate yet; looking again in a minute")
		return
	}
	if err := p.enrollment.Reissued(ctx, ca); err != nil {
		p.log(eventCANotRead).WithField("error", err.Error()).Warn("that the server certificates were issued anew was not recorded")
		return
	}
	p.log(eventServerCertificatesRenewed).WithField("ca", under).Info("every server certificate was issued since the CA was replaced")
}

// brokerRefused says that the broker answered the fleet service's CONNECT
// Not authorized. It never blocks; the passes' own routine looks at it
// (reissueClient).
func (p *overlapPass) brokerRefused() {
	signal(p.refused)
}

// reissueClient has cert-manager issue the fleet service's certificate as
// the broker's client anew when the broker refused the fleet service while
// an overlap runs. A broker that was started during an overlap trusts the CA
// of its file alone, the new one, until the fleet service tells it the old
// one with the list, and the fleet service's certificate is under the old
// one: without a certificate under the new CA the fleet service is never
// admitted, the broker gets no list, and no device is admitted either. The
// broker's own certificate is not asked for: the devices that have not
// renewed verify the broker under the old CA.
//
// Nothing is asked without a Kubernetes API, without an overlap (after its
// end reissue asks for every server certificate), for a Certificate that was
// issued since the new CA already, which the fleet service's files will show,
// and within reissueAgain of the last time by the clock.
func (p *overlapPass) reissueClient() {
	if p.kube == nil || p.clientCertificate == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), caReadTimeout)
	defer cancel()
	overlap, err := p.enrollment.Overlap(ctx)
	if err != nil {
		p.log(eventCANotRead).WithField("error", err.Error()).Warn("whether an overlap runs was not read, and cert-manager was not asked for the certificate the broker refused")
		return
	}
	if overlap == nil {
		return
	}
	now := p.now()
	p.mu.Lock()
	wait := !p.clientAsked.IsZero() && now.Sub(p.clientAsked) < reissueAgain
	if !wait {
		p.clientAsked = now
	}
	p.mu.Unlock()
	if wait {
		return
	}
	asked, err := p.issueAnew(ctx, p.clientCertificate, overlap.NewCA, now)
	line := logrus.Fields{"certificate": p.clientCertificate, "ca": pki.Fingerprint(overlap.NewCA)}
	switch {
	case err != nil:
		line["reason"], line["error"] = "not-asked", err.Error()
		p.log(eventServerCertificatesNotRenewed).WithFields(line).Warn("the broker refused the fleet service, and cert-manager was not asked to issue its certificate anew; asking again when it is refused a minute later")
	case asked == askedAgain:
		line["reason"] = "not-issued"
		p.log(eventServerCertificatesNotRenewed).WithFields(line).Warn("the broker refused the fleet service, and cert-manager has not issued its certificate anew; asked again")
	case asked == askedFirst:
		line["reason"] = "refused-by-broker"
		p.log(eventServerCertificateAsked).WithFields(line).Info("the broker refused the fleet service during an overlap: asked cert-manager to issue its certificate anew")
	}
}

// What issueAnew did for a Certificate.
const (
	// issuedSince: the Certificate was issued since the CA, and nothing was
	// asked.
	issuedSince = iota
	// askedFirst: cert-manager was asked to issue it anew.
	askedFirst
	// askedAgain: it carried the request already, and was asked again.
	askedAgain
)

// issueAnew reads the Certificate name of the fleet service's namespace and,
// unless its certificate is from no earlier than ca, sets the condition
// Issuing on its status as `cmctl renew` does: "True", with the reason
// ManuallyTriggered and the Certificate's generation, in place of a
// condition of that type and beside the others, written with an update of
// the subresource status. A condition that is "True" already keeps the time
// it was set at. It returns what it did; an error is the API's, or says what
// the Certificate lacks.
func (p *overlapPass) issueAnew(ctx context.Context, name string, ca *x509.Certificate, now time.Time) (int, error) {
	ns, err := p.kube.Namespace()
	if err != nil {
		return 0, err
	}
	path := "/apis/" + certificateAPI + "/namespaces/" + url.PathEscape(ns) + "/certificates/" + url.PathEscape(name)
	// The whole object goes back as it was read: the API takes its status
	// and holds the update to the version that was read.
	var cert map[string]any
	if err := p.kube.Get(ctx, path, &cert); err != nil {
		return 0, err
	}
	status, _ := cert["status"].(map[string]any)
	if status == nil {
		status = map[string]any{}
		cert["status"] = status
	}
	if issued, _ := status["notBefore"].(string); issued != "" {
		if at, err := time.Parse(time.RFC3339, issued); err == nil && !at.Before(ca.NotBefore) {
			return issuedSince, nil
		}
	}
	metadata, _ := cert["metadata"].(map[string]any)
	issuing := map[string]any{
		"type": conditionIssuing, "status": "True",
		"reason": conditionIssuingReason, "message": conditionIssuingMessage,
		"lastTransitionTime": now.UTC().Format(time.RFC3339),
	}
	if generation, ok := metadata["generation"]; ok {
		issuing["observedGeneration"] = generation
	}
	did := askedFirst
	conditions, _ := status["conditions"].([]any)
	kept := make([]any, 0, len(conditions)+1)
	for _, raw := range conditions {
		condition, _ := raw.(map[string]any)
		if condition["type"] != conditionIssuing {
			kept = append(kept, raw)
			continue
		}
		if condition["status"] == "True" {
			did = askedAgain
			if since, ok := condition["lastTransitionTime"]; ok {
				issuing["lastTransitionTime"] = since
			}
		}
	}
	status["conditions"] = append(kept, issuing)
	if err := p.kube.Put(ctx, path+"/status", cert, nil); err != nil {
		return 0, err
	}
	return did, nil
}

// What fillRoute found of the Route.
const (
	// routeUnderCA: the Route holds a certificate under the CA.
	routeUnderCA = iota
	// routeEmptied: it held one that is not, which was taken away.
	routeEmptied
	// routeNotFilled: it holds none, and the controller has yet to fill it.
	routeNotFilled
)

// fillRoute reads the fleet service's Route and says whether it holds a
// certificate signed by ca. When it holds one that is not, it takes the
// certificate and its key out of the Route's tls and writes the Route back,
// the whole object as it was read, which the API holds to the version that
// was read: cert-manager's openshift-routes controller fills a Route only
// when it holds no valid certificate, which one under another CA still is,
// and fills it from the Secret of the Route's Certificate, which is under ca
// by the time this is asked. An error is the API's, or says what the Route
// lacks.
func (p *overlapPass) fillRoute(ctx context.Context, ca *x509.Certificate) (int, error) {
	ns, err := p.kube.Namespace()
	if err != nil {
		return 0, err
	}
	path := "/apis/" + routeAPI + "/namespaces/" + url.PathEscape(ns) + "/routes/" + url.PathEscape(p.route)
	var route map[string]any
	if err := p.kube.Get(ctx, path, &route); err != nil {
		return 0, err
	}
	spec, _ := route["spec"].(map[string]any)
	tls, _ := spec["tls"].(map[string]any)
	if tls == nil {
		return 0, fmt.Errorf("the Route %s has no tls", p.route)
	}
	held, _ := tls["certificate"].(string)
	if held == "" {
		return routeNotFilled, nil
	}
	if certs, err := pki.ParseCertificates([]byte(held)); err == nil && len(certs) > 0 && certs[0].CheckSignatureFrom(ca) == nil {
		return routeUnderCA, nil
	}
	delete(tls, "certificate")
	delete(tls, "key")
	if err := p.kube.Put(ctx, path, route, nil); err != nil {
		return 0, err
	}
	return routeEmptied, nil
}

// subscribed tells the Online devices under the old CA to renew when the
// fleet service's connection to the broker is subscribed to what the devices
// send, while an overlap runs: the pass that finds an overlap may run before
// the fleet service reaches the devices, as the first pass of a start does,
// and a connection that was lost may have lost the word. A device that was
// told within the last renewToldAgain is not told again.
func (p *overlapPass) subscribed() {
	p.mu.Lock()
	old := p.old
	p.mu.Unlock()
	if old == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), caReadTimeout)
	defer cancel()
	p.tellOnline(ctx, old)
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
		p.log(eventCANotRead).WithField("did", did).WithField("error", err.Error()).Warn("the CA of the device's certificate was not read, and the device was not told to renew")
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
