package device_test

// How a device enrolls: the QM agent, with the device's host side running,
// against the fleet service behind TLS, with the operator's decisions made
// by the built fleetctl.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/pki"
)

// requestLimit is how long a device has, from the QM agent's start, to send
// its enrollment request.
const requestLimit = 10 * time.Second

// enrollingDevice starts a device with a seed for c and a new enrollment
// token, its host side and its QM agent with args, and returns the device,
// the agent and the token.
func enrollingDevice(t *testing.T, c *cloud, args ...string) (*device, *process, string) {
	t.Helper()
	token := c.Token(t).Token
	d := newDevice(t)
	d.WriteSeed(t, c.Endpoint, c.CAFile, token)
	d.StartHost(t)
	return d, d.StartQM(t, args...), token
}

// architecture is the architecture a device on this machine names.
func architecture() string {
	if runtime.GOARCH == "arm64" {
		return "aarch64"
	}
	return "x86_64"
}

// privateKey parses the device's stored key: one PEM block that OpenSSL
// reads, PKCS#8 or SEC 1, with an ECDSA P-256 key.
func privateKey(t *testing.T, raw []byte) *ecdsa.PrivateKey {
	t.Helper()
	block, rest := pem.Decode(raw)
	if block == nil || len(strings.TrimSpace(string(rest))) != 0 {
		t.Fatalf("device.key is not one PEM block")
	}
	var key *ecdsa.PrivateKey
	switch block.Type {
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			t.Fatalf("device.key is not a PKCS#8 key: %v", err)
		}
		key, _ = parsed.(*ecdsa.PrivateKey)
	case "EC PRIVATE KEY":
		var err error
		if key, err = x509.ParseECPrivateKey(block.Bytes); err != nil {
			t.Fatalf("device.key is not a SEC 1 key: %v", err)
		}
	default:
		t.Fatalf("device.key is a PEM block %q, want PRIVATE KEY or EC PRIVATE KEY", block.Type)
	}
	if key == nil || key.Curve != elliptic.P256() {
		t.Fatalf("device.key is not an ECDSA P-256 key")
	}
	return key
}

// certificates parses every PEM certificate of raw.
func certificates(t *testing.T, name string, raw []byte) []*x509.Certificate {
	t.Helper()
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, raw = pem.Decode(raw)
		if block == nil {
			break
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatalf("%s holds a certificate that does not parse: %v", name, err)
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		t.Fatalf("%s holds no PEM certificate", name)
	}
	return certs
}

// checkEnrolled asserts what an approved device keeps: its certificate, for
// its DID and its stored key, valid under the CA certificates it stored; the
// broker's address it was told; and the SHA-256 of the token it enrolled
// with.
func checkEnrolled(t *testing.T, c *cloud, d *device, token string) {
	t.Helper()
	key := privateKey(t, d.State(t, "device.key"))
	leaf := certificates(t, "device.crt", d.State(t, "device.crt"))[0]
	if leaf.Subject.CommonName != d.DID {
		t.Errorf("device.crt has the common name %q, want the DID %s", leaf.Subject.CommonName, d.DID)
	}
	if public, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok || !public.Equal(&key.PublicKey) {
		t.Errorf("device.crt is not for the key of device.key")
	}
	roots := x509.NewCertPool()
	for _, ca := range certificates(t, "ca.crt", d.State(t, "ca.crt")) {
		roots.AddCert(ca)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("device.crt does not verify under the stored ca.crt: %v", err)
	}
	if got := strings.TrimSpace(string(d.State(t, "broker"))); got != c.Broker.URL {
		t.Errorf("broker holds %q, want the broker's address %s", got, c.Broker.URL)
	}
	sum := sha256.Sum256([]byte(token))
	if got := strings.TrimSpace(string(d.State(t, "token.sha256"))); got != hex.EncodeToString(sum[:]) {
		t.Errorf("token.sha256 holds %q, want the SHA-256 of the seed's token", got)
	}
}

