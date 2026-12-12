package device_test

// How an enrolled device holds its connection to the broker: the QM agent
// with the certificate the fleet service issued, against the broker under
// the same CA, with the operator's decisions made by the built fleetctl.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/pki"
)

const (
	// connectLimit is how long a device has, from the operator's approval,
	// to be connected to the broker.
	connectLimit = 30 * time.Second
	// restartLimit is how long a device that starts with a stored
	// certificate has to be connected to the broker.
	restartLimit = 10 * time.Second
	// dropLimit is how long the broker has, from the answer to the
	// operator's deletion, to close the device's connection.
	dropLimit = 60 * time.Second
)

// connectedDevice starts a device as enrollingDevice does, with a request
// for the outcome every second and args after it, has the operator approve
// it, and returns once the QM agent and the broker have both logged the
// connection.
func connectedDevice(t *testing.T, c *cloud, args ...string) (*device, *process, string) {
	t.Helper()
	d, qm, token := enrollingDevice(t, c, append([]string{"--outcome-interval-seconds", "1"}, args...)...)
	qm.Wait(t, requestLimit, "enrollment-requested", nil)
	c.Fleetctl(t, "enrollment", "approve", d.DID)
	qm.Wait(t, connectLimit, "connected", map[string]any{"did": d.DID})
	c.Broker.Log.Wait(t, time.Second, map[string]any{"event": "connected", "did": d.DID})
	return d, qm, token
}

// deleteDevice has the operator delete a connected device, and returns once
// the broker has closed the device's connection and the QM agent has been
// refused.
func deleteDevice(t *testing.T, c *cloud, d *device, qm *process) {
	t.Helper()
	c.Fleetctl(t, "device", "delete", d.DID, "--confirm")
	c.Broker.Log.Wait(t, dropLimit, map[string]any{"event": "disconnected", "did": d.DID, "reason": "not-enrolled"})
	qm.Wait(t, 5*time.Second, "broker-refused", nil)
}

// brokerLines returns what the broker logged about a device, in order: the
// lines that name the DID as the device or as its certificate's common name.
func brokerLines(c *cloud, did string) []map[string]any {
	var found []map[string]any
	for _, line := range c.Broker.Log.Lines() {
		if line["did"] == did || line["common_name"] == did {
			found = append(found, line)
		}
	}
	return found
}

// requestKeys returns the public keys of the enrollment requests the fleet
// service took from a device, in order.
func requestKeys(t *testing.T, c *cloud, did string) []*ecdsa.PublicKey {
	t.Helper()
	var keys []*ecdsa.PublicKey
	for _, e := range c.Asked.Of(did, http.MethodPost) {
		if e.Status != http.StatusAccepted {
			continue
		}
		var body struct {
			CSR string `json:"csr"`
		}
		if err := json.Unmarshal(e.Body, &body); err != nil {
			t.Fatalf("an enrollment request's body is not JSON: %v", err)
		}
		block, _ := pem.Decode([]byte(body.CSR))
		if block == nil {
			t.Fatalf("an enrollment request's csr is not PEM")
		}
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil {
			t.Fatalf("an enrollment request's csr does not parse: %v", err)
		}
		key, ok := csr.PublicKey.(*ecdsa.PublicKey)
		if !ok {
			t.Fatalf("an enrollment request is for a %T, want an ECDSA key", csr.PublicKey)
		}
		keys = append(keys, key)
	}
	return keys
}

// socket is one network socket of a process, as lsof lists it.
type socket struct {
	// Name is the socket's addresses, "local->remote" for a connection, and
	// State what lsof says of it, "(LISTEN)" for one that listens.
	Name  string
	State string
}

// networkSockets lists the network sockets a process holds, as testkit's
// network_sockets does for the Rust tests. The test is skipped where lsof is
// not installed.
func networkSockets(t *testing.T, pid int) []socket {
	t.Helper()
	lsof, err := exec.LookPath("lsof")
	if err != nil {
		t.Skip("lsof is not installed: the QM agent's sockets cannot be listed")
	}
	// lsof exits 1 when it lists nothing, which is an answer.
	out, _ := exec.Command(lsof, "-a", "-n", "-P", "-i", "-p", strconv.Itoa(pid)).Output()
	var sockets []socket
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		for i, field := range fields {
			if (field == "TCP" || field == "UDP") && i+1 < len(fields) {
				sockets = append(sockets, socket{Name: fields[i+1], State: strings.Join(fields[i+2:], " ")})
				break
			}
		}
	}
	return sockets
}

