package fleetd_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/txsvc/apikit"

	"github.com/rhadp/fleetctl/internal/enrollment"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/rhadp/fleetctl/internal/pki"
)

// The answers to a renewal request that is not answered with a certificate.
const (
	renewalWrongDevice       = `{"message":"wrong-device"}`
	renewalSignerUnavailable = `{"message":"signer-unavailable"}`
)

// auditRenewal is the action of the audit entry of a renewal.
const auditRenewal = "device.certificate.renew"

// renewalAnswer is the payload of the response to a renewal request that was
// granted.
type renewalAnswer struct {
	Certificate    string `json:"certificate"`
	CACertificates string `json:"ca_certificates"`
}

// askRenewal has the client ask the fleet service for a new certificate with
// the signing request csr as the device did, as the device's app agent does,
// and returns the status and the payload of the response; the status is ""
// for a response that did not fail. The client is subscribed to fleet/<did>.
func askRenewal(t *testing.T, client *fleetdtest.Client, did, csr string) (status, payload string) {
	t.Helper()
	request, id := fleetdtest.RenewalRequest(did, csr)
	return featureAnswer(t, answerTo(t, client, did, request, id, "//fleet/1/1/3"))
}

// shownCertificate is the certificate of a device as the fleet service shows
// it: when it expires and the fingerprint of the CA it is under. raw is the
// value as it was answered, "null" for a device that has none.
type shownCertificate struct {
	NotAfter time.Time
	CA       string
	raw      string
}

// certificateIn reads the certificate of the device whose JSON is raw, what
// shows it. It fails the test unless the device has the key certificate,
// which is null or an object of exactly not_after, an RFC 3339 time, and ca.
func certificateIn(t *testing.T, what string, raw []byte) shownCertificate {
	t.Helper()
	var device map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &device)
	value, ok := device["certificate"]
	if !ok {
		t.Fatalf("%s shows the device without the key certificate: %s", what, raw)
	}
	shown := shownCertificate{raw: string(value)}
	if shown.raw == "null" {
		return shown
	}
	if got, want := keysOf(t, value), []string{"ca", "not_after"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("%s shows a certificate with the keys %v, want %v: %s", what, got, want, value)
	}
	var object struct {
		NotAfter string `json:"not_after"`
		CA       string `json:"ca"`
	}
	fleetdtest.Decode(t, value, &object)
	notAfter, err := time.Parse(time.RFC3339, object.NotAfter)
	if err != nil {
		t.Fatalf("%s shows the certificate's not_after as %q, which is not RFC 3339: %v", what, object.NotAfter, err)
	}
	shown.NotAfter, shown.CA = notAfter, object.CA
	return shown
}

// certificateOf reads the certificate GET /api/v1/devices/<did> shows.
func certificateOf(t *testing.T, svc *fleetdtest.Service, did string) shownCertificate {
	t.Helper()
	return certificateIn(t, "GET /api/v1/devices/"+did, mustDo(t, svc, http.MethodGet, "/api/v1/devices/"+did, nil, http.StatusOK))
}

// fingerprintOf is the fingerprint the fleet service names the CA
// certificate cert by.
func fingerprintOf(cert *x509.Certificate) string { return pki.Fingerprint(cert) }

// certificatesIn parses every certificate of the PEM text, and fails the
// test when the text holds anything else.
func certificatesIn(t *testing.T, text string) []*x509.Certificate {
	t.Helper()
	var certs []*x509.Certificate
	rest := []byte(text)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			t.Fatalf("the PEM text holds a %s, want certificates alone: %s", block.Type, text)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatalf("parse a certificate of %s: %v", text, err)
		}
		certs = append(certs, cert)
	}
	if strings.TrimSpace(string(rest)) != "" {
		t.Fatalf("the PEM text holds more than certificates: %q", rest)
	}
	return certs
}

// startForRenewals starts a broker and a fleet service with cfg beside it
// whose signer is the one it returns, under the broker's CA, enrolls the
// devices firstApproved and secondApproved, and connects a client that holds
// the certificate of firstApproved and is subscribed to what the fleet
// service sends that device.
func startForRenewals(t *testing.T, cfg fleetdtest.Config) (*fleetdtest.Broker, *fleetdtest.Service, *fleetdtest.Client, *fleetdtest.Signer) {
	t.Helper()
	b := fleetdtest.StartBroker(t)
	signer := fleetdtest.NewSigner(b)
	cfg.Broker, cfg.Signer, cfg.NoNudges = b, signer, true
	svc := fleetdtest.StartWith(t, cfg)
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	approve(t, svc, secondApproved)
	device := b.Connect(t, firstApproved)
	device.Subscribe(t, "fleet/"+firstApproved)
	return b, svc, device, signer
}

