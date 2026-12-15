package device_test

// How a device replaces its certificate before it runs out: the app agent
// asks the fleet service for one for a new key over its connection to the
// broker, connects with what it is answered, and keeps what it had whenever
// that does not work. The fleet service signs with a signer the test steers,
// or the test answers in its place.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/enrollment"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/testutil"
	"github.com/rhadp/fleetctl/internal/uplink"
)

const (
	// renewLimit is how long a device has, from its connection or from
	// being told, to ask for a new certificate.
	renewLimit = 10 * time.Second
	// switchLimit is how long a device has, from the answer with its new
	// certificate, to be connected with it.
	switchLimit = 60 * time.Second
	// day is the unit a certificate's remaining time is counted in.
	day = 24 * time.Hour
)

// shiftedClock is the machine's clock, ahead of it by what a test moved it:
// the fleet service's clock in a test that lets time pass for the fleet
// service alone. The broker and the device go by the machine's.
type shiftedClock struct{ ahead atomic.Int64 }

// Now is the machine's time and what the clock was moved ahead.
func (c *shiftedClock) Now() time.Time { return time.Now().Add(time.Duration(c.ahead.Load())) }

// Advance moves the clock d further ahead.
func (c *shiftedClock) Advance(d time.Duration) { c.ahead.Add(int64(d)) }

// renewalFiles are the files a device keeps a new key, certificate and CA
// certificates in until it is connected with them.
var renewalFiles = []string{"device.key.next", "device.crt.next", "ca.crt.next"}

// startSigningCloud is startCloudWith with a fleet service that issues
// device certificates with the cloud's Signer, which the test steers.
func startSigningCloud(t *testing.T, cfg fleetdtest.Config) *cloud {
	t.Helper()
	c := newCloudSigning(t, cfg, true)
	c.Listen(t, c.Broker.CA)
	return c
}

// renewalAsk is a device's request for a new certificate as the fleet side
// received it.
type renewalAsk struct {
	// Message is the request, CSR its certificate signing request as PEM and
	// Key the public key the request is for.
	Message uplink.Message
	CSR     string
	Key     *ecdsa.PublicKey
}

// Renewal returns the device's next request for a new certificate, among
// those that wait and those that arrive within limit, and fails the test when
// there is none or when it is not what a device has to send: a request from
// the device's resource 0 whose payload is {"csr": <PEM>} and nothing else,
// with a signing request that names the DID alone, for an ECDSA P-256 key
// and signed with it.
func (s *fleetStandIn) Renewal(t *testing.T, limit time.Duration) renewalAsk {
	t.Helper()
	m := s.await(t, limit, "request for a new certificate", func(m uplink.Message) bool {
		return m.Type == uplink.Request && m.Sink == uplink.Fleet(uplink.MethodRenewal)
	})
	if m.Source != uplink.Device(s.did, uplink.ResourceResponse) {
		t.Errorf("the request for a new certificate is from %s, want from the device's resource 0", m.Source)
	}
	var payload map[string]string
	if err := json.Unmarshal(m.Payload, &payload); err != nil || len(payload) != 1 || payload["csr"] == "" {
		t.Fatalf("the request for a new certificate carries %s, want {\"csr\": <PEM>} and nothing else", m.Payload)
	}
	block, rest := pem.Decode([]byte(payload["csr"]))
	if block == nil || block.Type != "CERTIFICATE REQUEST" || len(strings.TrimSpace(string(rest))) != 0 {
		t.Fatalf("the csr of the request for a new certificate is %q, want one PEM certificate request", payload["csr"])
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatalf("the csr of the request for a new certificate does not parse: %v", err)
	}
	if err := csr.CheckSignature(); err != nil {
		t.Errorf("the csr of the request for a new certificate is not signed with its key: %v", err)
	}
	if csr.Subject.CommonName != s.did {
		t.Errorf("the csr of the request for a new certificate has the common name %q, want the DID %s", csr.Subject.CommonName, s.did)
	}
	key, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		t.Fatalf("the request for a new certificate is for a %T, want an ECDSA P-256 key", csr.PublicKey)
	}
	return renewalAsk{Message: m, CSR: payload["csr"], Key: key}
}

// TellToRenew sends the device the fleet service's notification that it is
// to renew its certificate.
func (s *fleetStandIn) TellToRenew(t *testing.T) {
	t.Helper()
	s.send(t, uplink.NewNotification(uplink.Fleet(uplink.ResourceRenew), uplink.Device(s.did, uplink.ResourceResponse), []byte(`{"renew":true}`)))
}

// renewalAnswer is the payload the fleet service answers a request for a new
// certificate with: the certificate and the CA certificates, each as PEM.
func renewalAnswer(t *testing.T, certificate, cas string) []byte {
	t.Helper()
	return encoded(t, map[string]string{"certificate": certificate, "ca_certificates": cas})
}

// keepsNoRenewalFiles fails the test when the device's state directory holds
// a file of a new key, certificate or CA certificates it is not connected
// with.
func keepsNoRenewalFiles(t *testing.T, d *device) {
	t.Helper()
	for _, name := range renewalFiles {
		if d.HasState(name) {
			t.Errorf("the state directory still holds %s", name)
		}
	}
}

// checkRenewed asserts what a device keeps once it is connected with a new
// certificate: the key it asked with, a certificate for it and its DID that
// runs for about a year, the CA certificates it was answered and nothing
// else, and none of the files it kept them in before. It returns the
// certificate.
func checkRenewed(t *testing.T, c *cloud, d *device, ask renewalAsk, token string) *x509.Certificate {
	t.Helper()
	if key := privateKey(t, d.State(t, "device.key")); !key.PublicKey.Equal(ask.Key) {
		t.Errorf("device.key is not the key the device asked for a new certificate with")
	}
	leaf := certificates(t, "device.crt", d.State(t, "device.crt"))[0]
	if left := time.Until(leaf.NotAfter); left < 364*day || left > 366*day {
		t.Errorf("device.crt expires in %s, want in about 365 days", left)
	}
	cas := certificates(t, "ca.crt", d.State(t, "ca.crt"))
	if len(cas) != 1 || !cas[0].Equal(c.Broker.CA.Cert) {
		t.Errorf("ca.crt holds %d certificates, want the one CA certificate of the answer and nothing else", len(cas))
	}
	// Its common name, its key and the CA it verifies under, with the
	// broker's address and the token's hash, which a renewal leaves alone.
	checkEnrolled(t, c, d, token)
	keepsNoRenewalFiles(t, d)
	return leaf
}