func TestADeviceWithASeedAsksToEnrollAndIsPending(t *testing.T) {
	c := startCloud(t)
	d, qm, token := enrollingDevice(t, c)

	// The operator sees the request, under the device type of the image.
	eventually(t, 15*time.Second, func() string {
		request, found := c.Enrollment(t, d.DID)
		if !found {
			return "fleetctl enrollment list does not show " + d.DID + "; the QM agent's log:\n" + qm.Log()
		}
		if request.State != "Pending" || request.DeviceType != deviceType || request.Architecture != architecture() {
			t.Fatalf("fleetctl enrollment list shows %+v, want Pending, %s and %s", request, deviceType, architecture())
		}
		return ""
	})
	line := qm.Wait(t, time.Second, "enrollment-requested", map[string]any{"did": d.DID})
	if line.Fields["level"] != "info" {
		t.Errorf("enrollment-requested has the level %v, want info", line.Fields["level"])
	}

	sent := c.Asked.Of(d.DID, http.MethodPost)
	if len(sent) != 1 || sent[0].Status != http.StatusAccepted {
		t.Fatalf("the fleet service took %d enrollment requests of the device, want one answered 202: %+v", len(sent), sent)
	}
	if took := sent[0].At.Sub(qm.Started); took > requestLimit {
		t.Errorf("the request arrived %s after the QM agent's start, want within %s", took, requestLimit)
	}
	var body struct {
		Token        string `json:"token"`
		DID          string `json:"did"`
		DeviceType   string `json:"device_type"`
		Architecture string `json:"architecture"`
		CSR          string `json:"csr"`
	}
	if err := json.Unmarshal(sent[0].Body, &body); err != nil {
		t.Fatalf("the request's body is not JSON: %v", err)
	}
	if body.Token != token || body.DID != d.DID || body.DeviceType != deviceType || body.Architecture != architecture() {
		t.Errorf("the request names the DID %q, the device type %q and the architecture %q (the seed's token: %t), want %s, %s, %s and the token",
			body.DID, body.DeviceType, body.Architecture, body.Token == token, d.DID, deviceType, architecture())
	}

	// The key is stored for its owner alone, and the request is for it.
	key := privateKey(t, d.State(t, "device.key"))
	block, _ := pem.Decode([]byte(body.CSR))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		t.Fatalf("the request's csr is not a PEM certificate request")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatalf("the request's csr does not parse: %v", err)
	}
	if public, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok || !public.Equal(&key.PublicKey) {
		t.Errorf("the certificate request is not for the key of device.key")
	}
	info, err := os.Stat(filepath.Join(d.StateDir, "device.key"))
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Before(sent[0].At) {
		t.Errorf("device.key was written at %s, after the request arrived at %s", info.ModTime(), sent[0].At)
	}
	if d.HasState("device.crt") {
		t.Errorf("the device holds a certificate before any approval")
	}
}

func TestAPendingDeviceAsksForItsOutcomeAtTheInterval(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := enrollingDevice(t, c, "--outcome-interval-seconds", "1")
	qm.Wait(t, requestLimit, "enrollment-requested", nil)

	const window = 5 * time.Second
	from := time.Now()
	time.Sleep(window)
	var polls []exchange
	for _, e := range c.Asked.Of(d.DID, http.MethodGet) {
		if e.At.After(from) && e.At.Before(from.Add(window)) {
			polls = append(polls, e)
		}
	}
	if len(polls) < 4 || len(polls) > 6 {
		t.Errorf("the device asked for its outcome %d times in %s at an interval of 1 s, want 4 to 6", len(polls), window)
	}
	for _, e := range polls {
		if e.Status != http.StatusOK || e.State() != "Pending" {
			t.Errorf("a request for the outcome was answered %d %s, want 200 with the state Pending", e.Status, e.Answer)
		}
	}
	if sent := c.Asked.Of(d.DID, http.MethodPost); len(sent) != 1 {
		t.Errorf("the device sent %d enrollment requests, want one", len(sent))
	}
}

