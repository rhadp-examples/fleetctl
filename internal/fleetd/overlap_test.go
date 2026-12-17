package fleetd_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/rhadp/fleetctl/internal/kube"
	"github.com/rhadp/fleetctl/internal/kube/kubetest"
	"github.com/rhadp/fleetctl/internal/pki"
)

const (
	// caPoll is how often the fleet service of these tests reads its CA
	// file, in place of once a minute.
	caPoll = 20 * time.Millisecond
	// overlapPatience is how long the fleet service has to see a replaced CA
	// and to show what follows from it.
	overlapPatience = 5 * time.Second
	// renewPatience is how long the fleet service has to tell a device to
	// renew its certificate.
	renewPatience = 5 * time.Second
	// overlapLength is how long an overlap lasts unless the fleet service is
	// started with another length: 30 days.
	overlapLength = 720 * time.Hour
	// quiet is how long a test watches for what must not happen.
	quiet = 500 * time.Millisecond
	// askAgain is how long the fleet service waits, by its clock, before it
	// asks cert-manager again for a certificate that was not issued.
	askAgain = time.Minute
)

// serverCertificates are the Certificates the fleet service has issued anew
// when an overlap ends: the two of the manifests, the broker's and its own as
// the broker's client, and the one cert-manager's openshift-routes controller
// keeps for the fleet service's Route, fleetd.
var serverCertificates = []string{"fleetd-broker", "fleetd-broker-client", "fleetd-cert"}

// routeName is the Route of the fleet service whose certificate cert-manager's
// openshift-routes controller writes.
const routeName = "fleetd"

// shownOverlap is the overlap as GET /api/v1/ca answers it.
type shownOverlap struct {
	StartedAt         time.Time `json:"started_at"`
	EndsAt            time.Time `json:"ends_at"`
	OldCA             string    `json:"old_ca"`
	NewCA             string    `json:"new_ca"`
	DevicesUnderOldCA int       `json:"devices_under_old_ca"`
}

// shownCAs is what GET /api/v1/ca answers: the CA certificates, whether a CA
// is being replaced, and the overlap, nil when none runs. overlap is the
// overlap as it was answered, "null" without one.
type shownCAs struct {
	Certificates []*x509.Certificate
	Replacing    bool
	Overlap      *shownOverlap
	overlap      string
}

// showCA reads GET /api/v1/ca with the admin token. It fails the test unless
// the answer has exactly the keys certificates, overlap and replacing, and
// its overlap is null or an object of exactly started_at, ends_at, old_ca,
// new_ca and devices_under_old_ca, the two times in RFC 3339.
func showCA(t *testing.T, svc *fleetdtest.Service) shownCAs {
	t.Helper()
	raw := mustDo(t, svc, http.MethodGet, "/api/v1/ca", nil, http.StatusOK)
	if got, want := keysOf(t, raw), []string{"certificates", "overlap", "replacing"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("GET /api/v1/ca answers the keys %v, want %v: %s", got, want, raw)
	}
	var answer struct {
		Certificates []struct {
			PEM string `json:"pem"`
		} `json:"certificates"`
		Replacing bool            `json:"replacing"`
		Overlap   json.RawMessage `json:"overlap"`
	}
	fleetdtest.Decode(t, raw, &answer)
	shown := shownCAs{Replacing: answer.Replacing, overlap: string(answer.Overlap)}
	for _, c := range answer.Certificates {
		certs := certificatesIn(t, c.PEM)
		if len(certs) != 1 {
			t.Fatalf("GET /api/v1/ca answers an entry with %d certificates, want one in each: %s", len(certs), raw)
		}
		shown.Certificates = append(shown.Certificates, certs[0])
	}
	if shown.overlap == "null" {
		return shown
	}
	want := []string{"devices_under_old_ca", "ends_at", "new_ca", "old_ca", "started_at"}
	if got := keysOf(t, answer.Overlap); !reflect.DeepEqual(got, want) {
		t.Fatalf("GET /api/v1/ca answers an overlap with the keys %v, want %v: %s", got, want, raw)
	}
	shown.Overlap = &shownOverlap{}
	fleetdtest.Decode(t, answer.Overlap, shown.Overlap)
	return shown
}

// waitForOverlap waits until GET /api/v1/ca shows an overlap whose new CA is
// ca, and returns what it shows then.
func waitForOverlap(t *testing.T, svc *fleetdtest.Service, ca *pki.KeyPair) shownCAs {
	t.Helper()
	deadline := time.Now().Add(overlapPatience)
	for {
		shown := showCA(t, svc)
		if shown.Overlap != nil && shown.Overlap.NewCA == fingerprintOf(ca.Cert) {
			return shown
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /api/v1/ca shows the overlap %s %s after the CA was replaced, want one whose new CA is %s", shown.overlap, overlapPatience, fingerprintOf(ca.Cert))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// sameCertificates reports whether got holds exactly the certificates want,
// in that order.
func sameCertificates(got []*x509.Certificate, want ...*x509.Certificate) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if !got[i].Equal(want[i]) {
			return false
		}
	}
	return true
}

// verifiesUnder reports whether the device certificate cert verifies for
// client authentication under ca alone.
func verifiesUnder(cert *x509.Certificate, ca *pki.KeyPair) bool {
	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	_, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	return err == nil
}

// reportsNow has the device's client send an inventory that says what, and
// returns once the fleet service has kept it.
func reportsNow(t *testing.T, svc *fleetdtest.Service, device *fleetdtest.Client, what string) {
	t.Helper()
	inventory := report(device.CommonName, `"seen":"`+what+`"`)
	device.Publish(t, fleetdtest.InventoryPublication(device.CommonName, []byte(inventory)))
	waitForReport(t, svc, device.CommonName, inventory)
}

// toldToRenew returns the next notification the fleet service sent the
// device's client, and fails the test when there is none within
// renewPatience or when it is not the word to renew: a notification from
// //fleet/1/1/8002 to the device's resource 0 on fleet/<did>, with the JSON
// payload {"renew": true}.
func toldToRenew(t *testing.T, device *fleetdtest.Client, when string) *paho.Publish {
	t.Helper()
	did := device.CommonName
	deadline := time.Now().Add(renewPatience)
	for {
		p := device.Within(time.Until(deadline))
		if p == nil {
			t.Fatalf("%s the device %s was not told to renew within %s", when, did, renewPatience)
		}
		if fleetdtest.UserProperty(p, "2") != "up-not.v1" {
			continue
		}
		if p.Topic != "fleet/"+did {
			t.Errorf("%s the notification is on %s, want on fleet/%s", when, p.Topic, did)
		}
		for key, want := range map[string]string{"uP": "1", "3": "//fleet/1/1/8002", "4": "//" + did + "/2/1/0"} {
			if got := fleetdtest.UserProperty(p, key); got != want {
				t.Errorf("%s the notification's property %s is %q, want %q", when, key, got, want)
			}
		}
		var payload map[string]any
		if err := json.Unmarshal(p.Payload, &payload); err != nil || !reflect.DeepEqual(payload, map[string]any{"renew": true}) || p.Properties.ContentType != "3" {
			t.Errorf("%s the notification carries %s with the content type %q, want the JSON {\"renew\": true}", when, p.Payload, p.Properties.ContentType)
		}
		return p
	}
}

// notToldToRenew fails the test when the fleet service sends the device's
// client a notification within a second.
func notToldToRenew(t *testing.T, device *fleetdtest.Client, when string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		p := device.Within(time.Until(deadline))
		if p == nil {
			return
		}
		if fleetdtest.UserProperty(p, "2") == "up-not.v1" {
			t.Errorf("%s the device %s was sent a notification from %s, want none", when, device.CommonName, fleetdtest.UserProperty(p, "3"))
		}
	}
}