func TestAnApprovedDeviceConnectsToTheBrokerAndAgainWhenItStartsWithItsStoredCertificate(t *testing.T) {
	c := startCloud(t)
	d, qm, token := enrollingDevice(t, c, "--outcome-interval-seconds", "1")
	qm.Wait(t, requestLimit, "enrollment-requested", nil)

	c.Fleetctl(t, "enrollment", "approve", d.DID)
	line := qm.Wait(t, connectLimit, "connected", map[string]any{"did": d.DID})
	if line.Fields["level"] != "info" || line.Fields["broker"] != c.Broker.URL {
		t.Errorf("connected has the level %v and names the broker %v, want info and %s", line.Fields["level"], line.Fields["broker"], c.Broker.URL)
	}
	// The broker admits a client by its certificate alone: it knows the
	// device by the common name of the certificate the agent showed.
	c.Broker.Log.Wait(t, time.Second, map[string]any{"event": "connected", "did": d.DID})
	checkEnrolled(t, c, d, token)
	if code := qm.Stop(t); code != 0 {
		t.Fatalf("the QM agent ended on SIGTERM with the exit code %d, want 0", code)
	}

	// A start with what the state directory holds needs no fleet service.
	asked := len(c.Asked.Of(d.DID, ""))
	again := d.StartQM(t)
	again.Wait(t, restartLimit, "connected", map[string]any{"did": d.DID})
	eventually(t, time.Second, func() string {
		if n := len(c.Broker.Log.With(map[string]any{"event": "connected", "did": d.DID})); n != 2 {
			return fmt.Sprintf("the broker logged %d connections of the device, want 2", n)
		}
		return ""
	})
	if now := len(c.Asked.Of(d.DID, "")); now != asked {
		t.Errorf("the device with a stored certificate sent %d requests to the fleet service", now-asked)
	}
	if code := again.Stop(t); code != 0 {
		t.Fatalf("the QM agent ended on SIGTERM with the exit code %d, want 0", code)
	}

	// The broker is trusted by the stored CA certificates and nothing else:
	// with another CA in their place the same broker is no broker to it.
	other, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("make another CA: %v", err)
	}
	if err := os.WriteFile(filepath.Join(d.StateDir, "ca.crt"), other.CertPEM(), 0o600); err != nil {
		t.Fatalf("replace the stored CA certificate: %v", err)
	}
	wary := d.StartQM(t, "--retry-cap-seconds", "1")
	wary.WaitCount(t, restartLimit, 2, "broker-unreachable", nil)
	if said := wary.Events("connected", nil); len(said) != 0 {
		t.Errorf("the device connected to a broker whose certificate is not under its stored CA")
	}
	if n := len(c.Broker.Log.With(map[string]any{"event": "connected", "did": d.DID})); n != 2 {
		t.Errorf("the broker logged %d connections of the device, want the 2 before the CA was replaced", n)
	}
}

