package fleetd_test

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/txsvc/fleetctl/internal/fleetd"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/pki"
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
)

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
	for did, want := range map[string]string{firstApproved: "Online", secondApproved: "Online", thirdApproved: "Offline"} {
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