func TestStartsAnOverlapOf30DaysWhenTheCAOfItsFileIsReplacedAndKeepsItOverARestartAndAFurtherReplacement(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	log := b.FollowLog(t)
	cfg := fleetdtest.Config{Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll}
	svc := fleetdtest.StartWith(t, cfg)
	old := b.CA

	// The first start records the CA of the file, and that is no overlap.
	recorded := log.Wait(t, overlapPatience, map[string]any{"event": "ca-recorded"})
	if recorded["ca"] != fingerprintOf(old.Cert) {
		t.Errorf("the first start recorded the CA %v, want the fingerprint of the file's first certificate, %s", recorded["ca"], fingerprintOf(old.Cert))
	}
	if shown := showCA(t, svc); shown.Replacing || shown.Overlap != nil || !sameCertificates(shown.Certificates, old.Cert) {
		t.Fatalf("after the first start GET /api/v1/ca shows replacing %v, the overlap %s and %d certificates, want no overlap and the file's one CA", shown.Replacing, shown.overlap, len(shown.Certificates))
	}

	// A new CA in the file: within the next reading of it the overlap runs,
	// from then for 30 days.
	clock.Advance(time.Minute)
	started := clock.Now()
	next := b.ReplaceCA(t)
	shown := waitForOverlap(t, svc, next)
	first := shown.Overlap
	if !shown.Replacing {
		t.Errorf("GET /api/v1/ca shows replacing false while an overlap runs")
	}
	if !first.StartedAt.Equal(started.Truncate(time.Second)) {
		t.Errorf("the overlap started at %s, want when the fleet service saw the new CA, %s", first.StartedAt, started.Truncate(time.Second))
	}
	if !first.EndsAt.Equal(first.StartedAt.Add(overlapLength)) {
		t.Errorf("the overlap ends at %s, want 720 h after its start at %s", first.EndsAt, first.StartedAt)
	}
	if first.OldCA != fingerprintOf(old.Cert) || first.NewCA != fingerprintOf(next.Cert) {
		t.Errorf("the overlap names the old CA %s and the new CA %s, want the fingerprints of the former CA, %s, and of the file's, %s", first.OldCA, first.NewCA, fingerprintOf(old.Cert), fingerprintOf(next.Cert))
	}
	if first.DevicesUnderOldCA != 0 {
		t.Errorf("the overlap counts %d devices under the old CA of a fleet service without devices", first.DevicesUnderOldCA)
	}
	if !sameCertificates(shown.Certificates, next.Cert, old.Cert) {
		t.Errorf("GET /api/v1/ca shows %d certificates during the overlap, want the new CA and the old one", len(shown.Certificates))
	}
	if lines := log.With(map[string]any{"event": "ca-overlap-started"}); len(lines) != 1 {
		t.Errorf("the log holds %d lines ca-overlap-started, want one: %v", len(lines), lines)
	}

	// The overlap is in the database: a fleet service started again on it
	// shows the same one, whatever time it is by then.
	svc.Stop(t)
	clock.Advance(time.Hour)
	cfg.Dir, cfg.AdminToken = svc.Dir, svc.AdminToken
	svc = fleetdtest.StartWith(t, cfg)
	if again := showCA(t, svc); again.overlap != shown.overlap || !again.Replacing {
		t.Fatalf("after a restart GET /api/v1/ca shows replacing %v and the overlap %s, want the overlap as before, %s", again.Replacing, again.overlap, shown.overlap)
	}

	// Another CA while the overlap runs is the current one from then on; the
	// overlap's old CA and its end stay.
	clock.Advance(24 * time.Hour)
	newest := b.ReplaceCA(t)
	shown = waitForOverlap(t, svc, newest)
	if second := shown.Overlap; !second.StartedAt.Equal(first.StartedAt) || !second.EndsAt.Equal(first.EndsAt) || second.OldCA != first.OldCA {
		t.Errorf("after a further replacement the overlap is %s, want the start, the end and the old CA of the first replacement, %+v", shown.overlap, *first)
	}
	if !shown.Replacing || !sameCertificates(shown.Certificates, newest.Cert, old.Cert) {
		t.Errorf("after a further replacement GET /api/v1/ca shows replacing %v and %d certificates, want the newest CA and the overlap's old one", shown.Replacing, len(shown.Certificates))
	}
	line := log.Wait(t, overlapPatience, map[string]any{"event": "ca-replaced-during-overlap"})
	if line["ca"] != fingerprintOf(newest.Cert) || line["level"] != "warning" {
		t.Errorf("the further replacement is logged as %v, want a warning that names the newest CA, %s", line, fingerprintOf(newest.Cert))
	}
	if lines := log.With(map[string]any{"event": "ca-overlap-started"}); len(lines) != 1 {
		t.Errorf("the log holds %d lines ca-overlap-started after the further replacement, want the one of the first", len(lines))
	}
}

func TestSeesAReplacedCAWithinAMinuteWhenItIsStartedWithNoIntervalOfItsOwn(t *testing.T) {
	b := fleetdtest.StartBroker(t)
	// No CAPollInterval: the fleet service reads its CA file as often as it
	// does when nothing says otherwise, and this test waits that long.
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true})
	if shown := showCA(t, svc); shown.Overlap != nil {
		t.Fatalf("GET /api/v1/ca shows the overlap %s before the CA was replaced, want none", shown.overlap)
	}
	next := b.ReplaceCA(t)
	replaced := time.Now()
	// Only now beside the other tests: the minute passes while they run,
	// not after them.
	t.Parallel()

	// The file is read at least once a minute: the look that follows the
	// replacement is at most that far away, and overlapPatience is what the
	// fleet service has to show what it found. The overlap starts when that
	// look saw the new CA, by the fleet service's clock, which is the
	// machine's here.
	latest := replaced.Add(time.Minute + overlapPatience)
	for {
		shown := showCA(t, svc)
		if overlap := shown.Overlap; overlap != nil {
			if overlap.NewCA != fingerprintOf(next.Cert) || overlap.OldCA != fingerprintOf(b.CA.Cert) {
				t.Errorf("the overlap names the old CA %s and the new CA %s, want the fingerprints of the former CA, %s, and of the file's, %s", overlap.OldCA, overlap.NewCA, fingerprintOf(b.CA.Cert), fingerprintOf(next.Cert))
			}
			if overlap.StartedAt.After(latest) {
				t.Errorf("the overlap started at %s, %s after the CA was replaced, want within a minute, at the fleet service's next look at its file", overlap.StartedAt, overlap.StartedAt.Sub(replaced))
			}
			return
		}
		if time.Now().After(latest) {
			t.Fatalf("GET /api/v1/ca shows no overlap %s after the CA was replaced, want one within a minute, at the fleet service's next look at its file", time.Since(replaced))
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func TestAnOverlapLastsAsLongAsTheFleetServiceIsStartedWithOrItsSettingSays(t *testing.T) {
	for _, tt := range []struct {
		name string
		// option is the length the fleet service is started with, and setting
		// what FLEETD_CA_OVERLAP holds.
		option  time.Duration
		setting string
		want    time.Duration
	}{
		{"the length it is started with", 2 * time.Hour, "", 2 * time.Hour},
		{"the setting", 0, "90m", 90 * time.Minute},
		{"the length it is started with before the setting", time.Hour, "90m", time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(fleetd.CAOverlapEnv, tt.setting)
			b := fleetdtest.StartBroker(t)
			svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true, CAPollInterval: caPoll, CAOverlap: tt.option})
			overlap := waitForOverlap(t, svc, b.ReplaceCA(t)).Overlap
			if got := overlap.EndsAt.Sub(overlap.StartedAt); got != tt.want {
				t.Errorf("the overlap lasts %s, from %s to %s, want %s", got, overlap.StartedAt, overlap.EndsAt, tt.want)
			}
		})
	}
}

func TestIssuesUnderTheNewCAAndHasTheBrokerAdmitCertificatesUnderEitherCAWhileAnOverlapRuns(t *testing.T) {
	t.Parallel()
	b := fleetdtest.StartBroker(t)
	lists := watchList(t, b)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true, CAPollInterval: caPoll})
	lists.expect(t)
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	lists.expect(t, firstApproved)
	old := b.CA
	if !sameCertificates(lists.cas, old.Cert) {
		t.Fatalf("before the CA is replaced the list holds %d CA certificates as cas, want the one CA", len(lists.cas))
	}
	device := b.Connect(t, firstApproved)
	device.Subscribe(t, "fleet/"+firstApproved)

	next := b.ReplaceCA(t)
	waitForOverlap(t, svc, next)

	// The broker is told both CAs with the devices.
	lists.expect(t, firstApproved)
	if !sameCertificates(lists.cas, next.Cert, old.Cert) {
		t.Fatalf("during the overlap the list holds %d CA certificates as cas, want the new CA and the old one", len(lists.cas))
	}

	// A device approved now gets a certificate under the new CA.
	approve(t, svc, secondApproved)
	lists.expect(t, secondApproved, firstApproved)
	var stored string
	if err := svc.Server.DB().SqlDB.QueryRow(`SELECT certificate FROM enrollment_requests WHERE did = ?`, secondApproved).Scan(&stored); err != nil {
		t.Fatalf("read the certificate of the device approved during the overlap: %v", err)
	}
	enrolled := certificatesIn(t, stored)
	if len(enrolled) != 1 || !verifiesUnder(enrolled[0], next) || verifiesUnder(enrolled[0], old) {
		t.Errorf("the certificate of a device approved during the overlap does not verify under the new CA alone")
	}
	if shown := certificateOf(t, svc, secondApproved); shown.CA != fingerprintOf(next.Cert) {
		t.Errorf("the device approved during the overlap is shown under the CA %q, want the new one, %s", shown.CA, fingerprintOf(next.Cert))
	}

	// So does a device that renews, and it is answered both CAs.
	csr, _ := fleetdtest.SigningRequest(t, firstApproved)
	status, payload := askRenewal(t, device, firstApproved, csr)
	if status != "" {
		t.Fatalf("the renewal request is answered with the status %s and the payload %s, want a certificate", status, payload)
	}
	var answer renewalAnswer
	fleetdtest.Decode(t, []byte(payload), &answer)
	renewed := certificatesIn(t, answer.Certificate)
	if len(renewed) != 1 || !verifiesUnder(renewed[0], next) || verifiesUnder(renewed[0], old) {
		t.Errorf("the certificate of a renewal during the overlap does not verify under the new CA alone")
	}
	if trusted := certificatesIn(t, answer.CACertificates); !sameCertificates(trusted, next.Cert, old.Cert) {
		t.Errorf("the renewal's ca_certificates holds %d certificates, want the new CA and the old one: %s", len(trusted), answer.CACertificates)
	}

	// The broker admits a certificate under either CA.
	for _, tt := range []struct {
		name string
		ca   *pki.KeyPair
		did  string
	}{
		{"the old CA", old, firstApproved},
		{"the new CA", next, secondApproved},
	} {
		cert, err := pki.NewClientCert(tt.ca, time.Now(), tt.did)
		if err != nil {
			t.Fatalf("make a certificate under %s: %v", tt.name, err)
		}
		reason, err := fleetdtest.ConnackReason(b.Addr, b.ClientTLS(cert), listPatience, "under-"+tt.did)
		if err != nil || reason != 0 {
			t.Errorf("a device with a certificate under %s is answered the CONNACK reason 0x%02X (%v), want admitted; the broker's log:\n%s", tt.name, reason, err, b.Log)
		}
	}

	// The broker's own certificate and the fleet service's stay under the
	// old CA.
	conn, err := tls.Dial("tcp", b.Addr, b.ClientTLS(b.ClientCert(t, firstApproved)))
	if err != nil {
		t.Fatalf("the broker's certificate does not verify under the old CA: %v", err)
	}
	served := conn.ConnectionState().PeerCertificates[0]
	_ = conn.Close()
	if served.CheckSignatureFrom(next.Cert) == nil {
		t.Errorf("the broker serves a certificate under the new CA during the overlap, want its own under the old one")
	}
	raw, err := os.ReadFile(b.ClientCertFile)
	if err != nil {
		t.Fatalf("read the fleet service's client certificate: %v", err)
	}
	if own := certificatesIn(t, string(raw)); len(own) != 1 || own[0].CheckSignatureFrom(old.Cert) != nil {
		t.Errorf("the fleet service's client certificate is not under the old CA during the overlap")
	}
}