func TestIssuesARenewalForADevicesOwnSigningRequestAndAnswersItWithEveryTrustedCA(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b, svc, device := startWithDevice(t, fleetdtest.Config{Now: clock.Now, NoNudges: true})
	device.Subscribe(t, "fleet/"+firstApproved)
	// The fleet service trusts every CA of its file: a second one beside the
	// one it signs under.
	second, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("make a second CA: %v", err)
	}
	if err := os.WriteFile(b.CAFile, append(b.CA.CertPEM(), second.CertPEM()...), 0o644); err != nil {
		t.Fatalf("write the CA file: %v", err)
	}
	// The certificate of the enrollment is 100 days old by the fleet
	// service's clock.
	clock.Advance(100 * 24 * time.Hour)

	csr, key := fleetdtest.SigningRequest(t, firstApproved)
	request, id := fleetdtest.RenewalRequest(firstApproved, csr)
	response := answerTo(t, device, firstApproved, request, id, "//fleet/1/1/3")
	status, payload := featureAnswer(t, response)
	if status != "" {
		t.Fatalf("the renewal request is answered with the status %s and the payload %s, want a certificate", status, payload)
	}
	if response.Properties.ContentType != "3" {
		t.Errorf("the response's content type is %q, want 3, JSON", response.Properties.ContentType)
	}
	if got, want := keysOf(t, []byte(payload)), []string{"ca_certificates", "certificate"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the answer has the keys %v, want %v: %s", got, want, payload)
	}
	var answer renewalAnswer
	fleetdtest.Decode(t, []byte(payload), &answer)

	issued := certificatesIn(t, answer.Certificate)
	if len(issued) != 1 {
		t.Fatalf("the answer's certificate holds %d certificates, want 1: %s", len(issued), answer.Certificate)
	}
	cert := issued[0]
	if cert.Subject.CommonName != firstApproved {
		t.Errorf("the certificate's common name is %q, want the DID %s", cert.Subject.CommonName, firstApproved)
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(key.Public()) {
		t.Errorf("the certificate is not for the key of the signing request")
	}
	roots := x509.NewCertPool()
	roots.AddCert(b.CA.Cert)
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots: roots, CurrentTime: clock.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		t.Errorf("the certificate does not verify for client authentication under the CA at the fleet service's time: %v", err)
	}
	// A certificate holds whole seconds.
	if want := clock.Now().Add(365 * 24 * time.Hour).Truncate(time.Second); !cert.NotAfter.Equal(want) {
		t.Errorf("the certificate is valid until %s, want 365 days from the fleet service's time, %s", cert.NotAfter, want)
	}

	trusted := certificatesIn(t, answer.CACertificates)
	if len(trusted) != 2 || !trusted[0].Equal(b.CA.Cert) || !trusted[1].Equal(second.Cert) {
		t.Errorf("ca_certificates holds %d certificates, want the two of the CA file in its order: %s", len(trusted), answer.CACertificates)
	}

	var renewals []auditedDecision
	for _, e := range auditLog(t, svc) {
		if e.Action == auditRenewal {
			renewals = append(renewals, e)
		}
	}
	if len(renewals) != 1 {
		t.Fatalf("the audit log holds %d entries %s, want 1: %+v", len(renewals), auditRenewal, renewals)
	}
	if e := renewals[0]; e.Resource != "devices/"+firstApproved || e.User != "device" || e.Credential.Kind != "device" || e.Credential.ID != firstApproved || e.RequestID != "" {
		t.Errorf("the renewal is recorded as %+v, want on devices/%s by the user device with the device as its credential and no request id", e, firstApproved)
	}
}

