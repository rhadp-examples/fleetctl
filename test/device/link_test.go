package device_test

// How an enrolled device holds its connection to the broker: the app agent
// with the certificate the fleet service issued, against the broker under
// the same CA, with the operator's decisions made by the built fleetctl.

import (
	"bytes"
	"context"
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

	"github.com/eclipse/paho.golang/paho"
	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/testutil"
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
// it, and returns once the app agent and the broker have both logged the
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
// the broker has closed the device's connection and the app agent has been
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
		t.Skip("lsof is not installed: the app agent's sockets cannot be listed")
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
		t.Fatalf("the app agent ended on SIGTERM with the exit code %d, want 0", code)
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
		t.Fatalf("the app agent ended on SIGTERM with the exit code %d, want 0", code)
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

func TestADeviceRefusesABrokerWhoseCertificateDoesNotNameItsAddress(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c)
	if code := qm.Stop(t); code != 0 {
		t.Fatalf("the app agent ended on SIGTERM with the exit code %d, want 0", code)
	}

	// Another broker under the fleet's CA, whose certificate names a host
	// the device does not connect to: any server the CA gave a certificate.
	cert, err := pki.NewServerCert(c.Broker.CA, time.Now(), []string{"elsewhere.example"}, nil)
	if err != nil {
		t.Fatalf("make the other broker's server certificate: %v", err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	if err := cert.Write(certFile, keyFile); err != nil {
		t.Fatalf("write the other broker's server certificate: %v", err)
	}
	said := &fleetdtest.Log{}
	other, err := broker.Start(broker.Options{
		Addr: "127.0.0.1:0", CertFile: certFile, KeyFile: keyFile, CAFile: c.Broker.CAFile, Log: said,
	})
	if err != nil {
		t.Fatalf("start the other broker: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if err := os.WriteFile(filepath.Join(d.StateDir, "broker"), []byte("tls://"+other.Addr()+"\n"), 0o600); err != nil {
		t.Fatalf("replace the stored address of the broker: %v", err)
	}

	wary := d.StartQM(t, "--retry-cap-seconds", "1")
	wary.WaitCount(t, restartLimit, 2, "broker-unreachable", nil)
	for _, event := range []string{"connected", "broker-refused"} {
		if n := len(wary.Events(event, nil)); n != 0 {
			t.Errorf("the device logged %s %d times: it took a server under its CA for the broker, whatever its certificate names", event, n)
		}
	}
	// A device that ends the TLS session never says who it is.
	for _, line := range said.Lines() {
		if line["did"] == d.DID || line["common_name"] == d.DID {
			t.Errorf("the other broker logged the device: %v", line)
		}
	}
}

func TestADeviceThatCannotLookUpTheBrokersNameSaysTheBrokerIsUnreachableNotThatItRefused(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c)
	if code := qm.Stop(t); code != 0 {
		t.Fatalf("the app agent ended on SIGTERM with the exit code %d, want 0", code)
	}

	// A name under .invalid is looked up in vain everywhere (RFC 6761): the
	// attempt fails on the device, before anything reaches a broker.
	if err := os.WriteFile(filepath.Join(d.StateDir, "broker"), []byte("tls://broker.invalid:8883\n"), 0o600); err != nil {
		t.Fatalf("replace the stored address of the broker: %v", err)
	}

	wary := d.StartQM(t, "--retry-cap-seconds", "1")
	failures := wary.WaitCount(t, restartLimit, 2, "broker-unreachable", nil)
	for _, line := range failures {
		if reason := line.Fields["reason"]; reason != "connect" {
			t.Errorf("broker-unreachable has the reason %v, want connect", reason)
		}
	}
	if n := len(wary.Events("broker-refused", nil)); n != 0 {
		t.Errorf("the device logged broker-refused %d times, when no broker was reached to refuse it", n)
	}
}

func TestADeviceRetriesABrokerThatIsAwayAndConnectsAgainOnceItIsBack(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")

	c.Broker.Stop(t)
	// The lost connection, and the attempts 1 s, 2 s and 2 s after it.
	failures := qm.WaitCount(t, 10*time.Second+3*backOffLate, 4, "broker-unreachable", nil)
	// The waits double from 1 s to the cap. An attempt at a port nothing
	// listens on fails at once, so the lines are as far apart as the waits.
	for i, want := range []float64{1, 2, 2} {
		if said := failures[i].Fields["retry_seconds"]; said != want {
			t.Errorf("failure %d says the next attempt comes after %v s, want %v", i+1, said, want)
		}
		waitedBackOff(t, fmt.Sprintf("attempt %d", i+1), failures[i+1].At.Sub(failures[i].At), want)
	}
	if reason := failures[0].Fields["reason"]; reason != "connection-lost" {
		t.Errorf("the first failure has the reason %v, want connection-lost", reason)
	}
	for _, line := range failures {
		if line.Fields["level"] != "warn" {
			t.Errorf("broker-unreachable has the level %v, want warn", line.Fields["level"])
		}
	}
	if !qm.Running() {
		t.Fatalf("the app agent ended while the broker was away; its log:\n%s", qm.Log())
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
		t.Errorf("the app agent ended on SIGTERM with the exit code %d, want 0", code)
	}
}

func TestADeletedDeviceIsDroppedAndRefusedByTheBrokerAndKeepsItsKeyAndCertificate(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")
	key, certificate := d.State(t, "device.key"), d.State(t, "device.crt")

	c.Fleetctl(t, "device", "delete", d.DID, "--confirm")
	// The limit runs from the command's answer, which is now.
	c.Broker.Log.Wait(t, dropLimit, map[string]any{"event": "disconnected", "did": d.DID, "reason": "not-enrolled"})

	// The device tries again with its back-off, and is told each time that
	// it is not authorized.
	asked := len(c.Asked.Of(d.DID, ""))
	refusals := qm.WaitCount(t, 15*time.Second, 3, "broker-refused", nil)
	for _, line := range refusals {
		if line.Fields["level"] != "warn" {
			t.Errorf("broker-refused has the level %v, want warn", line.Fields["level"])
		}
		// Not authorized (0x87), as the broker refuses a device it does not
		// list.
		if code := line.Fields["reason_code"]; code != float64(135) {
			t.Errorf("broker-refused has the reason code %v, want 135", code)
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
		t.Fatalf("the app agent ended after the broker refused it; its log:\n%s", qm.Log())
	}
	if code := qm.Stop(t); code != 0 {
		t.Errorf("the app agent ended on SIGTERM with the exit code %d, want 0", code)
	}
}

func TestADeletedDeviceStartedAgainWithANewTokenEnrollsWithANewKeyAndConnects(t *testing.T) {
	c := startCloud(t)
	d, qm, _ := connectedDevice(t, c, "--retry-cap-seconds", "2")
	deleteDevice(t, c, d, qm)
	if code := qm.Stop(t); code != 0 {
		t.Fatalf("the app agent ended on SIGTERM with the exit code %d, want 0", code)
	}
	old := privateKey(t, d.State(t, "device.key"))

	token := c.Token(t).Token
	d.WriteSeed(t, c.Endpoint, c.CAFile, token)
	again := d.StartQM(t, "--outcome-interval-seconds", "1")
	eventually(t, 15*time.Second, func() string {
		request, found := c.Enrollment(t, d.DID)
		if !found || request.State != "pending" {
			return "fleetctl enrollment list shows no pending request of " + d.DID + "; the app agent's log:\n" + again.Log()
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
			t.Errorf("the app agent listens on %s", s.Name)
			continue
		}
		_, remote, connected := strings.Cut(s.Name, "->")
		switch {
		case !connected:
			t.Errorf("the app agent holds the socket %s %s, which is no connection", s.Name, s.State)
		case remote == c.Broker.Addr:
			toBroker++
		case remote != fleetService:
			t.Errorf("the app agent holds a connection to %s, which is neither the fleet service %s nor the broker %s", remote, fleetService, c.Broker.Addr)
		}
	}
	if toBroker != 1 {
		t.Errorf("the app agent holds %d connections to the broker, want one; its sockets: %+v", toBroker, sockets)
	}
}

// retainedList returns what the broker holds as the retained list of
// enrolled devices: what a client with the fleet service's name is sent when
// it subscribes to the list's topic.
func retainedList(t *testing.T, c *cloud) []string {
	t.Helper()
	const patience = 5 * time.Second
	retained := make(chan []byte, 1)
	client, _, err := fleetdtest.ConnectMQTT(c.Broker.Addr, c.Broker.ClientTLS(c.Broker.ClientCert(t, broker.FleetService)), patience,
		&paho.Connect{ClientID: "retained-list", KeepAlive: 30, CleanStart: true},
		paho.ClientConfig{
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){
				func(r paho.PublishReceived) (bool, error) {
					if r.Packet.Topic == broker.ListTopic && r.Packet.Retain {
						select {
						case retained <- r.Packet.Payload:
						default:
						}
					}
					return true, nil
				},
			},
		})
	if err != nil {
		t.Fatalf("connect to the broker as %s: %v", broker.FleetService, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	defer func() { _ = client.Disconnect(&paho.Disconnect{}) }()
	if _, err := client.Subscribe(ctx, &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{
		{Topic: broker.ListTopic, QoS: 1},
	}}); err != nil {
		t.Fatalf("subscribe to %s: %v", broker.ListTopic, err)
	}
	select {
	case payload := <-retained:
		var list struct {
			Devices []string `json:"devices"`
		}
		if err := json.Unmarshal(payload, &list); err != nil {
			t.Fatalf("the retained message on %s is %q, no list of devices: %v", broker.ListTopic, payload, err)
		}
		return list.Devices
	case <-time.After(patience):
		t.Fatalf("the broker holds no retained message on %s", broker.ListTopic)
		return nil
	}
}

// The whole way of a device into the fleet, with nothing stood in for: the
// operator's token and approval through the built fleetctl, the three device
// programs with the link between the agents, the fleet service behind TLS,
// and the broker that admits the device by the certificate it was issued.
func TestADeviceEnrollsWithItsSeedAndConnectsToTheBrokerOnceTheOperatorApproves(t *testing.T) {
	c := startCloud(t)
	var issued struct {
		Items []enrollmentToken `json:"items"`
	}
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "enrollment", "token", "create"), &issued)
	if len(issued.Items) != 1 || issued.Items[0].Token == "" {
		t.Fatalf("fleetctl enrollment token create printed %d tokens, want one with its plaintext", len(issued.Items))
	}

	d := newDevice(t)
	d.WriteSeed(t, c.Endpoint, c.CAFile, issued.Items[0].Token)
	state, host := d.StartHost(t)
	qm := d.StartQM(t, "--outcome-interval-seconds", "1")

	eventually(t, 15*time.Second, func() string {
		r, ok := c.Enrollment(t, d.DID)
		if !ok || r.State != "pending" {
			return fmt.Sprintf("fleetctl enrollment list shows the request of %s as %+v, want it Pending", d.DID, r)
		}
		return ""
	})

	c.Fleetctl(t, "enrollment", "approve", d.DID)
	approved := time.Now()
	qm.Wait(t, connectLimit, "enrolled", map[string]any{"did": d.DID})
	qm.Wait(t, connectLimit-time.Since(approved), "connected", map[string]any{"did": d.DID})
	c.Broker.Log.Wait(t, connectLimit-time.Since(approved), map[string]any{"event": "connected", "did": d.DID})

	var listed struct {
		Items []struct {
			DID        string `json:"did"`
			DeviceType string `json:"device_type"`
		} `json:"items"`
	}
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "device", "list"), &listed)
	if len(listed.Items) != 1 || listed.Items[0].DID != d.DID || listed.Items[0].DeviceType != deviceType {
		t.Errorf("fleetctl device list shows %+v, want the device %s with the device type %s", listed.Items, d.DID, deviceType)
	}
	if devices := retainedList(t, c); len(devices) != 1 || devices[0] != d.DID {
		t.Errorf("the retained list of enrolled devices is %v, want [%s]", devices, d.DID)
	}

	for _, p := range []*process{qm, host, state} {
		if code := p.Stop(t); code != 0 {
			t.Errorf("%s ended on SIGTERM with the exit code %d, want 0; its log:\n%s", p.name, code, p.Log())
		}
	}
}