func TestTellsADeviceUnderTheOldCAToRenewWhenAnOverlapStartsAndWhenItsInventoryArrives(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll})
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	approve(t, svc, secondApproved)
	// Of the two devices one is connected and has reported.
	connected := b.Connect(t, firstApproved)
	connected.Subscribe(t, "fleet/"+firstApproved)
	reportsNow(t, svc, connected, "before the overlap")
	notToldToRenew(t, connected, "without an overlap")
	watch := watchFleetSide(t, b)

	next := b.ReplaceCA(t)
	waitForOverlap(t, svc, next)
	toldToRenew(t, connected, "at the overlap's start")
	// Nothing is sent to the device that is not there.
	deadline := time.Now().Add(time.Second)
	for p := watch.Within(time.Until(deadline)); p != nil; p = watch.Within(time.Until(deadline)) {
		if p.Topic == "fleet/"+secondApproved {
			t.Errorf("at the overlap's start the fleet service sent a message of the type %s to the device that never connected", fleetdtest.UserProperty(p, "2"))
		}
	}

	// That device is told when its inventory arrives, and not again with
	// the one after it: only once a minute has passed.
	late := b.Connect(t, secondApproved)
	late.Subscribe(t, "fleet/"+secondApproved)
	reportsNow(t, svc, late, "after connecting")
	toldToRenew(t, late, "after its first inventory")
	reportsNow(t, svc, late, "a moment later")
	notToldToRenew(t, late, "with an inventory right after it was told")
	clock.Advance(61 * time.Second)
	reportsNow(t, svc, late, "a minute later")
	toldToRenew(t, late, "with an inventory a minute after it was told")

	// A device that renewed is under the new CA, and its inventories bring
	// no word to renew any more.
	csr, _ := fleetdtest.SigningRequest(t, firstApproved)
	if status, payload := askRenewal(t, connected, firstApproved, csr); status != "" {
		t.Fatalf("the renewal request is answered with the status %s and the payload %s, want a certificate", status, payload)
	}
	if shown := certificateOf(t, svc, firstApproved); shown.CA != fingerprintOf(next.Cert) {
		t.Fatalf("the renewed device is shown under the CA %q, want the new one, %s", shown.CA, fingerprintOf(next.Cert))
	}
	reportsNow(t, svc, connected, "after renewing")
	notToldToRenew(t, connected, "after it renewed")
	clock.Advance(61 * time.Second)
	reportsNow(t, svc, connected, "a minute after renewing")
	notToldToRenew(t, connected, "a minute after it renewed")
}

func TestShowsTheOverlapItsEndAndHowManyDevicesAreStillUnderTheOldCABesideTheCACertificates(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll})
	createDeviceType(t, svc)
	old := b.CA
	for _, did := range []string{firstApproved, secondApproved, thirdApproved} {
		approve(t, svc, did)
	}

	// Without an overlap: the CA certificates, and nothing of a replacement.
	if shown := showCA(t, svc); shown.Replacing || shown.Overlap != nil || !sameCertificates(shown.Certificates, old.Cert) {
		t.Fatalf("without an overlap GET /api/v1/ca shows replacing %v, the overlap %s and %d certificates, want false, null and the one CA", shown.Replacing, shown.overlap, len(shown.Certificates))
	}

	// Three devices: one that will renew, one that stays connected and does
	// not, and one that reported long ago and is offline.
	offline := b.Connect(t, thirdApproved)
	reportsNow(t, svc, offline, "long ago")
	clock.Advance(4 * time.Minute)
	renewing := b.Connect(t, firstApproved)
	renewing.Subscribe(t, "fleet/"+firstApproved)
	reportsNow(t, svc, renewing, "now")
	staying := b.Connect(t, secondApproved)
	reportsNow(t, svc, staying, "now")
	for did, want := range map[string]string{firstApproved: "online", secondApproved: "online", thirdApproved: "offline"} {
		if d := showDevice(t, svc, did); d.State != want {
			t.Fatalf("the device %s is %s, want %s", did, d.State, want)
		}
	}

	started := clock.Now()
	next := b.ReplaceCA(t)
	shown := waitForOverlap(t, svc, next)
	if shown.Overlap.DevicesUnderOldCA != 3 {
		t.Errorf("at its start the overlap counts %d devices under the old CA, want all 3", shown.Overlap.DevicesUnderOldCA)
	}

	csr, _ := fleetdtest.SigningRequest(t, firstApproved)
	if status, payload := askRenewal(t, renewing, firstApproved, csr); status != "" {
		t.Fatalf("the renewal request is answered with the status %s and the payload %s, want a certificate", status, payload)
	}
	// A device enrolled during the overlap never was under the old CA.
	approve(t, svc, "76543210fedcba9876543210fedcba98")

	shown = showCA(t, svc)
	if !shown.Replacing || shown.Overlap == nil {
		t.Fatalf("GET /api/v1/ca shows replacing %v and the overlap %s, want the overlap that runs", shown.Replacing, shown.overlap)
	}
	want := shownOverlap{
		StartedAt: started.Truncate(time.Second).UTC(), EndsAt: started.Truncate(time.Second).Add(overlapLength).UTC(),
		OldCA: fingerprintOf(old.Cert), NewCA: fingerprintOf(next.Cert), DevicesUnderOldCA: 2,
	}
	if got := *shown.Overlap; !got.StartedAt.Equal(want.StartedAt) || !got.EndsAt.Equal(want.EndsAt) ||
		got.OldCA != want.OldCA || got.NewCA != want.NewCA || got.DevicesUnderOldCA != want.DevicesUnderOldCA {
		t.Errorf("GET /api/v1/ca shows the overlap %s, want %+v: the connected device that did not renew and the offline one are under the old CA", shown.overlap, want)
	}
	if !sameCertificates(shown.Certificates, next.Cert, old.Cert) {
		t.Errorf("GET /api/v1/ca shows %d certificates during the overlap, want the new CA and the old one", len(shown.Certificates))
	}
	// The times are whole seconds in UTC, as every time the fleet service
	// shows.
	var times struct {
		StartedAt string `json:"started_at"`
		EndsAt    string `json:"ends_at"`
	}
	fleetdtest.Decode(t, []byte(shown.overlap), &times)
	if times.StartedAt != want.StartedAt.Format(time.RFC3339) || times.EndsAt != want.EndsAt.Format(time.RFC3339) {
		t.Errorf("the overlap's times are written %q and %q, want %q and %q", times.StartedAt, times.EndsAt, want.StartedAt.Format(time.RFC3339), want.EndsAt.Format(time.RFC3339))
	}

	// The MCP tool and fleetctl print this answer as it is; any credential
	// may read it.
	userID := svc.CreateLocalUser(t, "reader")
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/ca", svc.CreateToken(t, userID, "audit:read"), nil)
	if status != http.StatusOK || !bytes.Contains(raw, []byte(`"devices_under_old_ca":2`)) {
		t.Errorf("a credential without a permission of the CA's is answered %d %s, want the overlap with 2 devices under the old CA", status, raw)
	}
}