func TestADeviceRetriesABrokerThatIsAwayAndConnectsAgainOnceItIsBack(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")

	c.Broker.Stop(t)
	// The lost connection, and the attempts 1 s and 2 s after it.
	failures := qm.WaitCount(t, 10*time.Second, 3, "broker-unreachable", nil)
	for _, line := range failures {
		if line.Fields["level"] != "warn" {
			t.Errorf("broker-unreachable has the level %v, want warn", line.Fields["level"])
		}
	}
	if !qm.Running() {
		t.Fatalf("the QM agent ended while the broker was away; its log:\n%s", qm.Log())
	}
	if said := qm.Events("connected", nil); len(said) != 1 {
		t.Fatalf("the device logged connected %d times with the broker away, want the once before", len(said))
	}

	// A broker that starts knows no device until the fleet service has
	// connected again and published its list.
	lists := len(c.Broker.Log.With(map[string]any{"event": "device-list"}))
	c.Broker.Start(t)
	eventually(t, 10*time.Second, func() string {
		if len(c.Broker.Log.With(map[string]any{"event": "device-list"})) == lists {
			return "the fleet service has not published its list to the broker that was started again"
		}
		return ""
	})
	listed := time.Now()
	again := qm.WaitCount(t, 5*time.Second, 2, "connected", map[string]any{"did": d.DID})[1]
	if took := again.At.Sub(listed); took > 5*time.Second {
		t.Errorf("the device was connected again %s after the broker knew it, want within 5 s", took)
	}
	eventually(t, time.Second, func() string {
		if n := len(c.Broker.Log.With(map[string]any{"event": "connected", "did": d.DID})); n != 2 {
			return fmt.Sprintf("the broker logged %d connections of the device, want 2", n)
		}
		return ""
	})

	// It ends when it is told to, with the broker away as well.
	failed := len(qm.Events("broker-unreachable", nil))
	c.Broker.Stop(t)
	qm.WaitCount(t, 5*time.Second, failed+1, "broker-unreachable", nil)
	if code := qm.Stop(t); code != 0 {
		t.Errorf("the QM agent ended on SIGTERM with the exit code %d, want 0", code)
	}
}

func TestADeletedDeviceIsDroppedAndRefusedByTheBrokerAndKeepsItsKeyAndCertificate(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")
	key, certificate := d.State(t, "device.key"), d.State(t, "device.crt")

	c.Fleetctl(t, "device", "delete", d.DID, "--confirm")
	deleted := time.Now()
	dropped := c.Broker.Log.Wait(t, dropLimit, map[string]any{"event": "disconnected", "did": d.DID, "reason": "not-enrolled"})
	if took := time.Since(deleted); took > dropLimit {
		t.Errorf("the broker closed the device's connection %s after the deletion, want within %s: %v", took, dropLimit, dropped)
	}

	// The device tries again with its back-off, and is told each time that
	// it is not authorized.
	asked := len(c.Asked.Of(d.DID, ""))
	refusals := qm.WaitCount(t, 15*time.Second, 3, "broker-refused", nil)
	for _, line := range refusals {
		if line.Fields["level"] != "warn" {
			t.Errorf("broker-refused has the level %v, want warn", line.Fields["level"])
		}
	}
	var after []map[string]any
	for _, line := range brokerLines(c, d.DID) {
		if after != nil || (line["event"] == "disconnected" && line["reason"] == "not-enrolled") {
			after = append(after, line)
		}
	}
	refused := 0
	for _, line := range after[1:] {
		switch line["event"] {
		case "connected":
			t.Errorf("the broker admitted the deleted device again: %v", line)
		case "refused":
			if line["reason"] != "not-enrolled" {
				t.Errorf("the broker refused the deleted device with the reason %v, want not-enrolled", line["reason"])
			}
			refused++
		}
	}
	if refused < len(refusals) {
		t.Errorf("the broker refused the deleted device %d times, the device says %d", refused, len(refusals))
	}
	if said := qm.Events("connected", nil); len(said) != 1 {
		t.Errorf("the device logged connected %d times, want the once before it was deleted", len(said))
	}

	// A device that is not enrolled any more has nothing to ask the fleet
	// service, and keeps what it has.
	if now := len(c.Asked.Of(d.DID, "")); now != asked {
		t.Errorf("the refused device sent %d requests to the fleet service", now-asked)
	}
	if !bytes.Equal(d.State(t, "device.key"), key) || !bytes.Equal(d.State(t, "device.crt"), certificate) {
		t.Errorf("the refused device changed its key or its certificate")
	}
	if !qm.Running() {
		t.Fatalf("the QM agent ended after the broker refused it; its log:\n%s", qm.Log())
	}
	if code := qm.Stop(t); code != 0 {
		t.Errorf("the QM agent ended on SIGTERM with the exit code %d, want 0", code)
	}
}