func TestADeviceWhoseCertificateHasLessThan30DaysLeftAsksForANewOneAndConnectsWithIt(t *testing.T) {
	c := startSigningCloud(t, fleetdtest.Config{})
	c.Signer.SetValidity(20 * day)
	d, qm, token := enrollingDevice(t, c, "--outcome-interval-seconds", "1")
	// Beside the fleet service, which answers: the test reads what the
	// device asks it.
	fleet := playFleetService(t, c, d.DID)
	qm.Wait(t, requestLimit, "enrollment-requested", nil)
	c.Fleetctl(t, "enrollment", "approve", d.DID)
	// The approval's certificate is issued: every later one runs a year.
	c.Signer.SetValidity(enrollment.DeviceCertValidity)
	connected := qm.Wait(t, connectLimit, "connected", map[string]any{"did": d.DID})

	ask := fleet.Renewal(t, renewLimit)
	asked := qm.Wait(t, time.Second, "renewal-requested", map[string]any{"did": d.DID})
	if took := asked.At.Sub(connected.At); took > renewLimit {
		t.Errorf("the device asked for a new certificate %s after it connected, want within %s", took, renewLimit)
	}
	if ask.Message.TTL != 60*time.Second {
		t.Errorf("the request for a new certificate lives %s, want 60 s", ask.Message.TTL)
	}
	enrolled := requestKeys(t, c, d.DID)
	if len(enrolled) != 1 {
		t.Fatalf("the fleet service took %d enrollment requests of the device, want one", len(enrolled))
	}
	if ask.Key.Equal(enrolled[0]) {
		t.Errorf("the device asked for a new certificate for the key it enrolled with, want a new one")
	}

	// With the answer it stores what it was given, connects with it, and
	// only then lets go of what it had.
	renewed := qm.Wait(t, switchLimit, "certificate-renewed", map[string]any{"did": d.DID})
	if renewed.Fields["level"] != "info" {
		t.Errorf("certificate-renewed has the level %v, want info", renewed.Fields["level"])
	}
	again := qm.WaitCount(t, time.Second, 2, "connected", map[string]any{"did": d.DID})[1]
	if again.At.After(renewed.At) {
		t.Errorf("the device said its certificate was renewed %s before it was connected with it", again.At.Sub(renewed.At))
	}
	eventually(t, time.Second, func() string {
		if n := len(c.Broker.Log.With(map[string]any{"event": "connected", "did": d.DID})); n != 2 {
			return fmt.Sprintf("the broker logged %d connections of the device, want one with each certificate", n)
		}
		return ""
	})
	leaf := checkRenewed(t, c, d, ask, token)
	if said := renewed.Fields["not_after"]; said != leaf.NotAfter.UTC().Format(time.RFC3339) {
		t.Errorf("certificate-renewed names the expiry %v, want device.crt's, %s", said, leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if shown := c.Stored(t, d.DID); shown.Certificate == nil || !shown.Certificate.NotAfter.Equal(leaf.NotAfter) {
		t.Errorf("the fleet service shows the certificate %+v, want the one the device holds, which expires at %s", shown.Certificate, leaf.NotAfter)
	}

	// A certificate with a year left is not renewed.
	fleet.Inventory(t, inventoryLimit, "over the new connection", func(map[string]any) bool { return true })
	if n := len(qm.Events("renewal-requested", nil)); n != 1 {
		t.Errorf("the device asked for a new certificate %d times, want once", n)
	}
	if n := c.Signer.Calls(); n != 2 {
		t.Errorf("the signer was asked %d times, want once for the enrollment and once for the renewal", n)
	}
	if failed := qm.Events("renewal-failed", nil); len(failed) != 0 {
		t.Errorf("the device said a renewal failed: %v", failed)
	}
	noneDropped(t, c, qm)
}

func TestADeviceWhoseCertificateHas30DaysOrMoreLeftAsksForANewOneOnlyWhenItIsTold(t *testing.T) {
	c := startSigningCloud(t, fleetdtest.Config{})
	c.Signer.SetValidity(40 * day)
	d, qm, token := enrollingDevice(t, c, "--outcome-interval-seconds", "1")
	fleet := playFleetService(t, c, d.DID)
	qm.Wait(t, requestLimit, "enrollment-requested", nil)
	c.Fleetctl(t, "enrollment", "approve", d.DID)
	c.Signer.SetValidity(enrollment.DeviceCertValidity)
	qm.Wait(t, connectLimit, "connected", map[string]any{"did": d.DID})

	// Nothing over the 10 s in which a device with less time left asks.
	quiet := time.Now().Add(renewLimit)
	for {
		m, arrived := fleet.receive(t, time.Until(quiet))
		if !arrived {
			break
		}
		if m.Type == uplink.Request && m.Sink == uplink.Fleet(uplink.MethodRenewal) {
			t.Fatalf("a device whose certificate has 40 days left asked for a new one")
		}
	}
	if n := len(qm.Events("renewal-requested", nil)); n != 0 {
		t.Fatalf("a device whose certificate has 40 days left says it asked for a new one %d times", n)
	}
	if n := c.Signer.Calls(); n != 1 {
		t.Errorf("the signer was asked %d times, want once, for the enrollment", n)
	}

	// Told to, it asks at once, however long its certificate still runs.
	fleet.TellToRenew(t)
	told := time.Now()
	ask := fleet.Renewal(t, renewLimit)
	asked := qm.Wait(t, time.Second, "renewal-requested", map[string]any{"did": d.DID})
	if took := asked.At.Sub(told); took > renewLimit {
		t.Errorf("the device asked for a new certificate %s after it was told to, want within %s", took, renewLimit)
	}
	if enrolled := requestKeys(t, c, d.DID); len(enrolled) != 1 || ask.Key.Equal(enrolled[0]) {
		t.Errorf("the device asked for a new certificate for the key it enrolled with, want a new one")
	}
	qm.Wait(t, switchLimit, "certificate-renewed", map[string]any{"did": d.DID})
	checkRenewed(t, c, d, ask, token)
	noneDropped(t, c, qm)
}

func TestADeviceKeepsItsCertificateWhenTheNewOneIsNotForItsKeyOrTheBrokerRefusesIt(t *testing.T) {
	for _, tt := range []struct {
		name string
		// certificate is what the fleet side answers the request with.
		certificate func(t *testing.T, c *cloud, did string, ask renewalAsk) string
		// reason is why the device says the renewal failed, and connections
		// how many connections of the device there are then: the one it had,
		// or that and the one it made again with the certificate it kept.
		reason      string
		connections int
	}{
		{
			name: "a certificate for another key",
			certificate: func(t *testing.T, c *cloud, did string, _ renewalAsk) string {
				other, _ := fleetdtest.SigningRequest(t, did)
				return fleetdtest.DeviceCertificate(t, c.Broker.CA, other, did, enrollment.DeviceCertValidity)
			},
			reason: "wrong-certificate", connections: 1,
		},
		{
			name: "a certificate for another device",
			certificate: func(t *testing.T, c *cloud, _ string, ask renewalAsk) string {
				return fleetdtest.DeviceCertificate(t, c.Broker.CA, ask.CSR, strings.Repeat("0", 32), enrollment.DeviceCertValidity)
			},
			reason: "wrong-certificate", connections: 1,
		},
		{
			name: "a certificate under a CA the broker does not trust",
			certificate: func(t *testing.T, _ *cloud, did string, ask renewalAsk) string {
				other, err := pki.NewCA(time.Now())
				if err != nil {
					t.Fatalf("make another CA: %v", err)
				}
				return fleetdtest.DeviceCertificate(t, other, ask.CSR, did, enrollment.DeviceCertValidity)
			},
			reason: "broker-refused", connections: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := startCloud(t)
			d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")
			key, certificate, cas := d.State(t, "device.key"), d.State(t, "device.crt"), d.State(t, "ca.crt")

			// From here on the test answers the device in the fleet service's
			// place.
			fleet := playFleetService(t, c, d.DID)
			c.Service.Stop(t)
			fleet.TellToRenew(t)
			ask := fleet.Renewal(t, renewLimit)
			// The broker's own CA with it: the device still knows the broker.
			fleet.send(t, ask.Message.Respond(renewalAnswer(t, tt.certificate(t, c, d.DID, ask), string(c.Broker.CA.CertPEM()))))
			answered := time.Now()

			failed := qm.Wait(t, 10*time.Second, "renewal-failed", map[string]any{"did": d.DID})
			if failed.Fields["reason"] != tt.reason || failed.Fields["level"] != "warn" || failed.Fields["retry_seconds"] != float64(1) {
				t.Errorf("the line %s, want the level warn, the reason %s and the next request after 1 s", failed.Text, tt.reason)
			}

			// It is connected with the certificate it had within 10 s, and
			// that certificate is what it keeps.
			last := qm.WaitCount(t, 10*time.Second, tt.connections, "connected", map[string]any{"did": d.DID})[tt.connections-1]
			if took := last.At.Sub(answered); took > 10*time.Second {
				t.Errorf("the device was connected with the certificate it had %s after the answer, want within 10 s", took)
			}
			if tt.connections == 2 {
				refused := c.Broker.Log.With(map[string]any{"event": "refused", "reason": "untrusted", "common_name": d.DID})
				if len(refused) != 1 {
					t.Errorf("the broker refused %d connections of the device for an untrusted certificate, want the one with the new certificate; its log: %v", len(refused), brokerLines(c, d.DID))
				}
				eventually(t, time.Second, func() string {
					if n := len(c.Broker.Log.With(map[string]any{"event": "connected", "did": d.DID})); n != 2 {
						return fmt.Sprintf("the broker logged %d connections of the device, want the one it had and one more with the same certificate", n)
					}
					return ""
				})
			}
			if !bytes.Equal(d.State(t, "device.key"), key) || !bytes.Equal(d.State(t, "device.crt"), certificate) || !bytes.Equal(d.State(t, "ca.crt"), cas) {
				t.Errorf("the device changed its key, its certificate or its CA certificates for a certificate it cannot use")
			}
			keepsNoRenewalFiles(t, d)

			// It asks again, over the connection it has with that certificate.
			again := fleet.Renewal(t, time.Second+backOffLate)
			if again.Key.Equal(ask.Key) {
				t.Errorf("the device asked again for the key of the request that failed, want a new one")
			}
			if n := len(qm.Events("connected", nil)); n != tt.connections {
				t.Errorf("the device logged connected %d times, want %d", n, tt.connections)
			}
			if said := qm.Events("certificate-renewed", nil); len(said) != 0 {
				t.Errorf("the device says its certificate was renewed: %v", said)
			}
			if !qm.Running() {
				t.Fatalf("the app agent ended after a renewal that failed; its log:\n%s", qm.Log())
			}
		})
	}
}

func TestADeviceGoesBackToItsCertificateWhenTheCAsItWasAnsweredDoNotVerifyTheBroker(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")
	key, certificate, cas := d.State(t, "device.key"), d.State(t, "device.crt"), d.State(t, "ca.crt")

	// The test answers in the fleet service's place: a certificate the
	// broker would admit, with CA certificates the broker's own certificate
	// is not under. With them the device cannot make a connection at all.
	fleet := playFleetService(t, c, d.DID)
	c.Service.Stop(t)
	fleet.TellToRenew(t)
	ask := fleet.Renewal(t, renewLimit)
	other, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("make another CA: %v", err)
	}
	issued := fleetdtest.DeviceCertificate(t, c.Broker.CA, ask.CSR, d.DID, enrollment.DeviceCertValidity)
	fleet.send(t, ask.Message.Respond(renewalAnswer(t, issued, string(other.CertPEM()))))
	answered := time.Now()

	// It does not stay offline with them: the certificate it had still
	// works, and it is connected with that one again.
	failed := qm.Wait(t, 30*time.Second, "renewal-failed", map[string]any{"did": d.DID})
	if failed.Fields["reason"] != "broker-unreachable-with-new" || failed.Fields["level"] != "warn" || failed.Fields["retry_seconds"] != float64(1) {
		t.Errorf("the line %s, want the level warn, the reason broker-unreachable-with-new and the next request after 1 s", failed.Text)
	}
	last := qm.WaitCount(t, time.Second, 2, "connected", map[string]any{"did": d.DID})[1]
	if took := last.At.Sub(answered); took > 30*time.Second {
		t.Errorf("the device was connected with the certificate it had %s after the answer, want within 30 s", took)
	}
	if last.At.After(failed.At) {
		t.Errorf("the device said the renewal failed %s before it was connected with the certificate it had", last.At.Sub(failed.At))
	}
	if !bytes.Equal(d.State(t, "device.key"), key) || !bytes.Equal(d.State(t, "device.crt"), certificate) || !bytes.Equal(d.State(t, "ca.crt"), cas) {
		t.Errorf("the device changed its key, its certificate or its CA certificates for CA certificates it cannot reach the broker with")
	}
	keepsNoRenewalFiles(t, d)
	// The broker refused nothing: the device never came as far as showing
	// it the new certificate.
	if refused := c.Broker.Log.With(map[string]any{"event": "refused", "common_name": d.DID}); len(refused) != 0 {
		t.Errorf("the broker refused the device: %v", refused)
	}
	if said := qm.Events("broker-refused", nil); len(said) != 0 {
		t.Errorf("the device says the broker refused it: %v", said)
	}

	// It asks again, over the connection it has with that certificate.
	again := fleet.Renewal(t, time.Second+backOffLate)
	if again.Key.Equal(ask.Key) {
		t.Errorf("the device asked again for the key of the request that failed, want a new one")
	}
	if said := qm.Events("certificate-renewed", nil); len(said) != 0 {
		t.Errorf("the device says its certificate was renewed: %v", said)
	}
	if !qm.Running() {
		t.Fatalf("the app agent ended after a renewal that failed; its log:\n%s", qm.Log())
	}
}