// waitForNoOverlap waits until GET /api/v1/ca shows no overlap, and returns
// what it shows then.
func waitForNoOverlap(t *testing.T, svc *fleetdtest.Service) shownCAs {
	t.Helper()
	deadline := time.Now().Add(overlapPatience)
	for {
		shown := showCA(t, svc)
		if shown.Overlap == nil {
			return shown
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /api/v1/ca still shows the overlap %s %s after its end by the fleet service's clock, want none", shown.overlap, overlapPatience)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// replaceCAUntilASecondBeforeTheEnd replaces the CA under the fleet service,
// waits for the overlap, and moves the clock to one second before the
// overlap's end. It returns the new CA.
func replaceCAUntilASecondBeforeTheEnd(t *testing.T, svc *fleetdtest.Service, b *fleetdtest.Broker, clock *stepClock) *pki.KeyPair {
	t.Helper()
	next := b.ReplaceCA(t)
	overlap := waitForOverlap(t, svc, next).Overlap
	clock.Advance(overlap.EndsAt.Sub(clock.Now().Truncate(time.Second)) - time.Second)
	return next
}

// staysFor fails the test when check returns something within quiet: what
// it names must not happen.
func staysFor(t *testing.T, check func() string) {
	t.Helper()
	for deadline := time.Now().Add(quiet); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if what := check(); what != "" {
			t.Fatal(what)
		}
	}
}

// waitUntil fails the test unless check returns "" within overlapPatience;
// until then it names what is missing.
func waitUntil(t *testing.T, check func() string) {
	t.Helper()
	deadline := time.Now().Add(overlapPatience)
	for {
		what := check()
		if what == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s within %s", what, overlapPatience)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// certManager starts a fake Kubernetes API with the Certificates names and
// the fleet service's Route, whose clock is the test's, and returns it with
// how a fleet service reaches it. The Route is filled under the CA of b's
// files as it is at that moment, as the openshift-routes controller fills it
// from a Secret cert-manager wrote under the CA its Issuer held.
func certManager(t *testing.T, clock *stepClock, b *fleetdtest.Broker, names ...string) (*kubetest.Certificates, *kube.Config) {
	t.Helper()
	return certManagerWithRoute(t, clock, b, routeName, names...)
}

// certManagerWithRoute is certManager with the Route route.
func certManagerWithRoute(t *testing.T, clock *stepClock, b *fleetdtest.Broker, route string, names ...string) (*kubetest.Certificates, *kube.Config) {
	t.Helper()
	api := kubetest.NewCertificates(t, "fleet", clock.Now, names...)
	api.AddRoute(route, func() (string, string) {
		// The fake fills the Route while it answers the fleet service, where
		// the test cannot be failed: a CA that cannot be read leaves the Route
		// without a certificate, which no check takes for one under a CA.
		ca, err := pki.Load(b.CAFile, b.CAKeyFile)
		if err != nil {
			return "", ""
		}
		cert, err := pki.NewServerCert(ca, time.Now(), []string{route + ".apps.example.com"}, nil)
		if err != nil {
			return "", ""
		}
		key, err := cert.KeyPEM()
		if err != nil {
			return "", ""
		}
		return string(cert.CertPEM()), string(key)
	})
	return api, &kube.Config{Host: api.Host, ServiceAccountDir: api.Dir}
}

// routeUnder says whether the Route route of api holds a certificate signed by
// ca.
func routeUnder(api *kubetest.Certificates, route string, ca *pki.KeyPair) bool {
	certs, err := pki.ParseCertificates([]byte(api.RouteCertificate(route)))
	return err == nil && len(certs) > 0 && certs[0].CheckSignatureFrom(ca.Cert) == nil
}

// routeEmptied waits until the fake API has received count updates of the
// Route route, and fails the test unless the last one took the Route's
// certificate and key away and kept the rest of its spec: its host, its
// Service and its termination.
func routeEmptied(t *testing.T, api *kubetest.Certificates, route string, count int) {
	t.Helper()
	var updates []kubetest.RouteUpdate
	waitUntil(t, func() string {
		if updates = api.RouteUpdates(route); len(updates) < count {
			return fmt.Sprintf("the Route %s got %d updates, want %d", route, len(updates), count)
		}
		return ""
	})
	if len(updates) != count {
		t.Fatalf("the Route %s got %d updates, want %d: %+v", route, len(updates), count, updates)
	}
	last := updates[count-1]
	tls := last.TLS()
	if last.Code != http.StatusOK || tls == nil || tls["certificate"] != nil || tls["key"] != nil {
		t.Errorf("the update of the Route %s was answered %d with the tls %v, want accepted and the certificate and the key taken away", route, last.Code, tls)
	}
	if tls["termination"] != "edge" || last.Spec["host"] != route+".apps.example.com" || last.Spec["to"] == nil {
		t.Errorf("the update of the Route %s sent the spec %v, want its host, its Service and its termination kept", route, last.Spec)
	}
}

// updatesOf waits until the fake API has received count status updates of the
// Certificate name, and returns them.
func updatesOf(t *testing.T, api *kubetest.Certificates, name string, count int) []kubetest.StatusUpdate {
	t.Helper()
	var updates []kubetest.StatusUpdate
	waitUntil(t, func() string {
		if updates = api.Updates(name); len(updates) < count {
			return fmt.Sprintf("the Certificate %s got %d status updates, want %d", name, len(updates), count)
		}
		return ""
	})
	if len(updates) != count {
		t.Fatalf("the Certificate %s got %d status updates, want %d: %+v", name, len(updates), count, updates)
	}
	return updates
}

// readAgain waits until the fake API has been asked for the Certificate name
// more often than before times.
func readAgain(t *testing.T, api *kubetest.Certificates, name string, before int) {
	t.Helper()
	waitUntil(t, func() string {
		if api.Reads(name) <= before {
			return "the Certificate " + name + " was not read again"
		}
		return ""
	})
}

// asksToIssue fails the test unless the status update is what `cmctl renew`
// sends: the condition Issuing "True" with the reason ManuallyTriggered, for
// the Certificate's generation and with the time it was set, beside the
// conditions the Certificate had.
func asksToIssue(t *testing.T, api *kubetest.Certificates, name string, update kubetest.StatusUpdate) {
	t.Helper()
	issuing, ok := update.Condition("Issuing")
	if !ok || issuing.Status != "True" || issuing.Reason != "ManuallyTriggered" || issuing.Message != "Certificate re-issuance manually triggered" {
		t.Errorf("the status update of %s carries the condition Issuing %+v, want it True with the reason ManuallyTriggered and cmctl's message", name, issuing)
	}
	if issuing.ObservedGeneration != api.Generation {
		t.Errorf("the condition Issuing of %s observed the generation %d, want the Certificate's, %d", name, issuing.ObservedGeneration, api.Generation)
	}
	if _, err := time.Parse(time.RFC3339, issuing.LastTransitionTime); err != nil {
		t.Errorf("the condition Issuing of %s has the lastTransitionTime %q, want an RFC 3339 time", name, issuing.LastTransitionTime)
	}
	if ready, ok := update.Condition("Ready"); !ok || ready.Status != "True" || len(update.Conditions) != 2 {
		t.Errorf("the status update of %s carries the conditions %+v, want Issuing beside the Ready the Certificate had", name, update.Conditions)
	}
}

func TestStopsTrustingTheOldCAWhenTheOverlapEndsAndHasTheBrokerCloseAndRefuseWhatIsUnderIt(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	log := b.FollowLog(t)
	lists := watchList(t, b)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll})
	lists.expect(t)
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	lists.expect(t, firstApproved)
	old := b.CA
	// A device that stays under the old CA through the overlap, connected.
	b.Connect(t, firstApproved)

	next := b.ReplaceCA(t)
	shown := waitForOverlap(t, svc, next)
	lists.expect(t, firstApproved)
	// A device enrolled during the overlap is under the new CA.
	approve(t, svc, secondApproved)
	lists.expect(t, secondApproved, firstApproved)
	underNew := func(did string) *pki.KeyPair {
		t.Helper()
		cert, err := pki.NewClientCert(next, time.Now(), did)
		if err != nil {
			t.Fatalf("make a certificate under the new CA: %v", err)
		}
		return cert
	}
	renewing := b.ConnectWith(t, underNew(secondApproved))
	renewing.Subscribe(t, "fleet/"+secondApproved)

	// A second before its end the overlap runs as before, and counts the
	// device under the old CA.
	clock.Advance(shown.Overlap.EndsAt.Sub(clock.Now().Truncate(time.Second)) - time.Second)
	staysFor(t, func() string {
		if still := showCA(t, svc); still.Overlap == nil || !still.Replacing || still.Overlap.DevicesUnderOldCA != 1 || !sameCertificates(still.Certificates, next.Cert, old.Cert) {
			return "a second before the overlap's end GET /api/v1/ca shows the overlap " + still.overlap + ", want the overlap with one device under the old CA and both CAs"
		}
		return ""
	})

	// Past the end, within the next look at the clock: the overlap is over
	// and the new CA is the only one.
	clock.Advance(2 * time.Second)
	if ended := waitForNoOverlap(t, svc); ended.Replacing || !sameCertificates(ended.Certificates, next.Cert) {
		t.Errorf("after the overlap's end GET /api/v1/ca shows replacing %v and %d certificates, want false and the new CA alone", ended.Replacing, len(ended.Certificates))
	}
	line := log.Wait(t, overlapPatience, map[string]any{"event": "ca-overlap-ended"})
	if line["old_ca"] != fingerprintOf(old.Cert) || line["new_ca"] != fingerprintOf(next.Cert) {
		t.Errorf("the end of the overlap is logged as %v, want the old CA %s and the new CA %s", line, fingerprintOf(old.Cert), fingerprintOf(next.Cert))
	}
	lists.expect(t, secondApproved, firstApproved)
	if !sameCertificates(lists.cas, next.Cert) {
		t.Fatalf("after the overlap's end the list holds %d CA certificates as cas, want the new CA alone", len(lists.cas))
	}

	// The broker closes the connection of the device under the old CA, and
	// refuses it from then on; a device under the new CA is admitted.
	closed := b.Log.Wait(t, overlapPatience, map[string]any{"event": "disconnected", "did": firstApproved, "reason": "untrusted"})
	if closed["level"] != "warn" {
		t.Errorf("the broker logged the closed connection as %v, want a warning", closed)
	}
	reason, err := fleetdtest.ConnackReason(b.Addr, b.ClientTLS(b.ClientCert(t, firstApproved)), listPatience, "left-under-the-old-ca")
	if err != nil || reason != 0x87 {
		t.Errorf("a device with a certificate under the old CA is answered the CONNACK reason 0x%02X (%v) after the overlap, want 0x87, Not authorized", reason, err)
	}
	b.Log.Wait(t, overlapPatience, map[string]any{"event": "refused", "common_name": firstApproved, "reason": "untrusted"})
	if reason, err := fleetdtest.ConnackReason(b.Addr, b.ClientTLS(underNew(secondApproved)), listPatience, "under-the-new-ca"); err != nil || reason != 0 {
		t.Errorf("a device with a certificate under the new CA is answered the CONNACK reason 0x%02X (%v) after the overlap, want admitted", reason, err)
	}
	if lines := b.Log.With(map[string]any{"event": "disconnected", "did": secondApproved, "reason": "untrusted"}); len(lines) != 0 {
		t.Errorf("the broker closed the connection of the device under the new CA: %v", lines)
	}

	// A renewal is answered the new CA alone.
	csr, _ := fleetdtest.SigningRequest(t, secondApproved)
	status, payload := askRenewal(t, renewing, secondApproved, csr)
	if status != "" {
		t.Fatalf("the renewal request is answered with the status %s and the payload %s, want a certificate", status, payload)
	}
	var answer renewalAnswer
	fleetdtest.Decode(t, []byte(payload), &answer)
	if trusted := certificatesIn(t, answer.CACertificates); !sameCertificates(trusted, next.Cert) {
		t.Errorf("after the overlap the renewal's ca_certificates holds %d certificates, want the new CA alone: %s", len(trusted), answer.CACertificates)
	}

	// The fleet service's own connection is not closed, though its
	// certificate is under the old CA until it is issued anew: it goes on
	// telling the broker of its devices.
	approve(t, svc, thirdApproved)
	listed := listedDevices(t, svc)
	lists.expect(t, listed...)
	if lines := b.Log.With(map[string]any{"event": "disconnected", "common_name": "fleet-service", "reason": "untrusted"}); len(lines) != 0 {
		t.Errorf("the broker closed a connection of the fleet service: %v", lines)
	}

	// Nothing replaces a CA locally, and nobody is asked to issue anything.
	for _, event := range []string{"server-certificate-renewal-asked", "server-certificates-not-renewed", "server-certificates-renewed"} {
		if lines := log.With(map[string]any{"event": event}); len(lines) != 0 {
			t.Errorf("a fleet service without cert-manager logged %v", lines)
		}
	}
}

func TestHasTheBrokerAdmitTheCAItRecordedUntilItHasSeenThatItsFileHoldsAnother(t *testing.T) {
	t.Parallel()
	b := fleetdtest.StartBroker(t)
	lists := watchList(t, b)
	// The fleet service looks at its CA file when it starts, and not again
	// while this test runs.
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true, CAPollInterval: time.Hour})
	lists.expect(t)
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	lists.expect(t, firstApproved)
	old := b.CA
	device := b.Connect(t, firstApproved)

	// The file holds a new CA, and a list is published before the fleet
	// service has seen that and started the overlap: it names the CA every
	// device is under beside the file's, and the broker closes no connection.
	// The list is due for a device that was issued no certificate: issuing
	// one would have the fleet service look at its file.
	next := b.ReplaceCA(t)
	if _, err := svc.Server.Fleets().AddDevice(context.Background(), fleets.Device{DID: secondApproved, DeviceType: "demo-a"}); err != nil {
		t.Fatalf("add a device without a certificate: %v", err)
	}
	lists.expect(t, secondApproved, firstApproved)
	if !sameCertificates(lists.cas, next.Cert, old.Cert) {
		t.Fatalf("before the fleet service saw the new CA the list holds %d CA certificates as cas, want the file's and the one it recorded", len(lists.cas))
	}
	if shown := showCA(t, svc); shown.Overlap != nil {
		t.Fatalf("GET /api/v1/ca shows the overlap %s, want none before the fleet service looked at its file again", shown.overlap)
	}
	reportsNow(t, svc, device, "after the list")
	if lines := b.Log.With(map[string]any{"event": "disconnected", "reason": "untrusted"}); len(lines) != 0 {
		t.Errorf("the broker closed connections for their CA before any overlap ended: %v", lines)
	}
	reason, err := fleetdtest.ConnackReason(b.Addr, b.ClientTLS(b.ClientCert(t, firstApproved)), listPatience, "under-the-recorded-ca")
	if err != nil || reason != 0 {
		t.Errorf("a device under the recorded CA is answered the CONNACK reason 0x%02X (%v) before the overlap started, want admitted", reason, err)
	}
}