func TestADeletedDeviceStartedAgainWithANewTokenEnrollsWithANewKeyAndConnects(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")
	deleteDevice(t, c, d, qm)
	if code := qm.Stop(t); code != 0 {
		t.Fatalf("the QM agent ended on SIGTERM with the exit code %d, want 0", code)
	}
	old := privateKey(t, d.State(t, "device.key"))

	token := c.Token(t).Token
	d.WriteSeed(t, c.Endpoint, c.CAFile, token)
	again := d.StartQM(t, "--outcome-interval-seconds", "1")
	eventually(t, 15*time.Second, func() string {
		request, found := c.Enrollment(t, d.DID)
		if !found || request.State != "Pending" {
			return "fleetctl enrollment list shows no pending request of " + d.DID + "; the QM agent's log:\n" + again.Log()
		}
		return ""
	})
	keys := requestKeys(t, c, d.DID)
	if len(keys) != 2 {
		t.Fatalf("the fleet service took %d enrollment requests of the device, want one for each token", len(keys))
	}
	if keys[1].Equal(keys[0]) || keys[1].Equal(&old.PublicKey) {
		t.Errorf("the request with the new token is for the key of the request before it")
	}
	if now := privateKey(t, d.State(t, "device.key")); !now.PublicKey.Equal(keys[1]) {
		t.Errorf("device.key is not the key of the new request")
	}

	c.Fleetctl(t, "enrollment", "approve", d.DID)
	again.Wait(t, connectLimit, "connected", map[string]any{"did": d.DID})
	checkEnrolled(t, c, d, token)
	eventually(t, time.Second, func() string {
		if n := len(c.Broker.Log.With(map[string]any{"event": "connected", "did": d.DID})); n != 2 {
			return fmt.Sprintf("the broker logged %d connections of the device, want 2", n)
		}
		return ""
	})
}

func TestARefusedDeviceEnrollsAnewWhenItFindsANewTokenInItsSeed(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")
	deleteDevice(t, c, d, qm)
	old := privateKey(t, d.State(t, "device.key"))

	// The agent keeps running: it looks at its seed every 10 s while the
	// broker refuses it.
	token := c.Token(t).Token
	d.WriteSeed(t, c.Endpoint, c.CAFile, token)
	qm.WaitCount(t, 15*time.Second, 2, "enrollment-requested", map[string]any{"did": d.DID})
	keys := requestKeys(t, c, d.DID)
	if len(keys) != 2 {
		t.Fatalf("the fleet service took %d enrollment requests of the device, want one for each token", len(keys))
	}
	if keys[1].Equal(keys[0]) || keys[1].Equal(&old.PublicKey) {
		t.Errorf("the request with the new token is for the key of the request before it")
	}
	if d.HasState("device.crt") || d.HasState("broker") {
		t.Errorf("the device kept the certificate or the broker's address of the enrollment it discarded")
	}

	c.Fleetctl(t, "enrollment", "approve", d.DID)
	qm.WaitCount(t, connectLimit, 2, "connected", map[string]any{"did": d.DID})
	checkEnrolled(t, c, d, token)
}

func TestAConnectedDeviceHoldsNoSocketButToTheBrokerAndListensOnNone(t *testing.T) {
	c := startCloud(t)
	_, qm, _ := connectedDevice(t, c)

	fleetService := strings.TrimPrefix(c.Endpoint, "https://")
	sockets := networkSockets(t, qm.cmd.Process.Pid)
	toBroker := 0
	for _, s := range sockets {
		if strings.Contains(s.State, "LISTEN") {
			t.Errorf("the QM agent listens on %s", s.Name)
			continue
		}
		_, remote, connected := strings.Cut(s.Name, "->")
		switch {
		case !connected:
			t.Errorf("the QM agent holds the socket %s %s, which is no connection", s.Name, s.State)
		case remote == c.Broker.Addr:
			toBroker++
		case remote != fleetService:
			t.Errorf("the QM agent holds a connection to %s, which is neither the fleet service %s nor the broker %s", remote, fleetService, c.Broker.Addr)
		}
	}
	if toBroker != 1 {
		t.Errorf("the QM agent holds %d connections to the broker, want one; its sockets: %+v", toBroker, sockets)
	}
}