func TestADeviceTakesABrokerThatCannotReadItsCAFileForOneItCannotReachAndNotForARefusal(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c)
	qm.Stop(t)
	file, err := os.ReadFile(c.Broker.CAFile)
	if err != nil {
		t.Fatalf("read the broker's CA file: %v", err)
	}
	if err := os.Remove(c.Broker.CAFile); err != nil {
		t.Fatalf("remove the broker's CA file: %v", err)
	}

	// The broker cannot verify the device's certificate, and has nothing
	// against it: the device must not take that for a refusal, for which it
	// would look at its seed, and give up a new certificate.
	qm = d.StartQM(t, "--outcome-interval-seconds", "1", "--retry-cap-seconds", "2")
	c.Broker.Log.Wait(t, connectLimit, map[string]any{"event": "ca-unreadable"})
	unreachable := qm.Wait(t, connectLimit, "broker-unreachable", nil)
	if unreachable.Fields["reason"] != "connect" {
		t.Errorf("the line %s, want the reason connect", unreachable.Text)
	}
	if said := qm.Events("broker-refused", nil); len(said) != 0 {
		t.Errorf("the device says the broker refused it: %v", said)
	}
	if refused := c.Broker.Log.With(map[string]any{"event": "refused", "common_name": d.DID}); len(refused) != 0 {
		t.Errorf("the broker refused the device: %v", refused)
	}

	// With the file back the device is admitted at its next attempt.
	if err := os.WriteFile(c.Broker.CAFile, file, 0o644); err != nil {
		t.Fatalf("write the broker's CA file back: %v", err)
	}
	qm.Wait(t, connectLimit, "connected", map[string]any{"did": d.DID})
	if said := qm.Events("broker-refused", nil); len(said) != 0 {
		t.Errorf("the device says the broker refused it: %v", said)
	}
}