func TestAnApprovedDeviceStoresItsCertificateTheCAAndTheBrokersAddress(t *testing.T) {
	c := startCloud(t)
	d, qm, token := enrollingDevice(t, c, "--outcome-interval-seconds", "1")
	qm.Wait(t, requestLimit, "enrollment-requested", nil)

	c.Fleetctl(t, "enrollment", "approve", d.DID)
	// Two outcome intervals.
	line := qm.Wait(t, 2*time.Second, "enrolled", nil)
	if line.Fields["did"] != d.DID || line.Fields["broker"] != c.Broker.URL {
		t.Errorf("enrolled names %v and %v, want the DID and the broker's address", line.Fields["did"], line.Fields["broker"])
	}
	checkEnrolled(t, c, d, token)

	// An enrolled device has nothing left to ask the fleet service: not
	// when the next request for the outcome would be due either.
	asked := len(c.Asked.Of(d.DID, ""))
	time.Sleep(1500 * time.Millisecond)
	if now := len(c.Asked.Of(d.DID, "")); now != asked {
		t.Errorf("the enrolled device sent %d more requests to the fleet service", now-asked)
	}
}

func TestARejectedDeviceSaysWhyAsksLessOftenAndEnrollsOnceReopenedAndApproved(t *testing.T) {
	c := startCloud(t)
	d, qm, token := enrollingDevice(t, c, "--outcome-interval-seconds", "1", "--rejected-interval-seconds", "2")
	qm.Wait(t, requestLimit, "enrollment-requested", nil)

	c.Fleetctl(t, "enrollment", "deny", d.DID, "--reason", "unknown unit")
	line := qm.Wait(t, 2*time.Second, "enrollment-rejected", map[string]any{"reason": "unknown unit"})
	if line.Fields["level"] != "warn" {
		t.Errorf("enrollment-rejected has the level %v, want warn", line.Fields["level"])
	}

	// From the first answer that said Rejected on, the device asks every
	// 2 s: three such answers are two waits.
	rejected := func() []exchange {
		var found []exchange
		for _, e := range c.Asked.Of(d.DID, http.MethodGet) {
			if e.State() == "Rejected" {
				found = append(found, e)
			}
		}
		return found
	}
	eventually(t, 6*time.Second, func() string {
		if n := len(rejected()); n < 3 {
			return fmt.Sprintf("the device was told Rejected %d times, want 3", n)
		}
		return ""
	})
	answers := rejected()
	for i := 1; i < 3; i++ {
		if gap := answers[i].At.Sub(answers[i-1].At); gap < 1500*time.Millisecond || gap > 2500*time.Millisecond {
			t.Errorf("the rejected device asked again after %s, want 2 s", gap)
		}
	}
	if said := qm.Events("enrollment-rejected", nil); len(said) != 1 {
		t.Errorf("the device logged enrollment-rejected %d times for one rejection, want once", len(said))
	}

	c.Fleetctl(t, "enrollment", "reopen", d.DID)
	c.Fleetctl(t, "enrollment", "approve", d.DID)
	qm.Wait(t, 5*time.Second, "enrolled", nil)
	checkEnrolled(t, c, d, token)
}