func TestRefusesARenewalRequestThatIsNotTheDevicesOwnWellFormedSigningRequestAndIssuesNothing(t *testing.T) {
	t.Parallel()
	b, svc, device, signer := startForRenewals(t, fleetdtest.Config{})
	log := b.FollowLog(t)

	own, _ := fleetdtest.SigningRequest(t, firstApproved)
	again, _ := fleetdtest.SigningRequest(t, firstApproved)
	others, _ := fleetdtest.SigningRequest(t, secondApproved)
	// A signing request whose last byte, one of its signature's, is another.
	block, _ := pem.Decode([]byte(own))
	broken := append([]byte{}, block.Bytes...)
	broken[len(broken)-1] ^= 0xff
	forged := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: broken}))
	if parsed, err := x509.ParseCertificateRequest(broken); err != nil || parsed.CheckSignature() == nil {
		t.Fatalf("the signing request with a changed signature parses with %v and verifies, want one that parses and does not verify", err)
	}
	asJSON := func(v any) string {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("encode %v: %v", v, err)
		}
		return string(raw)
	}

	tests := []struct {
		name string
		// payload is the request's payload.
		payload string
		// status and answer are what the request is answered with.
		status, answer string
		// askedFor is the DID the log names as the one asked for.
		askedFor string
	}{
		{"the signing request of another device", asJSON(map[string]string{"csr": others}), "7", renewalWrongDevice, secondApproved},
		{"a signing request whose signature does not verify", asJSON(map[string]string{"csr": forged}), "3", "", firstApproved},
		{"an empty object", `{}`, "3", "", ""},
		{"two signing requests in one PEM", asJSON(map[string]string{"csr": own + again}), "3", "", firstApproved},
		{"a key beside csr", asJSON(map[string]string{"csr": own, "did": firstApproved}), "3", "", ""},
		{"a certificate in place of the signing request", asJSON(map[string]string{"csr": string(b.CA.CertPEM())}), "3", "", ""},
		{"a csr that is no string", `{"csr":7}`, "3", "", ""},
		{"no JSON", own, "3", "", ""},
	}

	recorded := map[string]shownCertificate{}
	for _, did := range []string{firstApproved, secondApproved} {
		recorded[did] = certificateOf(t, svc, did)
		if recorded[did].raw == "null" {
			t.Fatalf("the enrolled device %s is shown without a certificate", did)
		}
	}
	// The signer issued the two devices' certificates when they were approved.
	const issuedBefore = 2
	if got := signer.Calls(); got != issuedBefore {
		t.Fatalf("the signer was asked %d times for the two approvals, want %d", got, issuedBefore)
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request, id := fleetdtest.RenewalRequest(firstApproved, "")
			request.Payload = []byte(tt.payload)
			status, answer := featureAnswer(t, answerTo(t, device, firstApproved, request, id, "//fleet/1/1/3"))
			if status != tt.status || answer != tt.answer {
				t.Errorf("the request is answered with the status %q and the payload %q, want %q and %q", status, answer, tt.status, tt.answer)
			}

			// One line for each refusal, with who asked and for whom.
			deadline := time.Now().Add(reportPatience)
			lines := log.With(map[string]any{"event": "renewal-refused"})
			for len(lines) < i+1 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				lines = log.With(map[string]any{"event": "renewal-refused"})
			}
			if len(lines) != i+1 {
				t.Fatalf("the log holds %d lines renewal-refused after %d refusals, want one for each: %v", len(lines), i+1, lines)
			}
			if line := lines[i]; line["did"] != firstApproved || line["asked_for"] != tt.askedFor {
				t.Errorf("the refusal is logged as %v, want the connection's DID %s as did and %q as asked_for", line, firstApproved, tt.askedFor)
			}

			if got := signer.Calls(); got != issuedBefore {
				t.Errorf("the signer was asked %d times, want %d: a refused request asks it for nothing", got, issuedBefore)
			}
			for did, before := range recorded {
				if after := certificateOf(t, svc, did); after.raw != before.raw {
					t.Errorf("the device %s is shown with the certificate %s after the refusal, want %s as before", did, after.raw, before.raw)
				}
			}
			if entries := audited(t, svc, auditRenewal); len(entries) != 0 {
				t.Errorf("the audit log holds the entries %s on %v, want none", auditRenewal, entries)
			}
		})
	}
}