func TestAnAgentStartedWithANewCertificateItNeverConnectedWithConnectsWithItAndKeepsIt(t *testing.T) {
	c := startCloud(t)
	d, qm, token := connectedDevice(t, c)
	qm.Stop(t)

	// What an agent leaves that wrote the answer to its request and was
	// stopped before it connected with it: the new key, a certificate for
	// it, and the CA certificates, each beside the one the device has. The
	// fleet service has recorded that certificate as the device's.
	csr, key := fleetdtest.SigningRequest(t, d.DID)
	issued := fleetdtest.DeviceCertificate(t, c.Broker.CA, csr, d.DID, enrollment.DeviceCertValidity)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("encode the new key: %v", err)
	}
	for name, content := range map[string]string{
		"device.key.next": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"ca.crt.next":     string(c.Broker.CA.CertPEM()),
		"device.crt.next": issued,
	} {
		d.write(t, filepath.Join(d.StateDir, name), content, 0o600)
	}

	qm = d.StartQM(t, "--outcome-interval-seconds", "1")
	connected := qm.Wait(t, connectLimit, "connected", map[string]any{"did": d.DID})
	renewed := qm.Wait(t, switchLimit, "certificate-renewed", map[string]any{"did": d.DID})
	if stored := privateKey(t, d.State(t, "device.key")); !stored.PublicKey.Equal(&key.PublicKey) {
		t.Errorf("device.key is not the new key the agent before it left")
	}
	if got := strings.TrimSpace(string(d.State(t, "device.crt"))); got != strings.TrimSpace(issued) {
		t.Errorf("device.crt is not the new certificate the agent before it left")
	}
	leaf := certificates(t, "device.crt", d.State(t, "device.crt"))[0]
	if said := renewed.Fields["not_after"]; said != leaf.NotAfter.UTC().Format(time.RFC3339) {
		t.Errorf("certificate-renewed names the expiry %v, want device.crt's, %s", said, leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	checkEnrolled(t, c, d, token)
	keepsNoRenewalFiles(t, d)
	// One connection, made with the new files: the agent did not connect
	// with the old ones first, and asked the fleet service for nothing.
	if n := len(qm.Events("connected", nil)); n != 1 || connected.At.After(renewed.At) {
		t.Errorf("the agent logged connected %d times, want once, before certificate-renewed", n)
	}
	if asked := qm.Events("renewal-requested", nil); len(asked) != 0 {
		t.Errorf("the agent asked for a new certificate: %v", asked)
	}

	// New files that are no key with its certificate are removed as before.
	qm.Stop(t)
	stray, _ := fleetdtest.SigningRequest(t, d.DID)
	for name, content := range map[string]string{
		"device.key.next": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"ca.crt.next":     string(c.Broker.CA.CertPEM()),
		"device.crt.next": fleetdtest.DeviceCertificate(t, c.Broker.CA, stray, d.DID, enrollment.DeviceCertValidity),
	} {
		d.write(t, filepath.Join(d.StateDir, name), content, 0o600)
	}
	qm = d.StartQM(t, "--outcome-interval-seconds", "1")
	qm.Wait(t, connectLimit, "connected", map[string]any{"did": d.DID})
	keepsNoRenewalFiles(t, d)
	if got := strings.TrimSpace(string(d.State(t, "device.crt"))); got != strings.TrimSpace(issued) {
		t.Errorf("the agent changed device.crt for a certificate that is not for the key beside it")
	}
}

func TestADeviceAsksAgainWithACappedBackOffWhenItsRequestForACertificateIsNotAnsweredOrFails(t *testing.T) {
	c := startCloud(t)
	d, qm, token := connectedDevice(t, c,
		"--retry-cap-seconds", "4", "--renewal-limit-seconds", "2", "--inventory-interval-seconds", "2")
	key, certificate := d.State(t, "device.key"), d.State(t, "device.crt")
	// The fleet service has answered the request the connection began with.
	// One it never answers would hold the request a nudge asks for until it
	// is given up, 5 s later, and a device late under load would miss the
	// wait for it.
	qm.Wait(t, reconcileLimit, "desired-state-taken", map[string]any{"did": d.DID, "why": "connected"})

	// From here on the test is the fleet side, and answers nothing at first.
	fleet := playFleetService(t, c, d.DID)
	c.Service.Stop(t)
	fleet.TellToRenew(t)
	first := fleet.Renewal(t, renewLimit)
	if first.Message.TTL != 2*time.Second {
		t.Errorf("the request for a new certificate lives %s, want the 2 s the device was started with", first.Message.TTL)
	}
	// It reconciles meanwhile: a nudge is acknowledged and followed by a
	// request for the desired state, while the other request waits.
	fleet.Nudge(t)

	// Each request is given up after 2 s, and the next follows after 1 s,
	// 2 s, 4 s and, at the cap, 4 s again.
	waits := []float64{1, 2, 4, 4}
	failures := qm.WaitCount(t, 21*time.Second+4*backOffLate, 4, "renewal-failed", map[string]any{"did": d.DID})
	for i, want := range waits {
		line := failures[i]
		if line.Fields["retry_seconds"] != want || line.Fields["reason"] != "no-answer" || line.Fields["level"] != "warn" {
			t.Errorf("failure %d is the line %s, want the level warn, the reason no-answer and the next request after %v s", i+1, line.Text, want)
		}
	}
	asks := qm.WaitCount(t, 4*time.Second+backOffLate, 5, "renewal-requested", map[string]any{"did": d.DID})
	for i, want := range waits {
		waitedBackOff(t, fmt.Sprintf("request %d", i+2), asks[i+1].At.Sub(asks[i].At), 2+want)
	}
	// A failed request, as one the fleet service has no signer for, is given
	// up at once and waited out the same.
	var fifth renewalAsk
	for range waits {
		fifth = fleet.Renewal(t, 5*time.Second)
	}
	fleet.send(t, fifth.Message.Refuse(uplink.StatusUnavailable, []byte(`{"message":"signer-unavailable"}`)))
	refused := qm.WaitCount(t, 5*time.Second, 5, "renewal-failed", map[string]any{"did": d.DID})[4]
	if refused.Fields["retry_seconds"] != float64(4) || refused.Fields["reason"] != "status-UNAVAILABLE" {
		t.Errorf("the failure after an answer with the status UNAVAILABLE is the line %s, want the reason status-UNAVAILABLE and the next request after 4 s", refused.Text)
	}
	if took := refused.At.Sub(asks[4].At); took > 2*time.Second {
		t.Errorf("the device gave a request up %s after it sent it, though it was answered that it failed", took)
	}

	// Through all of it the device is connected with the certificate it had,
	// and reports.
	fleet.Inventory(t, inventoryLimit, "while its requests for a certificate fail", func(map[string]any) bool { return true })
	if !bytes.Equal(d.State(t, "device.key"), key) || !bytes.Equal(d.State(t, "device.crt"), certificate) {
		t.Errorf("the device changed its key or its certificate though no request was answered with one")
	}
	keepsNoRenewalFiles(t, d)
	if n := len(qm.Events("connected", nil)); n != 1 {
		t.Errorf("the device logged connected %d times while its requests failed, want the once before", n)
	}
	if lost := qm.Events("broker-unreachable", nil); len(lost) != 0 {
		t.Errorf("the device lost its connection while its requests failed: %v", lost)
	}

	// An answer with a certificate ends it: the device connects with it.
	sixth := qm.WaitCount(t, 4*time.Second+backOffLate, 6, "renewal-requested", map[string]any{"did": d.DID})[5]
	waitedBackOff(t, "request 6", sixth.At.Sub(refused.At), 4)
	last := fleet.Renewal(t, 5*time.Second)
	fleet.send(t, last.Message.Respond(renewalAnswer(t,
		fleetdtest.DeviceCertificate(t, c.Broker.CA, last.CSR, d.DID, enrollment.DeviceCertValidity), string(c.Broker.CA.CertPEM()))))
	answered := time.Now()
	qm.Wait(t, switchLimit, "certificate-renewed", map[string]any{"did": d.DID})
	again := qm.WaitCount(t, time.Second, 2, "connected", map[string]any{"did": d.DID})[1]
	if took := again.At.Sub(answered); took > switchLimit {
		t.Errorf("the device was connected with its new certificate %s after the answer, want within %s", took, switchLimit)
	}
	checkRenewed(t, c, d, last, token)
	if n := len(qm.Events("renewal-failed", nil)); n != 5 {
		t.Errorf("the device said %d times that a renewal failed, want once for each of the 5 requests that brought no certificate", n)
	}
}

func TestADeviceWhoseCertificateHasExpiredIsRefusedByTheBrokerAndEnrollsAnewOnlyWithANewToken(t *testing.T) {
	c := startSigningCloud(t, fleetdtest.Config{})
	c.Signer.SetValidity(5 * time.Second)
	d, qm, _ := enrollingDevice(t, c, "--outcome-interval-seconds", "1", "--retry-cap-seconds", "2")
	qm.Wait(t, requestLimit, "enrollment-requested", nil)
	c.Fleetctl(t, "enrollment", "approve", d.DID)
	// The device asks for a new certificate as soon as it is connected, and
	// is to get none.
	c.Signer.Refuse("the test keeps the device from renewing")
	eventually(t, connectLimit, func() string {
		if !d.HasState("device.crt") {
			return "the approved device has stored no certificate; the app agent's log:\n" + qm.Log()
		}
		return ""
	})
	key, certificate := d.State(t, "device.key"), d.State(t, "device.crt")
	expires := certificates(t, "device.crt", certificate)[0].NotAfter

	// The broker looks at a certificate when a connection begins, and a
	// connection that began in time stays when the certificate runs out. So
	// the test waits until it has, and starts the broker anew: the device
	// has to connect again.
	time.Sleep(time.Until(expires) + time.Second)
	c.Broker.Stop(t)
	c.Broker.Start(t)
	refused := c.Broker.Log.Wait(t, 30*time.Second, map[string]any{"event": "refused", "reason": "expired", "common_name": d.DID})
	if refused["level"] != "warn" {
		t.Errorf("the broker's refusal has the level %v, want warn", refused["level"])
	}

	// The device is refused, as one the broker does not know, and tries
	// again with its back-off; it has nobody to ask for a certificate.
	asked, renewals := len(c.Asked.Of(d.DID, "")), len(qm.Events("renewal-requested", nil))
	had := len(qm.Events("broker-refused", nil))
	for _, line := range qm.WaitCount(t, 30*time.Second, had+3, "broker-refused", nil) {
		if wait, _ := line.Fields["retry_seconds"].(float64); line.Fields["level"] != "warn" || wait < 1 || wait > 2 {
			t.Errorf("the line %s, want the level warn and the next attempt after 1 s or 2 s", line.Text)
		}
	}
	connections := len(qm.Events("connected", nil))
	if connections > 1 {
		t.Errorf("the device logged connected %d times, want at most the once before its certificate ran out", connections)
	}
	admitted := 0
	for _, line := range brokerLines(c, d.DID) {
		switch {
		case line["event"] == "connected":
			admitted++
		case line["event"] == "refused" && line["reason"] != "expired":
			t.Errorf("the broker refused the device with the reason %v, want expired", line["reason"])
		}
	}
	if admitted != connections {
		t.Errorf("the broker admitted the device %d times, the device says %d", admitted, connections)
	}
	if now := len(c.Asked.Of(d.DID, "")); now != asked {
		t.Errorf("the refused device sent %d requests to the fleet service", now-asked)
	}
	if now := len(qm.Events("renewal-requested", nil)); now != renewals {
		t.Errorf("the refused device asked %d times for a new certificate", now-renewals)
	}
	if !bytes.Equal(d.State(t, "device.key"), key) || !bytes.Equal(d.State(t, "device.crt"), certificate) {
		t.Errorf("the refused device changed its key or its certificate")
	}
	if !qm.Running() {
		t.Fatalf("the app agent ended after the broker refused it; its log:\n%s", qm.Log())
	}

	// Nothing renews a certificate that ran out. The operator deletes the
	// device, and a new token in its seed, with the CA certificate of that
	// seed, brings it back through a new enrollment.
	c.Signer.Refuse("")
	c.Signer.SetValidity(enrollment.DeviceCertValidity)
	c.Fleetctl(t, "device", "delete", d.DID, "--confirm")
	token := c.Token(t).Token
	d.WriteSeed(t, c.Endpoint, c.CAFile, token)
	qm.WaitCount(t, 15*time.Second, 2, "enrollment-requested", map[string]any{"did": d.DID})
	keys := requestKeys(t, c, d.DID)
	if len(keys) != 2 || keys[1].Equal(keys[0]) {
		t.Fatalf("the fleet service took %d enrollment requests of the device, want one for each token, each for a key of its own", len(keys))
	}
	c.Fleetctl(t, "enrollment", "approve", d.DID)
	qm.WaitCount(t, connectLimit, connections+1, "connected", map[string]any{"did": d.DID})
	checkEnrolled(t, c, d, token)
	if left := time.Until(certificates(t, "device.crt", d.State(t, "device.crt"))[0].NotAfter); left < 364*day {
		t.Errorf("the certificate of the new enrollment expires in %s, want in about 365 days", left)
	}
}

func TestADeviceToldToRenewBecauseTheCAWasReplacedHoldsACertificateUnderTheNewCAAndBothCACertificates(t *testing.T) {
	// The fleet service looks at its CA file ten times a second, in place of
	// once a minute.
	c := startSigningCloud(t, fleetdtest.Config{CAPollInterval: 100 * time.Millisecond})
	c.Signer.SetValidity(300 * day)
	d, qm, token := connectedDevice(t, c)
	c.Signer.SetValidity(enrollment.DeviceCertValidity)
	// The fleet service has heard from the device: it is online.
	eventually(t, inventoryLimit, func() string {
		if state := c.Stored(t, d.DID).State; state != "online" {
			return "the connected device is " + state + ", want Online"
		}
		return ""
	})
	key := d.State(t, "device.key")
	if left := time.Until(certificates(t, "device.crt", d.State(t, "device.crt"))[0].NotAfter); left < 299*day {
		t.Fatalf("the device's certificate expires in %s, want in about 300 days: none it would renew by itself", left)
	}

	// cert-manager replaces the CA: the fleet service starts an overlap and
	// tells the device, which renews without waiting for its certificate's
	// last 30 days.
	old := c.Broker.CA
	next := c.Broker.ReplaceCA(t)
	replaced := time.Now()
	renewed := qm.Wait(t, 30*time.Second, "certificate-renewed", map[string]any{"did": d.DID})
	if took := renewed.At.Sub(replaced); took > 30*time.Second {
		t.Errorf("the device held its new certificate %s after the CA was replaced, want within 30 s", took)
	}
	qm.WaitCount(t, time.Second, 2, "connected", map[string]any{"did": d.DID})
	eventually(t, time.Second, func() string {
		if n := len(c.Broker.Log.With(map[string]any{"event": "connected", "did": d.DID})); n != 2 {
			return fmt.Sprintf("the broker logged %d connections of the device, want one with each certificate", n)
		}
		return ""
	})

	// Its certificate is under the new CA, for a new key.
	leaf := certificates(t, "device.crt", d.State(t, "device.crt"))[0]
	under := func(ca *pki.KeyPair) bool {
		roots := x509.NewCertPool()
		roots.AddCert(ca.Cert)
		_, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
		return err == nil
	}
	if !under(next) || under(old) {
		t.Errorf("device.crt does not verify under the new CA alone")
	}
	if bytes.Equal(d.State(t, "device.key"), key) {
		t.Errorf("the device kept the key it had, want a new one with the new certificate")
	}
	// It trusts both CAs: the broker's own certificate is still under the
	// old one.
	cas := certificates(t, "ca.crt", d.State(t, "ca.crt"))
	if len(cas) != 2 || !(cas[0].Equal(next.Cert) && cas[1].Equal(old.Cert) || cas[0].Equal(old.Cert) && cas[1].Equal(next.Cert)) {
		t.Errorf("ca.crt holds %d certificates, want the two of the new CA and the old one", len(cas))
	}
	checkEnrolled(t, c, d, token)
	keepsNoRenewalFiles(t, d)
	if shown := c.Stored(t, d.DID); shown.Certificate == nil || shown.Certificate.CA != pki.Fingerprint(next.Cert) || !shown.Certificate.NotAfter.Equal(leaf.NotAfter) {
		t.Errorf("the fleet service shows the certificate %+v, want the one the device holds, under the new CA", shown.Certificate)
	}
	if n := len(qm.Events("renewal-requested", nil)); n != 1 {
		t.Errorf("the device asked for a new certificate %d times, want once", n)
	}
	if failed := qm.Events("renewal-failed", nil); len(failed) != 0 {
		t.Errorf("the device said a renewal failed: %v", failed)
	}
	noneDropped(t, c, qm)
}

func TestADeviceLeftUnderTheOldCAIsRefusedByTheBrokerAfterTheOverlapAndComesBackOnlyThroughANewEnrollment(t *testing.T) {
	// The overlap lasts ten seconds in place of 30 days, and the fleet
	// service looks at its CA file and its clock ten times a second.
	const overlap = 10 * time.Second
	clock := &shiftedClock{}
	c := startSigningCloud(t, fleetdtest.Config{Now: clock.Now, CAPollInterval: 100 * time.Millisecond, CAOverlap: overlap})
	c.Signer.SetValidity(300 * day)
	d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")
	eventually(t, inventoryLimit, func() string {
		if state := c.Stored(t, d.DID).State; state != "online" {
			return "the connected device is " + state + ", want Online"
		}
		return ""
	})
	key, certificate := d.State(t, "device.key"), d.State(t, "device.crt")
	old := c.Broker.CA

	// The CA is replaced and the device is told to renew, but gets no
	// certificate for as long as the overlap lasts.
	c.Signer.Refuse("the test keeps the device from renewing")
	next := c.Broker.ReplaceCA(t)
	qm.Wait(t, overlap, "renewal-failed", nil)

	// The overlap ends: the broker closes the device's connection and
	// refuses the device from then on, as one whose CA it does not trust.
	closed := c.Broker.Log.Wait(t, overlap+30*time.Second, map[string]any{"event": "disconnected", "did": d.DID, "reason": "untrusted"})
	if closed["level"] != "warn" {
		t.Errorf("the broker logged the closed connection as %v, want a warning", closed)
	}
	refused := c.Broker.Log.Wait(t, 30*time.Second, map[string]any{"event": "refused", "reason": "untrusted", "common_name": d.DID})
	if refused["level"] != "warn" {
		t.Errorf("the broker's refusal has the level %v, want warn", refused["level"])
	}
	seen := c.Stored(t, d.DID).LastSeen
	asked, renewals := len(c.Asked.Of(d.DID, "")), len(qm.Events("renewal-requested", nil))
	had := len(qm.Events("broker-refused", nil))
	for _, line := range qm.WaitCount(t, 30*time.Second, had+3, "broker-refused", nil)[had:] {
		if wait, _ := line.Fields["retry_seconds"].(float64); line.Fields["level"] != "warn" || wait < 1 || wait > 2 {
			t.Errorf("the line %s, want the level warn and the next attempt after 1 s or 2 s", line.Text)
		}
	}
	connections := len(qm.Events("connected", nil))
	if connections != 1 {
		t.Errorf("the device logged connected %d times, want the once before the overlap ended", connections)
	}
	for _, line := range brokerLines(c, d.DID) {
		if line["event"] == "refused" && line["reason"] != "untrusted" {
			t.Errorf("the broker refused the device with the reason %v, want untrusted", line["reason"])
		}
	}

	// The fleet service hears nothing of the device any more and offers it
	// no certificate: the device has nobody to ask.
	if now := c.Stored(t, d.DID).LastSeen; seen == nil || now == nil || !now.Equal(*seen) {
		t.Errorf("the fleet service has a report of the refused device from %v, want its last one before the overlap ended, %v", now, seen)
	}
	if now := len(c.Asked.Of(d.DID, "")); now != asked {
		t.Errorf("the refused device sent %d requests to the fleet service", now-asked)
	}
	if now := len(qm.Events("renewal-requested", nil)); now != renewals {
		t.Errorf("the refused device asked %d times for a new certificate", now-renewals)
	}
	if !bytes.Equal(d.State(t, "device.key"), key) || !bytes.Equal(d.State(t, "device.crt"), certificate) {
		t.Errorf("the refused device changed its key or its certificate")
	}
	if !qm.Running() {
		t.Fatalf("the app agent ended after the broker refused it; its log:\n%s", qm.Log())
	}

	// The fleet service's address shows a certificate under the new CA from
	// here on, which is the only CA the operator is given.
	c.ListenAnew(t, next)
	var shown struct {
		Certificates []struct {
			PEM string `json:"pem"`
		} `json:"certificates"`
		Replacing bool `json:"replacing"`
	}
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "ca", "show"), &shown)
	if shown.Replacing || len(shown.Certificates) != 1 || !certificates(t, "the CA fleetctl ca show prints", []byte(shown.Certificates[0].PEM))[0].Equal(next.Cert) {
		t.Errorf("after the overlap fleetctl ca show prints replacing %v and %d certificates, want false and the new CA alone", shown.Replacing, len(shown.Certificates))
	}

	// Three minutes after its last report the device is Offline, still
	// recorded under the old CA.
	clock.Advance(181 * time.Second)
	var listed struct {
		Items []shownDevice `json:"items"`
	}
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "device", "list"), &listed)
	if len(listed.Items) != 1 || listed.Items[0].DID != d.DID || listed.Items[0].State != "offline" ||
		listed.Items[0].Certificate == nil || listed.Items[0].Certificate.CA != pki.Fingerprint(old.Cert) {
		t.Errorf("fleetctl device list shows %+v, want the device %s Offline with its certificate under the old CA, %s", listed.Items, d.DID, pki.Fingerprint(old.Cert))
	}

	// Only a deletion and a new enrollment bring it back: a new token in its
	// seed, with the new CA certificate. By then cert-manager has issued the
	// broker's certificate anew, which the broker shows without a restart.
	c.Signer.Refuse("")
	c.Signer.SetValidity(enrollment.DeviceCertValidity)
	c.Broker.ReissueCertificates(t, next)
	c.Fleetctl(t, "device", "delete", d.DID, "--confirm")
	token := c.Token(t).Token
	d.WriteSeed(t, c.Endpoint, c.CAFile, token)
	qm.WaitCount(t, 15*time.Second, 2, "enrollment-requested", map[string]any{"did": d.DID})
	c.Fleetctl(t, "enrollment", "approve", d.DID)
	qm.WaitCount(t, connectLimit, connections+1, "connected", map[string]any{"did": d.DID})
	checkEnrolled(t, c, d, token)
	leaf := certificates(t, "device.crt", d.State(t, "device.crt"))[0]
	roots := x509.NewCertPool()
	roots.AddCert(next.Cert)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("the certificate of the new enrollment does not verify under the new CA: %v", err)
	}
	if cas := certificates(t, "ca.crt", d.State(t, "ca.crt")); len(cas) != 1 || !cas[0].Equal(next.Cert) {
		t.Errorf("after the new enrollment ca.crt holds %d certificates, want the new CA alone", len(cas))
	}
	if bytes.Equal(d.State(t, "device.key"), key) {
		t.Errorf("the device enrolled anew with the key it had, want a new one")
	}
	eventually(t, inventoryLimit, func() string {
		stored := c.Stored(t, d.DID)
		if stored.State != "online" || stored.Certificate == nil || stored.Certificate.CA != pki.Fingerprint(next.Cert) {
			return fmt.Sprintf("the device enrolled anew is %s with the certificate %+v, want Online under the new CA", stored.State, stored.Certificate)
		}
		return ""
	})
}