func TestADeviceWhoseTokenIsRefusedStopsAskingAndKeepsRunning(t *testing.T) {
	c := startCloud(t)
	token := c.Token(t)
	c.Fleetctl(t, "enrollment", "token", "revoke", token.ID)
	d := newDevice(t)
	d.WriteSeed(t, c.Endpoint, c.CAFile, token.Token)
	d.StartHost(t)
	qm := d.StartQM(t, "--outcome-interval-seconds", "1", "--retry-cap-seconds", "1")

	line := qm.Wait(t, requestLimit, "enrollment-refused", map[string]any{"error_type": "invalid-enrollment-token"})
	if line.Fields["level"] != "error" {
		t.Errorf("enrollment-refused has the level %v, want error", line.Fields["level"])
	}
	before := c.Asked.ToDevices()
	if len(before) != 1 || before[0].Method != http.MethodPost || before[0].Status != http.StatusUnauthorized {
		t.Fatalf("the fleet service was asked %+v, want one enrollment request answered 401", before)
	}

	time.Sleep(5 * time.Second)
	if after := c.Asked.ToDevices(); len(after) != len(before) {
		t.Errorf("the device sent %d more requests after its token was refused: %+v", len(after)-len(before), after[len(before):])
	}
	if said := qm.Events("enrollment-refused", nil); len(said) != 1 {
		t.Errorf("the device logged enrollment-refused %d times, want once", len(said))
	}
	if !qm.Running() {
		t.Fatalf("the QM agent ended after its token was refused; its log:\n%s", qm.Log())
	}
	if code := qm.Stop(t); code != 0 {
		t.Errorf("the QM agent ended on SIGTERM with the exit code %d, want 0", code)
	}

	// The refusal holds for the token, not for the process that was told:
	// started again with the same seed, the agent sends nothing either.
	again := d.StartQM(t, "--outcome-interval-seconds", "1", "--retry-cap-seconds", "1")
	again.Wait(t, startLimit, "host-status", nil)
	// The request of an agent that forgot the refusal follows its host's
	// status at once.
	time.Sleep(time.Second)
	if after := c.Asked.ToDevices(); len(after) != len(before) {
		t.Errorf("started again, the device sent %d more requests with the token that was refused: %+v", len(after)-len(before), after[len(before):])
	}
	if code := again.Stop(t); code != 0 {
		t.Errorf("the QM agent that was started again ended on SIGTERM with the exit code %d, want 0", code)
	}
}

func TestADeviceRetriesAnUnreachableFleetServiceWithACappedBackOff(t *testing.T) {
	// The endpoint names a port nothing listens on yet.
	c := newCloud(t)
	d, qm, _ := enrollingDevice(t, c, "--retry-cap-seconds", "4")

	// The waits double from 1 s to the cap: 1, 2, 4, 4. Four failures say
	// the four waits and are the first three apart.
	failures := qm.WaitCount(t, requestLimit+8*time.Second, 4, "fleet-service-unreachable", map[string]any{"reason": "connect"})
	apart := func(attempt int, gap time.Duration, want float64) {
		t.Helper()
		if off := gap - time.Duration(want)*time.Second; off < -500*time.Millisecond || off > 500*time.Millisecond {
			t.Errorf("attempt %d came %s after the one before, want %v s", attempt, gap, want)
		}
	}
	waits := []float64{1, 2, 4, 4}
	for i, line := range failures {
		if line.Fields["level"] != "warn" {
			t.Errorf("fleet-service-unreachable has the level %v, want warn", line.Fields["level"])
		}
		if said := line.Fields["retry_seconds"]; said != waits[i] {
			t.Errorf("failure %d says the next attempt comes after %v s, want %v", i+1, said, waits[i])
		}
		if i > 0 {
			apart(i+1, line.At.Sub(failures[i-1].At), waits[i-1])
		}
	}
	if d.HasState("device.crt") {
		t.Errorf("the device holds a certificate without a fleet service")
	}

	// Once a fleet service listens there, the next attempt reaches it: the
	// fifth, after the fourth wait, which is the cap again.
	c.Listen(t, c.Broker.CA)
	requested := qm.Wait(t, 5*time.Second, "enrollment-requested", map[string]any{"did": d.DID})
	apart(5, requested.At.Sub(failures[3].At), waits[3])
	if sent := c.Asked.Of(d.DID, http.MethodPost); len(sent) != 1 || sent[0].Status != http.StatusAccepted {
		t.Errorf("the fleet service took %+v, want one enrollment request answered 202", sent)
	}
}