func TestAnswersARenewalRequestUnavailableWhenTheSignerDoesNotIssueInTimeOrRefuses(t *testing.T) {
	t.Parallel()
	const limit = 2 * time.Second
	_, svc, device, signer := startForRenewals(t, fleetdtest.Config{RenewalSignTimeout: limit})
	recorded := certificateOf(t, svc, firstApproved)
	if recorded.raw == "null" {
		t.Fatalf("the enrolled device is shown without a certificate")
	}
	unchanged := func(when string) {
		t.Helper()
		if after := certificateOf(t, svc, firstApproved); after.raw != recorded.raw {
			t.Errorf("%s the device is shown with the certificate %s, want %s as before", when, after.raw, recorded.raw)
		}
		if entries := audited(t, svc, auditRenewal); len(entries) != 0 {
			t.Errorf("%s the audit log holds the entries %s on %v, want none", when, auditRenewal, entries)
		}
	}
	csr, _ := fleetdtest.SigningRequest(t, firstApproved)

	// A signer that does not answer: the device is answered when the limit
	// has passed, not before.
	release := signer.Block()
	t.Cleanup(release)
	asked := signer.Calls()
	sent := time.Now()
	status, payload := askRenewal(t, device, firstApproved, csr)
	if status != "14" || payload != renewalSignerUnavailable {
		t.Errorf("with a signer that does not answer the request is answered with the status %q and the payload %q, want 14, UNAVAILABLE, and %s", status, payload, renewalSignerUnavailable)
	}
	if waited := time.Since(sent); waited < limit {
		t.Errorf("the request was answered after %s, want not before the signer's limit of %s", waited, limit)
	}
	if got := signer.Calls(); got != asked+1 {
		t.Errorf("the signer was asked %d times for the request, want once", got-asked)
	}
	unchanged("after a signer that did not answer")
	release()

	// A signer that refuses.
	signer.Refuse("the issuer is not ready")
	if status, payload := askRenewal(t, device, firstApproved, csr); status != "14" || payload != renewalSignerUnavailable {
		t.Errorf("with a signer that refuses the request is answered with the status %q and the payload %q, want 14, UNAVAILABLE, and %s", status, payload, renewalSignerUnavailable)
	}
	unchanged("after a signer that refused")

	// Neither failure keeps the device from its next request.
	signer.Refuse("")
	if status, payload := askRenewal(t, device, firstApproved, csr); status != "" {
		t.Fatalf("with the signer signing again the request is answered with the status %q and the payload %s, want a certificate", status, payload)
	}
	if after := certificateOf(t, svc, firstApproved); after.raw == recorded.raw {
		t.Errorf("after a renewal the device is still shown with the certificate %s, want the new one's", after.raw)
	}
}

func TestAsksTheSignerForOneCertificateOfADeviceAtATimeAndAnswersOtherRequestsMeanwhile(t *testing.T) {
	t.Parallel()
	_, _, device, signer := startForRenewals(t, fleetdtest.Config{})
	release := signer.Block()
	t.Cleanup(release)
	asked := signer.Calls()

	// The first request waits for the signer.
	csr, _ := fleetdtest.SigningRequest(t, firstApproved)
	first, firstID := fleetdtest.RenewalRequest(firstApproved, csr)
	device.Publish(t, first)

	// A second one of the same device is told so at once, and the signer is
	// not asked again.
	const inFlight = `{"message":"renewal-in-flight"}`
	if status, payload := askRenewal(t, device, firstApproved, csr); status != "14" || payload != inFlight {
		t.Errorf("a second request while the signer is asked is answered with the status %q and the payload %q, want 14, UNAVAILABLE, and %s", status, payload, inFlight)
	}
	if got := signer.Calls(); got != asked+1 {
		t.Errorf("the signer was asked %d times for the two requests, want once", got-asked)
	}
	// What else the device asks is answered while the signer is.
	if status := fleetdtest.UserProperty(askDesired(t, device, firstApproved), "8"); status != "" && status != "0" {
		t.Errorf("a request for the desired state while the signer is asked failed with the status %s", status)
	}

	// Once the signer answers, so is the first request.
	release()
	response := device.Next(t, answerPatience)
	if got := response.Properties.CorrelationData; !bytes.Equal(got, firstID[:]) {
		t.Fatalf("the next response is to the request %x, want to the first renewal request, %x", got, firstID[:])
	}
	if status, payload := featureAnswer(t, response); status != "" {
		t.Errorf("the first request is answered with the status %q and the payload %s, want a certificate", status, payload)
	}
}