// The whole way once, with nothing played: the fleet service issues, the
// broker carries, the device's three programs run, and the operator reads
// the outcome with fleetctl.
func TestADeviceAboutToExpireRenewsByItselfAndTheOperatorSeesItsNewExpiry(t *testing.T) {
	c := startSigningCloud(t, fleetdtest.Config{})
	c.Signer.SetValidity(20 * day)
	d, qm, _ := enrollingDevice(t, c, "--outcome-interval-seconds", "1")
	qm.Wait(t, requestLimit, "enrollment-requested", nil)
	c.Fleetctl(t, "enrollment", "approve", d.DID)
	c.Signer.SetValidity(enrollment.DeviceCertValidity)
	connected := qm.Wait(t, connectLimit, "connected", map[string]any{"did": d.DID})
	enrolled := requestKeys(t, c, d.DID)
	if len(enrolled) != 1 {
		t.Fatalf("the fleet service took %d enrollment requests of the device, want one", len(enrolled))
	}

	// Nobody does anything from here on.
	asked := qm.Wait(t, renewLimit, "renewal-requested", map[string]any{"did": d.DID})
	renewed := qm.Wait(t, switchLimit, "certificate-renewed", map[string]any{"did": d.DID})
	if took := renewed.At.Sub(connected.At); took > 60*time.Second {
		t.Errorf("the device held its new certificate %s after it first connected, want within 60 s", took)
	}
	eventually(t, time.Second, func() string {
		if n := len(c.Broker.Log.With(map[string]any{"event": "connected", "did": d.DID})); n != 2 {
			return fmt.Sprintf("the broker logged %d connections of the device, want a second one with the new certificate", n)
		}
		return ""
	})
	if took := time.Since(asked.At); took > switchLimit {
		t.Errorf("the broker had the device's second connection %s after the device asked, want within %s of the issue", took, switchLimit)
	}

	leaf := certificates(t, "device.crt", d.State(t, "device.crt"))[0]
	if leaf.Subject.CommonName != d.DID {
		t.Errorf("device.crt has the common name %q, want the DID %s", leaf.Subject.CommonName, d.DID)
	}
	if key, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok || key.Equal(enrolled[0]) {
		t.Errorf("device.crt is for the key the device enrolled with, want another")
	}
	if left := time.Until(leaf.NotAfter); left < 364*day || left > 366*day {
		t.Errorf("device.crt expires in %s, want in about 365 days", left)
	}

	// What the operator sees: the report over the new connection makes the
	// device Online, with the expiry of the certificate it now holds.
	eventually(t, inventoryLimit, func() string {
		shown := c.Show(t, d.DID)
		if shown.State != "online" {
			return fmt.Sprintf("fleetctl device show has the device %s, want Online", shown.State)
		}
		if shown.Certificate == nil || !shown.Certificate.NotAfter.Equal(leaf.NotAfter) {
			return fmt.Sprintf("fleetctl device show has the certificate %+v, want the one that expires at %s", shown.Certificate, leaf.NotAfter)
		}
		return ""
	})
	if got, want := c.audited(t, "device.certificate.renew"), "devices/"+d.DID; count(got, want) != 1 || len(got) != 1 {
		t.Errorf("the audit log holds device.certificate.renew on %v, want once on %s", got, want)
	}
	if got, want := c.audited(t, "enrollment.approve"), "enrollments/"+d.DID; count(got, want) != 1 || len(got) != 1 {
		t.Errorf("the audit log holds enrollment.approve on %v, want the one approval of the enrollment, on %s", got, want)
	}
}