func TestADeviceSendsNothingToAFleetServiceWhoseCertificateIsNotUnderTheSeedsCA(t *testing.T) {
	c := newCloud(t)
	other, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("make another CA: %v", err)
	}
	c.Listen(t, other)
	d, qm, _ := enrollingDevice(t, c, "--retry-cap-seconds", "1")

	// Two attempts: the device tries again, and trusts the server no more
	// the second time.
	qm.WaitCount(t, requestLimit, 2, "fleet-service-unreachable", map[string]any{"reason": "untrusted-certificate"})
	if got := c.Asked.ToDevices(); len(got) != 0 {
		t.Errorf("the server the device does not trust was sent %d requests: %+v", len(got), got)
	}
	if said := qm.Events("enrollment-requested", nil); len(said) != 0 {
		t.Errorf("the device logged enrollment-requested without a server it trusts")
	}
	if d.HasState("device.crt") {
		t.Errorf("the device holds a certificate from a server it does not trust")
	}
}

func TestADeviceRetriesWhenTheFleetServiceAnswersWithAServerError(t *testing.T) {
	c := startCloud(t)
	token := c.Token(t).Token
	// The TLS proxy answers 502 for a fleet service that is not there.
	c.Service.Stop(t)
	d := newDevice(t)
	d.WriteSeed(t, c.Endpoint, c.CAFile, token)
	d.StartHost(t)
	qm := d.StartQM(t, "--retry-cap-seconds", "1")

	qm.WaitCount(t, requestLimit, 2, "fleet-service-unreachable", map[string]any{"reason": "status-502"})
	if said := qm.Events("enrollment-requested", nil); len(said) != 0 {
		t.Errorf("the device logged enrollment-requested for a request that was not taken")
	}
	if d.HasState("device.crt") || d.HasState("token.sha256") {
		t.Errorf("the device stored an enrollment the fleet service never took")
	}
}

func TestARestartedDeviceAsksForTheOutcomeOfTheRequestItSent(t *testing.T) {
	c := startCloud(t)
	d, qm, token := enrollingDevice(t, c, "--outcome-interval-seconds", "1")
	qm.Wait(t, requestLimit, "enrollment-requested", nil)
	key := d.State(t, "device.key")
	if code := qm.Stop(t); code != 0 {
		t.Fatalf("the QM agent ended on SIGTERM with the exit code %d, want 0", code)
	}
	asked := len(c.Asked.Of(d.DID, http.MethodGet))

	again := d.StartQM(t, "--outcome-interval-seconds", "1")
	// It asks with the key it has: the fleet service answers the outcome
	// only to the key of the request.
	eventually(t, requestLimit, func() string {
		polls := c.Asked.Of(d.DID, http.MethodGet)
		if len(polls) <= asked {
			return "the restarted device has not asked for its outcome; its log:\n" + again.Log()
		}
		if last := polls[len(polls)-1]; last.Status != http.StatusOK || last.State() != "Pending" {
			t.Fatalf("the restarted device's request for the outcome was answered %d %s, want 200 Pending", last.Status, last.Answer)
		}
		return ""
	})

	c.Fleetctl(t, "enrollment", "approve", d.DID)
	again.Wait(t, 2*time.Second, "enrolled", nil)
	checkEnrolled(t, c, d, token)

	if sent := c.Asked.Of(d.DID, http.MethodPost); len(sent) != 1 {
		t.Errorf("the fleet service received %d enrollment requests of the device, want the one before the restart", len(sent))
	}
	if said := again.Events("enrollment-requested", nil); len(said) != 0 {
		t.Errorf("the restarted device logged enrollment-requested again")
	}
	if string(d.State(t, "device.key")) != string(key) {
		t.Errorf("the restarted device replaced its key")
	}
}