func TestAsksCertManagerToIssueTheBrokersCertificateAndItsOwnAnewWhenTheOverlapEnds(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	log := b.FollowLog(t)
	// The CA's own Certificate is in the namespace too, and is none of the
	// fleet service's to touch.
	api, reach := certManager(t, clock, b, append([]string{"fleetd-ca"}, serverCertificates...)...)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll, Kube: reach})

	// Nothing is asked while the overlap runs, up to its last second.
	old := b.CA
	next := replaceCAUntilASecondBeforeTheEnd(t, svc, b, clock)
	staysFor(t, func() string {
		for _, name := range append([]string{"fleetd-ca"}, serverCertificates...) {
			if reads, updates := api.Reads(name), api.Updates(name); reads != 0 || len(updates) != 0 {
				return fmt.Sprintf("before the overlap's end the Certificate %s was read %d times and its status updated %d times, want neither", name, reads, len(updates))
			}
		}
		if reads := api.RouteReads(routeName); reads != 0 {
			return fmt.Sprintf("before the overlap's end the Route was read %d times, want never", reads)
		}
		return ""
	})
	if !routeUnder(api, routeName, old) {
		t.Fatal("the Route's certificate is not under the old CA before the overlap ended")
	}

	// At the end each Certificate is asked for once, as cmctl renew does.
	clock.Advance(2 * time.Second)
	waitForNoOverlap(t, svc)
	for _, name := range serverCertificates {
		update := updatesOf(t, api, name, 1)[0]
		if update.Code != http.StatusOK {
			t.Fatalf("the status update of %s was answered %d, want accepted", name, update.Code)
		}
		asksToIssue(t, api, name, update)
		asked := log.Wait(t, overlapPatience, map[string]any{"event": "server-certificate-renewal-asked", "certificate": name})
		if asked["ca"] != fingerprintOf(next.Cert) {
			t.Errorf("the fleet service logged %v, want the new CA %s the Certificate is to be under", asked, fingerprintOf(next.Cert))
		}
	}

	// The Route keeps its certificate under the old CA: the openshift-routes
	// controller fills a Route anew only when it holds no valid certificate.
	if updates := api.RouteUpdates(routeName); len(updates) != 0 {
		t.Fatalf("the Route was updated %d times while its Certificate was not issued since the new CA, want never", len(updates))
	}

	// cert-manager issues them. At its next look, a minute later, the fleet
	// service finds each issued since the new CA, and takes the Route's
	// certificate and key away, for the controller to fill it from the
	// Certificate issued anew.
	reads := map[string]int{}
	for _, name := range serverCertificates {
		reads[name] = api.Reads(name)
	}
	clock.Advance(askAgain)
	for _, name := range serverCertificates {
		readAgain(t, api, name, reads[name])
	}
	routeEmptied(t, api, routeName, 1)
	emptied := log.Wait(t, overlapPatience, map[string]any{"event": "route-certificate-emptied", "route": routeName})
	if emptied["ca"] != fingerprintOf(next.Cert) || emptied["level"] != "info" {
		t.Errorf("the fleet service logged %v, want an info line with the new CA %s the Route is to be under", emptied, fingerprintOf(next.Cert))
	}
	if !routeUnder(api, routeName, next) {
		t.Fatal("the controller did not fill the Route under the new CA")
	}
	if lines := log.With(map[string]any{"event": "server-certificates-renewed"}); len(lines) != 0 {
		t.Errorf("the fleet service logged %v before it saw the Route filled anew", lines)
	}

	// At the look after, the Route is under the new CA, and nothing more is
	// asked.
	routeReads := api.RouteReads(routeName)
	clock.Advance(askAgain)
	waitUntil(t, func() string {
		if api.RouteReads(routeName) <= routeReads {
			return "the Route was not read again"
		}
		return ""
	})
	renewed := log.Wait(t, overlapPatience, map[string]any{"event": "server-certificates-renewed"})
	if renewed["ca"] != fingerprintOf(next.Cert) {
		t.Errorf("the fleet service logged %v, want the new CA %s", renewed, fingerprintOf(next.Cert))
	}
	for _, name := range serverCertificates {
		reads[name] = api.Reads(name)
	}
	routeReads = api.RouteReads(routeName)
	clock.Advance(askAgain)
	staysFor(t, func() string {
		for _, name := range serverCertificates {
			if got := api.Reads(name); got != reads[name] {
				return "the Certificate " + name + " was read again after every Certificate was found under the new CA"
			}
		}
		if api.RouteReads(routeName) != routeReads || len(api.RouteUpdates(routeName)) != 1 {
			return "the Route was read or updated again after it was found under the new CA"
		}
		return ""
	})
	for _, name := range serverCertificates {
		if updates := api.Updates(name); len(updates) != 1 {
			t.Errorf("the status of %s was updated %d times, want once", name, len(updates))
		}
	}
	if reads, updates := api.Reads("fleetd-ca"), api.Updates("fleetd-ca"); reads != 0 || len(updates) != 0 {
		t.Errorf("the CA's own Certificate was read %d times and its status updated %d times, want neither", reads, len(updates))
	}
	if unexpected := api.Unexpected(); len(unexpected) != 0 {
		t.Errorf("the Kubernetes API got requests other than a read of a Certificate, an update of its status and a read and an update of the Route: %v", unexpected)
	}
	if lines := log.With(map[string]any{"event": "server-certificates-not-renewed"}); len(lines) != 0 {
		t.Errorf("the fleet service logged %v though cert-manager issued at once", lines)
	}
}