func TestShowsWhenEachDevicesCertificateExpiresAndTheCAItIsUnderFromItsEnrollmentAndAfterEachRenewal(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	b, svc, device := startWithDevice(t, fleetdtest.Config{Now: clock.Now, NoNudges: true})
	device.Subscribe(t, "fleet/"+firstApproved)

	// The certificate of the enrollment: 365 days by the fleet service's
	// clock, in whole seconds, under the CA the fleet service signs with.
	enrolled := certificateOf(t, svc, firstApproved)
	if enrolled.raw == "null" {
		t.Fatalf("the enrolled device is shown without a certificate")
	}
	if want := clock.Now().Add(365 * 24 * time.Hour).Truncate(time.Second); !enrolled.NotAfter.Equal(want) {
		t.Errorf("the enrolled device's certificate is shown to expire at %s, want 365 days from its approval, %s", enrolled.NotAfter, want)
	}
	if want := fingerprintOf(b.CA.Cert); enrolled.CA != want {
		t.Errorf("the enrolled device's certificate is shown under the CA %q, want the SHA-256 fingerprint of the CA's certificate, %s", enrolled.CA, want)
	}

	// The list shows what the device's own answer shows.
	var page struct {
		Items []json.RawMessage `json:"items"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices", nil, http.StatusOK), &page)
	if len(page.Items) != 1 {
		t.Fatalf("the device list holds %d devices, want 1", len(page.Items))
	}
	if listed := certificateIn(t, "GET /api/v1/devices", page.Items[0]); listed.raw != enrolled.raw {
		t.Errorf("the device list shows the certificate %s, want %s as the device's own answer", listed.raw, enrolled.raw)
	}

	// A renewal 40 days later: the device is shown with the new
	// certificate's expiry.
	clock.Advance(40 * 24 * time.Hour)
	csr, _ := fleetdtest.SigningRequest(t, firstApproved)
	status, payload := askRenewal(t, device, firstApproved, csr)
	if status != "" {
		t.Fatalf("the renewal request is answered with the status %s and the payload %s, want a certificate", status, payload)
	}
	var answer renewalAnswer
	fleetdtest.Decode(t, []byte(payload), &answer)
	issued := certificatesIn(t, answer.Certificate)
	if len(issued) != 1 {
		t.Fatalf("the answer's certificate holds %d certificates, want 1: %s", len(issued), answer.Certificate)
	}
	renewed := certificateOf(t, svc, firstApproved)
	if !renewed.NotAfter.Equal(issued[0].NotAfter) || !renewed.NotAfter.After(enrolled.NotAfter) {
		t.Errorf("after the renewal the certificate is shown to expire at %s, want the new certificate's %s, later than %s", renewed.NotAfter, issued[0].NotAfter, enrolled.NotAfter)
	}
	if want := fingerprintOf(b.CA.Cert); renewed.CA != want {
		t.Errorf("after the renewal the certificate is shown under the CA %q, want %s", renewed.CA, want)
	}

	// A device that was issued no certificate has none to show.
	if _, err := svc.Server.Fleets().AddDevice(context.Background(), fleets.Device{DID: secondApproved, DeviceType: "demo-a"}); err != nil {
		t.Fatalf("add a device without a certificate: %v", err)
	}
	if bare := certificateOf(t, svc, secondApproved); bare.raw != "null" {
		t.Errorf("a device that was issued no certificate is shown with the certificate %s, want null", bare.raw)
	}
}

func TestShowsADeviceEnrolledBeforeCertificatesWereRecordedWithWhatItsEnrollmentCertificateSays(t *testing.T) {
	t.Parallel()
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true})
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	if _, err := svc.Server.Fleets().AddDevice(context.Background(), fleets.Device{DID: secondApproved, DeviceType: "demo-a"}); err != nil {
		t.Fatalf("add a device without an enrollment: %v", err)
	}
	svc.Stop(t)

	// The database as a fleet service left it that recorded no certificate
	// with a device: the device table without the columns that hold it.
	// What the device's certificate says is in its enrollment request.
	db, err := apikit.OpenDatabase(filepath.Join(svc.Dir, "fleetd.db"))
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	var stored string
	if err := db.SqlDB.QueryRow(`SELECT certificate FROM enrollment_requests WHERE did = ?`, firstApproved).Scan(&stored); err != nil {
		t.Fatalf("read the enrollment certificate: %v", err)
	}
	rows, err := db.SqlDB.Query(`SELECT name FROM pragma_table_info('devices') WHERE name LIKE 'cert%'`)
	if err != nil {
		t.Fatalf("read the columns of the device table: %v", err)
	}
	var columns []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("read the columns of the device table: %v", err)
		}
		columns = append(columns, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("read the columns of the device table: %v", err)
	}
	for _, name := range columns {
		if _, err := db.SqlDB.Exec(`ALTER TABLE devices DROP COLUMN ` + name); err != nil {
			t.Fatalf("drop the column %s of the device table: %v", name, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close the database: %v", err)
	}
	enrollmentCertificate := certificatesIn(t, stored)
	if len(enrollmentCertificate) != 1 {
		t.Fatalf("the enrollment request holds %d certificates, want 1: %s", len(enrollmentCertificate), stored)
	}

	svc = fleetdtest.StartWith(t, fleetdtest.Config{Dir: svc.Dir, AdminToken: svc.AdminToken, Broker: b, NoNudges: true})
	shown := certificateOf(t, svc, firstApproved)
	if shown.raw == "null" {
		t.Fatalf("the device enrolled before is shown without a certificate, want what its enrollment certificate says")
	}
	if want := enrollmentCertificate[0].NotAfter; !shown.NotAfter.Equal(want) {
		t.Errorf("the device enrolled before is shown with a certificate that expires at %s, want its enrollment certificate's %s", shown.NotAfter, want)
	}
	if want := fingerprintOf(b.CA.Cert); shown.CA != want {
		t.Errorf("the device enrolled before is shown under the CA %q, want the fingerprint of the CA its enrollment certificate is under, %s", shown.CA, want)
	}
	if bare := certificateOf(t, svc, secondApproved); bare.raw != "null" {
		t.Errorf("a device without an enrollment is shown with the certificate %s, want null", bare.raw)
	}
}

// eitherSigner signs with the signer a test gave it last.
type eitherSigner struct {
	mu     sync.Mutex
	signer enrollment.Signer
}

// use makes signer the one that signs from now on.
func (s *eitherSigner) use(signer enrollment.Signer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.signer = signer
}

func (s *eitherSigner) Sign(ctx context.Context, csr *x509.CertificateRequest, did string) ([]byte, error) {
	s.mu.Lock()
	signer := s.signer
	s.mu.Unlock()
	return signer.Sign(ctx, csr, did)
}

func TestIssuesNothingWhenTheSignerSignsUnderACAItDoesNotTrust(t *testing.T) {
	t.Parallel()
	b := fleetdtest.StartBroker(t)
	log := b.FollowLog(t)
	own := fleetdtest.NewSigner(b)
	// A signer that signs under a CA the fleet service's file does not hold,
	// as cert-manager does from when it has the new CA until the file the
	// fleet service reads shows it.
	ahead, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("make the CA the signer is ahead with: %v", err)
	}
	dir := t.TempDir()
	aheadFiles := &fleetdtest.Broker{CAFile: filepath.Join(dir, "ca.crt"), CAKeyFile: filepath.Join(dir, "ca.key")}
	if err := ahead.Write(aheadFiles.CAFile, aheadFiles.CAKeyFile); err != nil {
		t.Fatalf("write the CA the signer is ahead with: %v", err)
	}
	foreign := fleetdtest.NewSigner(aheadFiles)
	signer := &eitherSigner{signer: own}
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, Signer: signer, NoNudges: true})
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	device := b.Connect(t, firstApproved)
	device.Subscribe(t, "fleet/"+firstApproved)
	recorded := certificateOf(t, svc, firstApproved)

	// A renewal: the signer issues, and the device is answered none of it.
	signer.use(foreign)
	csr, _ := fleetdtest.SigningRequest(t, firstApproved)
	status, payload := askRenewal(t, device, firstApproved, csr)
	if status != "14" || payload != renewalSignerUnavailable {
		t.Errorf("a renewal the signer issued under a CA the fleet service does not trust is answered with the status %q and the payload %q, want 14, UNAVAILABLE, and %s", status, payload, renewalSignerUnavailable)
	}
	if got := foreign.Calls(); got != 1 {
		t.Errorf("the signer was asked %d times for the renewal, want once", got)
	}
	if after := certificateOf(t, svc, firstApproved); after.raw != recorded.raw {
		t.Errorf("after that renewal the device is shown with the certificate %s, want %s as before", after.raw, recorded.raw)
	}
	if entries := audited(t, svc, auditRenewal); len(entries) != 0 {
		t.Errorf("the audit log holds the entries %s on %v, want none", auditRenewal, entries)
	}
	log.Wait(t, reportPatience, map[string]any{"event": "renewal-not-issued", "did": firstApproved})

	// An approval: as with a signer that failed, the request stays Pending
	// and no device is added.
	svc.RequestEnrollment(t, secondApproved, "demo-a")
	raw := mustDo(t, svc, http.MethodPost, "/api/v1/enrollments/"+secondApproved+"/approve", nil, http.StatusServiceUnavailable)
	if body := fleetdtest.DecodeError(t, raw); body.Error.ErrorType != "unavailable" {
		t.Errorf("the approval is refused with the error type %q, want unavailable: %s", body.Error.ErrorType, raw)
	}
	var pending struct {
		Items []struct {
			DID string `json:"did"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/enrollments?state=pending", nil, http.StatusOK), &pending)
	if len(pending.Items) != 1 || pending.Items[0].DID != secondApproved {
		t.Errorf("after that approval the Pending enrollment requests are %+v, want the one of %s", pending.Items, secondApproved)
	}
	if got := listedDevices(t, svc); !reflect.DeepEqual(got, []string{firstApproved}) {
		t.Errorf("after that approval the devices are %v, want %s alone", got, firstApproved)
	}

	// Once the signer signs under a CA of the file again, both work.
	signer.use(own)
	mustDo(t, svc, http.MethodPost, "/api/v1/enrollments/"+secondApproved+"/approve", nil, http.StatusOK)
	if status, payload := askRenewal(t, device, firstApproved, csr); status != "" {
		t.Errorf("with the signer under the fleet service's CA again the renewal is answered with the status %q and the payload %s, want a certificate", status, payload)
	}
}

func TestNeitherRecordsNorAnswersARenewalTheSignerIssuesAfterTheRequestsTimeToLive(t *testing.T) {
	t.Parallel()
	b, svc, device, signer := startForRenewals(t, fleetdtest.Config{})
	log := b.FollowLog(t)
	recorded := certificateOf(t, svc, firstApproved)
	release := signer.Block()
	t.Cleanup(release)
	asked := signer.Calls()

	// A request that lives 1 s, which the signer takes longer for: the device
	// has given the request up by then, and would not take its answer.
	csr, _ := fleetdtest.SigningRequest(t, firstApproved)
	request, id := fleetdtest.RenewalRequest(firstApproved, csr)
	lives := uint32(1)
	request.Properties.MessageExpiry = &lives
	device.Publish(t, request)
	line := log.Wait(t, answerPatience, map[string]any{"event": "renewal-not-issued", "did": firstApproved})
	if line["reason"] != "request-expired" {
		t.Errorf("the line %v, want the reason request-expired", line)
	}
	if got := signer.Calls(); got != asked+1 {
		t.Errorf("the signer was asked %d times for the request, want once", got-asked)
	}

	// The signer issues now: nothing comes of it.
	release()
	staysFor(t, func() string {
		if after := certificateOf(t, svc, firstApproved); after.raw != recorded.raw {
			return "the device is shown with the certificate " + after.raw + " that was issued after its request had ended, want " + recorded.raw + " as before"
		}
		if entries := audited(t, svc, auditRenewal); len(entries) != 0 {
			return "the audit log holds an entry " + auditRenewal + " for a certificate that was issued after its request had ended"
		}
		return ""
	})
	for p := device.Within(quiet); p != nil; p = device.Within(quiet) {
		if bytes.Equal(p.Properties.CorrelationData, id[:]) {
			t.Errorf("the request was answered after it had ended, with the status %q", fleetdtest.UserProperty(p, "8"))
		}
	}

	// The device's next request is answered as any.
	if status, payload := askRenewal(t, device, firstApproved, csr); status != "" {
		t.Errorf("the next request is answered with the status %q and the payload %s, want a certificate", status, payload)
	}
}