// sameRequestTwice asserts that the fleet service took two enrollment
// requests of the device and that the second was the first sent again: the
// fleet service takes a request for a token that is used up only as a repeat
// of the one that used it.
func sameRequestTwice(t *testing.T, c *cloud, d *device) {
	t.Helper()
	sent := c.Asked.Of(d.DID, http.MethodPost)
	if len(sent) != 2 || sent[0].Status != http.StatusAccepted || sent[1].Status != http.StatusAccepted {
		t.Fatalf("the fleet service answered the device's enrollment requests %+v, want two answered 202", sent)
	}
	if string(sent[0].Body) != string(sent[1].Body) {
		t.Errorf("the device's second enrollment request is not its first sent again:\n%s\n%s", sent[0].Body, sent[1].Body)
	}
}

// approvalReaches asserts that the device asks for the outcome of its
// pending request, beyond the asked times it had before, and that the
// operator's approval reaches it.
func approvalReaches(t *testing.T, c *cloud, d *device, qm *process, token string, asked int) {
	t.Helper()
	eventually(t, requestLimit, func() string {
		polls := c.Asked.Of(d.DID, http.MethodGet)
		if len(polls) <= asked {
			return "the device has not asked for its outcome; its log:\n" + qm.Log()
		}
		if last := polls[len(polls)-1]; last.Status != http.StatusOK || last.State() != "Pending" {
			t.Fatalf("the device's request for the outcome was answered %d %s, want 200 Pending", last.Status, last.Answer)
		}
		return ""
	})
	c.Fleetctl(t, "enrollment", "approve", d.DID)
	qm.Wait(t, 2*time.Second, "enrolled", nil)
	checkEnrolled(t, c, d, token)
}

func TestADeviceThatNeverGotTheAnswerToItsRequestSendsTheSameRequestAgain(t *testing.T) {
	c := startCloud(t)
	// The fleet service takes the request, and its first answer is lost on
	// the way.
	lost := false
	c.Asked.Lose = func(e exchange) bool {
		if lost || e.Method != http.MethodPost || e.Status != http.StatusAccepted {
			return false
		}
		lost = true
		return true
	}
	d, qm, token := enrollingDevice(t, c, "--outcome-interval-seconds", "1")

	qm.Wait(t, requestLimit, "enrollment-requested", map[string]any{"did": d.DID})
	sameRequestTwice(t, c, d)
	approvalReaches(t, c, d, qm, token, 0)
	if said := qm.Events("enrollment-refused", nil); len(said) != 0 {
		t.Errorf("the device took its own request for one that was refused: %v", said[0].Text)
	}
}

func TestADeviceThatStoppedBeforeItNotedThatItsRequestWasTakenSendsTheSameRequestAgain(t *testing.T) {
	c := startCloud(t)
	d, qm, token := enrollingDevice(t, c, "--outcome-interval-seconds", "1")
	qm.Wait(t, requestLimit, "enrollment-requested", nil)
	key := d.State(t, "device.key")
	if code := qm.Stop(t); code != 0 {
		t.Fatalf("the QM agent ended on SIGTERM with the exit code %d, want 0", code)
	}
	// As an agent leaves its state that ends between the fleet service's
	// answer and the note of it.
	if err := os.Remove(filepath.Join(d.StateDir, "token.sha256")); err != nil {
		t.Fatalf("remove the note of the request: %v", err)
	}

	asked := len(c.Asked.Of(d.DID, http.MethodGet))
	again := d.StartQM(t, "--outcome-interval-seconds", "1")
	again.Wait(t, requestLimit, "enrollment-requested", map[string]any{"did": d.DID})
	sameRequestTwice(t, c, d)
	if string(d.State(t, "device.key")) != string(key) {
		t.Errorf("the device that was started again replaced the key of its pending request")
	}
	approvalReaches(t, c, d, again, token, asked)
	if said := again.Events("enrollment-refused", nil); len(said) != 0 {
		t.Errorf("the device took its own request for one that was refused: %v", said[0].Text)
	}
}