// A broker that is started again during an overlap reads the new CA alone
// from its file and knows the old one from no list yet, so it refuses the
// fleet service, whose client certificate is under the old CA. The fleet
// service then has cert-manager issue that one Certificate anew, and with it
// is admitted and tells the broker both CAs again.
func TestHasItsClientCertificateIssuedAnewWhenABrokerStartedAgainDuringAnOverlapRefusesIt(t *testing.T) {
	t.Parallel()
	const brokers, own = "fleetd-broker", "fleetd-broker-client"
	b := fleetdtest.StartBroker(t)
	log := b.FollowLog(t)
	api := kubetest.NewCertificates(t, "fleet", nil, "fleetd-ca", brokers, own)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{
		Broker: b, NoNudges: true, CAPollInterval: caPoll, BrokerRetryCap: time.Second,
		Kube: &kube.Config{Host: api.Host, ServiceAccountDir: api.Dir},
	})
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	watchList(t, b).expect(t, firstApproved)
	old := b.CA
	next := b.ReplaceCA(t)
	waitForOverlap(t, svc, next)
	approve(t, svc, secondApproved)

	// While the broker it knows admits it, the fleet service asks nothing.
	staysFor(t, func() string {
		if reads, updates := api.Reads(own), api.Updates(own); reads != 0 || len(updates) != 0 {
			return fmt.Sprintf("before the broker refused the fleet service the Certificate %s was read %d times and its status updated %d times, want neither", own, reads, len(updates))
		}
		return ""
	})

	b.Stop(t)
	b.Start(t)

	// Refused, it asks for its own certificate as cmctl renew does, under the
	// new CA, and not for the broker's, which the devices under the old CA
	// verify the broker by.
	update := updatesOf(t, api, own, 1)[0]
	if update.Code != http.StatusOK {
		t.Fatalf("the status update of %s was answered %d, want accepted", own, update.Code)
	}
	asksToIssue(t, api, own, update)
	asked := log.Wait(t, overlapPatience, map[string]any{"event": "server-certificate-renewal-asked", "certificate": own})
	if asked["ca"] != fingerprintOf(next.Cert) {
		t.Errorf("the fleet service logged %v, want the new CA %s the Certificate is to be under", asked, fingerprintOf(next.Cert))
	}

	// cert-manager writes the certificate, and the fleet service is admitted
	// with it: the broker admits the devices under either CA again.
	b.ReissueClientCertificate(t, next)
	for _, tt := range []struct {
		name string
		ca   *pki.KeyPair
		did  string
	}{
		{"the old CA", old, firstApproved},
		{"the new CA", next, secondApproved},
	} {
		cert, err := pki.NewClientCert(tt.ca, time.Now(), tt.did)
		if err != nil {
			t.Fatalf("make a certificate under %s: %v", tt.name, err)
		}
		waitUntil(t, func() string {
			// The broker's own certificate is still under the old CA, which
			// is the one this client verifies it by.
			reason, err := fleetdtest.ConnackReason(b.Addr, b.ClientTLS(cert), listPatience, "under-"+tt.did)
			if err != nil || reason != 0 {
				return fmt.Sprintf("a device with a certificate under %s is answered the CONNACK reason 0x%02X (%v) by the broker that was started again, want admitted", tt.name, reason, err)
			}
			return ""
		})
	}

	for _, name := range []string{"fleetd-ca", brokers} {
		if reads, updates := api.Reads(name), api.Updates(name); reads != 0 || len(updates) != 0 {
			t.Errorf("the Certificate %s was read %d times and its status updated %d times during the overlap, want neither", name, reads, len(updates))
		}
	}
	if updates := api.Updates(own); len(updates) != 1 {
		t.Errorf("the status of %s was updated %d times, want once", own, len(updates))
	}
	if unexpected := api.Unexpected(); len(unexpected) != 0 {
		t.Errorf("the Kubernetes API got requests other than a read of a Certificate and an update of its status: %v", unexpected)
	}
}

func TestAsksForTheCertificatesItIsStartedWithOrItsSettingNamesWhenTheOverlapEnds(t *testing.T) {
	for _, tt := range []struct {
		name string
		// option is the names the fleet service is started with, setting
		// what FLEETD_SERVER_CERTIFICATES holds, and route what FLEETD_ROUTE
		// holds. The Certificate of the Route is asked for whatever the names.
		option  []string
		setting string
		route   string
		want    []string
	}{
		{"the names it is started with", []string{"edge"}, "", "", []string{"edge", "fleetd-cert"}},
		{"the setting", nil, " edge , fleetd-broker,", "", []string{"edge", "fleetd-broker", "fleetd-cert"}},
		{"the names it is started with before the setting", []string{"fleetd-broker-client"}, "edge", "", []string{"fleetd-broker-client", "fleetd-cert"}},
		{"the Route its setting names", nil, "", " front ", []string{"fleetd-broker", "fleetd-broker-client", "front-cert"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(fleetd.ServerCertificatesEnv, tt.setting)
			t.Setenv(fleetd.RouteEnv, tt.route)
			clock := newStepClock()
			b := fleetdtest.StartBroker(t)
			all := append([]string{"edge", "front-cert"}, serverCertificates...)
			route := cmp.Or(strings.TrimSpace(tt.route), routeName)
			api, reach := certManagerWithRoute(t, clock, b, route, all...)
			svc := fleetdtest.StartWith(t, fleetdtest.Config{
				Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll, Kube: reach, ServerCertificates: tt.option,
			})
			replaceCAUntilASecondBeforeTheEnd(t, svc, b, clock)
			clock.Advance(2 * time.Second)
			waitForNoOverlap(t, svc)
			for _, name := range tt.want {
				updatesOf(t, api, name, 1)
			}
			for _, name := range all {
				if !slices.Contains(tt.want, name) && (api.Reads(name) != 0 || len(api.Updates(name)) != 0) {
					t.Errorf("the Certificate %s was asked for, want only %v", name, tt.want)
				}
			}
		})
	}
}

func TestEndsTheOverlapAndAsksAgainEveryMinuteWhileCertManagerCannotBeAsked(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	log := b.FollowLog(t)
	lists := watchList(t, b)
	api, reach := certManager(t, clock, b, serverCertificates...)
	api.Refuse(2)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll, Kube: reach})
	lists.expect(t)
	old := b.CA

	next := replaceCAUntilASecondBeforeTheEnd(t, svc, b, clock)
	lists.expect(t)
	if !sameCertificates(lists.cas, next.Cert, old.Cert) {
		t.Fatalf("during the overlap the list holds %d CA certificates as cas, want the new CA and the old one", len(lists.cas))
	}
	clock.Advance(2 * time.Second)
	ended := clock.Now()

	// The overlap ends all the same: the broker is told the new CA alone.
	if shown := waitForNoOverlap(t, svc); shown.Replacing || !sameCertificates(shown.Certificates, next.Cert) {
		t.Errorf("after the overlap's end GET /api/v1/ca shows replacing %v and %d certificates, want false and the new CA alone", shown.Replacing, len(shown.Certificates))
	}
	lists.expect(t)
	if !sameCertificates(lists.cas, next.Cert) {
		t.Fatalf("after the overlap's end the list holds %d CA certificates as cas, want the new CA alone", len(lists.cas))
	}

	// The first two attempts are refused, each logged with the Certificate's
	// name; the next attempt is a minute after the one before, by the fleet
	// service's clock, and not earlier.
	notRenewed := func(name string, count int) {
		t.Helper()
		var lines []map[string]any
		waitUntil(t, func() string {
			if lines = log.With(map[string]any{"event": "server-certificates-not-renewed", "certificate": name}); len(lines) < count {
				return fmt.Sprintf("the log holds %d lines server-certificates-not-renewed for %s, want %d", len(lines), name, count)
			}
			return ""
		})
		if len(lines) != count {
			t.Fatalf("the log holds %d lines server-certificates-not-renewed for %s, want %d: %v", len(lines), name, count, lines)
		}
		if last := lines[count-1]; last["level"] != "warning" || last["error"] == nil || last["error"] == "" {
			t.Errorf("the line %v, want a warning with the error", last)
		}
	}
	for attempt := 1; attempt <= 3; attempt++ {
		for _, name := range serverCertificates {
			update := updatesOf(t, api, name, attempt)[attempt-1]
			asksToIssue(t, api, name, update)
			if want := ended.Add(time.Duration(attempt-1) * askAgain); !update.At.Equal(want) {
				t.Errorf("attempt %d for %s was made at %s by the fleet service's clock, want at %s: a minute after the one before", attempt, name, update.At, want)
			}
			if attempt < 3 {
				if update.Code != http.StatusServiceUnavailable {
					t.Fatalf("attempt %d for %s was answered %d, want the 503 of this test", attempt, name, update.Code)
				}
				notRenewed(name, attempt)
			} else if update.Code != http.StatusOK {
				t.Fatalf("attempt %d for %s was answered %d, want accepted", attempt, name, update.Code)
			}
		}
		if attempt == 3 {
			break
		}
		clock.Advance(askAgain - time.Second)
		staysFor(t, func() string {
			for _, name := range serverCertificates {
				if got := len(api.Updates(name)); got != attempt {
					return fmt.Sprintf("the fleet service asked for %s %d times within a minute of attempt %d, want once a minute", name, got, attempt)
				}
			}
			return ""
		})
		clock.Advance(time.Second)
	}

	// Once cert-manager took the request and issued, the Route is filled
	// anew, and nothing more is asked and nothing more is logged.
	clock.Advance(askAgain)
	routeEmptied(t, api, routeName, 1)
	clock.Advance(askAgain)
	log.Wait(t, overlapPatience, map[string]any{"event": "server-certificates-renewed"})
	for _, name := range serverCertificates {
		if updates := api.Updates(name); len(updates) != 3 {
			t.Errorf("the status of %s was updated %d times, want three: two refused and one accepted", name, len(updates))
		}
		notRenewed(name, 2)
	}
}

func TestAsksCertManagerAgainEveryMinuteWhileACertificateIsNotIssuedSinceTheNewCA(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	log := b.FollowLog(t)
	api, reach := certManager(t, clock, b, serverCertificates...)
	// cert-manager takes the request and issues nothing.
	api.Hold(true)
	cfg := fleetdtest.Config{Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll, Kube: reach}
	svc := fleetdtest.StartWith(t, cfg)

	replaceCAUntilASecondBeforeTheEnd(t, svc, b, clock)
	clock.Advance(2 * time.Second)
	waitForNoOverlap(t, svc)
	first := map[string]kubetest.StatusUpdate{}
	for _, name := range serverCertificates {
		first[name] = updatesOf(t, api, name, 1)[0]
	}
	if lines := log.With(map[string]any{"event": "server-certificates-not-renewed"}); len(lines) != 0 {
		t.Errorf("the fleet service logged %v right after cert-manager took its requests", lines)
	}

	// A minute later nothing was issued: it says so and asks again, with the
	// condition as it was set.
	clock.Advance(askAgain)
	for _, name := range serverCertificates {
		second := updatesOf(t, api, name, 2)[1]
		asksToIssue(t, api, name, second)
		was, _ := first[name].Condition("Issuing")
		if now, _ := second.Condition("Issuing"); now.LastTransitionTime != was.LastTransitionTime {
			t.Errorf("asked again, the condition Issuing of %s has the lastTransitionTime %s, want the one it was set with, %s", name, now.LastTransitionTime, was.LastTransitionTime)
		}
		line := log.Wait(t, overlapPatience, map[string]any{"event": "server-certificates-not-renewed", "certificate": name})
		if line["level"] != "warning" {
			t.Errorf("the line %v, want a warning", line)
		}
	}

	// The Route keeps its certificate until its Certificate is issued: filled
	// anew before, it would be filled under the old CA again.
	if updates := api.RouteUpdates(routeName); len(updates) != 0 {
		t.Errorf("the Route was updated %d times while cert-manager issued nothing, want never", len(updates))
	}

	// What is left to ask is in the database: a fleet service started again
	// goes on asking, and stops once cert-manager issued and the Route was
	// filled anew.
	svc.Stop(t)
	api.Hold(false)
	cfg.Dir, cfg.AdminToken = svc.Dir, svc.AdminToken
	fleetdtest.StartWith(t, cfg)
	for _, name := range serverCertificates {
		updatesOf(t, api, name, 3)
	}
	clock.Advance(askAgain)
	routeEmptied(t, api, routeName, 1)
	clock.Advance(askAgain)
	log.Wait(t, overlapPatience, map[string]any{"event": "server-certificates-renewed"})
	for _, name := range serverCertificates {
		if updates := api.Updates(name); len(updates) != 3 {
			t.Errorf("the status of %s was updated %d times, want three: none after cert-manager issued", name, len(updates))
		}
	}
}

func TestLooksAtItsCAFileAtOnceWhenItIssuesAfterTheFileWasReplacedAndAnswersBothCAs(t *testing.T) {
	t.Parallel()
	b := fleetdtest.StartBroker(t)
	log := b.FollowLog(t)
	// The fleet service reads its CA file at its start and not again for an
	// hour: what it sees of the file in between, it sees because it issued.
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true, CAPollInterval: time.Hour})
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	device := b.Connect(t, firstApproved)
	device.Subscribe(t, "fleet/"+firstApproved)

	next := b.ReplaceCA(t)
	csr, _ := fleetdtest.SigningRequest(t, firstApproved)
	status, payload := askRenewal(t, device, firstApproved, csr)
	if status != "" {
		t.Fatalf("the renewal request is answered with the status %s and the payload %s, want a certificate", status, payload)
	}
	var answer renewalAnswer
	fleetdtest.Decode(t, []byte(payload), &answer)
	if issued := certificatesIn(t, answer.Certificate); len(issued) != 1 || !verifiesUnder(issued[0], next) {
		t.Errorf("the certificate of the renewal does not verify under the new CA: %s", answer.Certificate)
	}
	// The broker's own certificate is under the old CA still: a device that
	// was answered the new one alone could not connect.
	if trusted := certificatesIn(t, answer.CACertificates); !sameCertificates(trusted, next.Cert, b.CA.Cert) {
		t.Errorf("ca_certificates holds %d certificates, want the new CA and the old one: %s", len(trusted), answer.CACertificates)
	}
	shown := showCA(t, svc)
	if shown.Overlap == nil || shown.Overlap.OldCA != fingerprintOf(b.CA.Cert) || shown.Overlap.NewCA != fingerprintOf(next.Cert) {
		t.Errorf("once the renewal is answered GET /api/v1/ca shows the overlap %s, want one from %s to %s", shown.overlap, fingerprintOf(b.CA.Cert), fingerprintOf(next.Cert))
	}
	if got := certificateOf(t, svc, firstApproved); got.CA != fingerprintOf(next.Cert) {
		t.Errorf("the renewed device is shown under the CA %q, want the new one, %s", got.CA, fingerprintOf(next.Cert))
	}
	if lines := log.With(map[string]any{"event": "ca-overlap-started"}); len(lines) != 1 {
		t.Errorf("the fleet service logged %d lines ca-overlap-started, want one: %v", len(lines), lines)
	}

	// An approval finds a replaced file in the same way.
	svc.Stop(t)
	b2 := fleetdtest.StartBroker(t)
	svc = fleetdtest.StartWith(t, fleetdtest.Config{Broker: b2, NoNudges: true, CAPollInterval: time.Hour})
	createDeviceType(t, svc)
	next = b2.ReplaceCA(t)
	approve(t, svc, secondApproved)
	shown = showCA(t, svc)
	if shown.Overlap == nil || shown.Overlap.OldCA != fingerprintOf(b2.CA.Cert) || shown.Overlap.NewCA != fingerprintOf(next.Cert) {
		t.Errorf("once the approval is answered GET /api/v1/ca shows the overlap %s, want one from %s to %s", shown.overlap, fingerprintOf(b2.CA.Cert), fingerprintOf(next.Cert))
	}
	if got := certificateOf(t, svc, secondApproved); got.CA != fingerprintOf(next.Cert) {
		t.Errorf("the approved device is shown under the CA %q, want the new one, %s", got.CA, fingerprintOf(next.Cert))
	}
}

// enrollmentOutcome asks for the outcome of the enrollment request of did as
// the device does, with a request signed by key at the machine's time, fails
// the test unless it is answered 200, and returns the certificate and the CA
// certificates of the answer.
func enrollmentOutcome(t *testing.T, svc *fleetdtest.Service, key *ecdsa.PrivateKey, did string) (certificate, caCertificates string) {
	t.Helper()
	stamp := time.Now().UTC().Format(time.RFC3339)
	digest := sha256.Sum256([]byte("GET /enroll/requests/" + did + "\n" + stamp))
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatalf("sign the request for the outcome: %v", err)
	}
	req, err := http.NewRequest(http.MethodGet, svc.URL+"/enroll/requests/"+did, nil)
	if err != nil {
		t.Fatalf("make the request for the outcome: %v", err)
	}
	req.Header.Set("X-Fleet-Timestamp", stamp)
	req.Header.Set("X-Fleet-Signature", base64.StdEncoding.EncodeToString(sig))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET the outcome of %s: %v", did, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the outcome of %s: %v", did, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the outcome of %s is answered %d, want 200: %s", did, resp.StatusCode, raw)
	}
	var answer struct {
		Certificate    string `json:"certificate"`
		CACertificates string `json:"ca_certificates"`
	}
	fleetdtest.Decode(t, raw, &answer)
	return answer.Certificate, answer.CACertificates
}

func TestLooksAtItsCAFileAtOnceWhenADeviceApprovedBeforeTheFileWasReplacedAsksForItsOutcome(t *testing.T) {
	t.Parallel()
	b := fleetdtest.StartBroker(t)
	log := b.FollowLog(t)
	// The fleet service reads its CA file at its start and not again for an
	// hour: what it sees of the file in between, it sees because it was asked.
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true, CAPollInterval: time.Hour})
	createDeviceType(t, svc)
	var issued struct {
		Items []struct {
			Token string `json:"token"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodPost, "/api/v1/enrollment-tokens", map[string]any{}, http.StatusCreated), &issued)
	if len(issued.Items) != 1 {
		t.Fatalf("issued %d enrollment tokens, want 1", len(issued.Items))
	}
	csr, key := fleetdtest.SigningRequest(t, firstApproved)
	if status, raw := svc.Do(t, http.MethodPost, "/enroll/requests", "", map[string]string{
		"token": issued.Items[0].Token, "did": firstApproved, "device_type": "demo-a", "architecture": "aarch64", "csr": csr,
	}); status != http.StatusAccepted {
		t.Fatalf("the enrollment request is answered %d, want 202: %s", status, raw)
	}
	mustDo(t, svc, http.MethodPost, "/api/v1/enrollments/"+firstApproved+"/approve", nil, http.StatusOK)

	// The device was approved under the CA the broker's certificate is under,
	// and reads the outcome only once the file holds another.
	next := b.ReplaceCA(t)
	certificate, cas := enrollmentOutcome(t, svc, key, firstApproved)
	if own := certificatesIn(t, certificate); len(own) != 1 || !verifiesUnder(own[0], b.CA) {
		t.Errorf("the certificate of the outcome does not verify under the CA it was approved under: %s", certificate)
	}
	// With the new CA alone the device could verify neither the broker nor
	// be told to renew: it would never connect.
	if trusted := certificatesIn(t, cas); !sameCertificates(trusted, next.Cert, b.CA.Cert) {
		t.Errorf("ca_certificates holds %d certificates, want the new CA and the old one: %s", len(trusted), cas)
	}
	shown := showCA(t, svc)
	if shown.Overlap == nil || shown.Overlap.OldCA != fingerprintOf(b.CA.Cert) || shown.Overlap.NewCA != fingerprintOf(next.Cert) {
		t.Errorf("once the outcome is answered GET /api/v1/ca shows the overlap %s, want one from %s to %s", shown.overlap, fingerprintOf(b.CA.Cert), fingerprintOf(next.Cert))
	}
	if lines := log.With(map[string]any{"event": "ca-overlap-started"}); len(lines) != 1 {
		t.Errorf("the fleet service logged %d lines ca-overlap-started, want one: %v", len(lines), lines)
	}
	// A second request finds the file seen and starts nothing more.
	if _, again := enrollmentOutcome(t, svc, key, firstApproved); again != cas {
		t.Errorf("the outcome asked for again answers the CA certificates %s, want the same as before: %s", again, cas)
	}
	if lines := log.With(map[string]any{"event": "ca-overlap-started"}); len(lines) != 1 {
		t.Errorf("after a second request the fleet service logged %d lines ca-overlap-started, want one: %v", len(lines), lines)
	}
}

func TestTellsTheDevicesUnderTheOldCAToRenewWhenItConnectsToTheBrokerWhileAnOverlapRuns(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	cfg := fleetdtest.Config{Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll}
	svc := fleetdtest.StartWith(t, cfg)
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	device := b.Connect(t, firstApproved)
	device.Subscribe(t, "fleet/"+firstApproved)
	reportsNow(t, svc, device, "before the overlap")

	// The CA is replaced while no fleet service runs: the one that starts
	// finds the overlap with its first look at the file, before it is
	// connected to the broker. The device stays connected and sends nothing.
	svc.Stop(t)
	next := b.ReplaceCA(t)
	cfg.Dir, cfg.AdminToken = svc.Dir, svc.AdminToken
	svc = fleetdtest.StartWith(t, cfg)
	waitForOverlap(t, svc, next)
	toldToRenew(t, device, "once the fleet service that found the overlap at its start is connected,")
	notToldToRenew(t, device, "a moment after it was told")
}

func TestAsksCertManagerForNothingWhileAnOverlapRunsWhateverTheOneBeforeLeftToIssue(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	api, reach := certManager(t, clock, b, serverCertificates...)
	// cert-manager takes the request and issues nothing: the certificates of
	// the first overlap are still to be issued when the CA is replaced again.
	api.Hold(true)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll, Kube: reach})
	replaceCAUntilASecondBeforeTheEnd(t, svc, b, clock)
	clock.Advance(2 * time.Second)
	waitForNoOverlap(t, svc)
	for _, name := range serverCertificates {
		updatesOf(t, api, name, 1)
	}

	// During the next overlap the server certificates stay as they are.
	next := b.ReplaceCA(t)
	end := waitForOverlap(t, svc, next).Overlap.EndsAt
	asked := map[string][2]int{}
	for _, name := range serverCertificates {
		asked[name] = [2]int{api.Reads(name), len(api.Updates(name))}
	}
	clock.Advance(2 * askAgain)
	staysFor(t, func() string {
		for _, name := range serverCertificates {
			if got := [2]int{api.Reads(name), len(api.Updates(name))}; got != asked[name] {
				return fmt.Sprintf("while an overlap runs the Certificate %s was read %d times and updated %d times, want %d and %d as at its start", name, got[0], got[1], asked[name][0], asked[name][1])
			}
		}
		return ""
	})

	// At its end they are asked for again.
	clock.Advance(end.Sub(clock.Now()) + time.Second)
	waitForNoOverlap(t, svc)
	for _, name := range serverCertificates {
		updatesOf(t, api, name, 2)
	}
}

func TestLeavesNothingToAskOfCertManagerWhenAnOverlapEndsWithoutOne(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b := fleetdtest.StartBroker(t)
	cfg := fleetdtest.Config{Broker: b, Now: clock.Now, NoNudges: true, CAPollInterval: caPoll}
	svc := fleetdtest.StartWith(t, cfg)
	replaceCAUntilASecondBeforeTheEnd(t, svc, b, clock)
	clock.Advance(2 * time.Second)
	waitForNoOverlap(t, svc)
	svc.Stop(t)

	// A fleet service that is started with cert-manager later finds nothing
	// left over from an overlap that ended where nobody could be asked.
	api, reach := certManager(t, clock, b, serverCertificates...)
	cfg.Dir, cfg.AdminToken, cfg.Kube = svc.Dir, svc.AdminToken, reach
	fleetdtest.StartWith(t, cfg)
	clock.Advance(2 * askAgain)
	staysFor(t, func() string {
		for _, name := range serverCertificates {
			if reads, updates := api.Reads(name), len(api.Updates(name)); reads != 0 || updates != 0 {
				return fmt.Sprintf("the Certificate %s was read %d times and updated %d times for an overlap that ended without cert-manager, want neither", name, reads, updates)
			}
		}
		if reads := api.RouteReads(routeName); reads != 0 {
			return fmt.Sprintf("the Route was read %d times for an overlap that ended without cert-manager, want never", reads)
		}
		return ""
	})
}

func TestSaysWhenTheCAsTheBrokerIsToAdmitCertificatesUnderCannotBeRead(t *testing.T) {
	t.Parallel()
	b := fleetdtest.StartBroker(t)
	log := b.FollowLog(t)
	fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true, CAPollInterval: caPoll})
	if err := os.Remove(b.CAFile); err != nil {
		t.Fatalf("remove the CA file: %v", err)
	}
	line := log.Wait(t, overlapPatience, map[string]any{"event": "ca-not-read", "msg": "the CAs the broker is to admit certificates under were not read"})
	if line["level"] != "warning" || line["error"] == nil {
		t.Errorf("the line %v, want a warning with what failed as error", line)
	}
}
