package broker_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/pki"
)

// The DIDs of the tests' devices.
const (
	deviceD = "0123456789abcdef0123456789abcdef"
	deviceE = "fedcba9876543210fedcba9876543210"
)

// notAuthorized is the MQTT 5 reason code Not authorized.
const notAuthorized = 0x87

// patience is how long a test waits for something the broker has to do.
const patience = 5 * time.Second

// logLines collects what the broker logs.
type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// lines returns the complete lines logged so far, and fails the test when
// one of them is not a JSON object with an event and a level.
func (l *logLines) lines(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	text := l.buf.String()
	l.mu.Unlock()

	var lines []map[string]any
	for len(text) > 0 {
		raw, rest, complete := strings.Cut(text, "\n")
		if !complete {
			break
		}
		text = rest
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("log line %q is not one JSON object: %v", raw, err)
		}
		for _, key := range []string{"event", "level"} {
			if s, _ := line[key].(string); s == "" {
				t.Fatalf("log line %q has no %s", raw, key)
			}
		}
		lines = append(lines, line)
	}
	return lines
}

// with returns the logged lines that hold every field of want.
func (l *logLines) with(t *testing.T, want map[string]any) []map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range l.lines(t) {
		holds := true
		for key, value := range want {
			if line[key] != value {
				holds = false
			}
		}
		if holds {
			found = append(found, line)
		}
	}
	return found
}

// expect waits for a logged line that holds every field of want.
func (l *logLines) expect(t *testing.T, want map[string]any) map[string]any {
	t.Helper()
	var found []map[string]any
	waitFor(t, fmt.Sprintf("a log line with %v", want), func() bool {
		found = l.with(t, want)
		return len(found) > 0
	})
	return found[0]
}

// waitFor fails the test unless cond holds within patience.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("waited %s for %s", patience, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// testBroker is a broker on a port of its own with a CA of its own.
type testBroker struct {
	broker *broker.Broker
	ca     *pki.KeyPair
	caFile string
	// certFile and keyFile hold the broker's server certificate and its key.
	certFile string
	keyFile  string
	addr     string
	log      *logLines
}

// newCA makes a CA that is three years old, so that a certificate under it
// can have expired since.
func newCA(t *testing.T) *pki.KeyPair {
	t.Helper()
	ca, err := pki.NewCA(time.Now().Add(-3 * 365 * 24 * time.Hour))
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	return ca
}

// startBroker starts a broker on 127.0.0.1 and stops it when the test ends.
func startBroker(t *testing.T) *testBroker {
	t.Helper()
	return startBrokerNamed(t)
}

// startBrokerNamed starts a broker on 127.0.0.1 whose server certificate
// names that address and names, and stops it when the test ends.
func startBrokerNamed(t *testing.T, names ...string) *testBroker {
	t.Helper()
	return startBrokerWith(t, broker.Options{}, names...)
}

// startBrokerWith is startBrokerNamed for a broker with the limits of opts.
func startBrokerWith(t *testing.T, opts broker.Options, names ...string) *testBroker {
	t.Helper()
	ca := newCA(t)
	server, err := pki.NewServerCert(ca, time.Now(), names, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("NewServerCert: %v", err)
	}
	dir := t.TempDir()
	tb := &testBroker{ca: ca, caFile: filepath.Join(dir, "ca.crt"), log: &logLines{}}
	if err := ca.Write(tb.caFile, filepath.Join(dir, "ca.key")); err != nil {
		t.Fatalf("write the CA: %v", err)
	}
	certFile, keyFile := filepath.Join(dir, "broker.crt"), filepath.Join(dir, "broker.key")
	if err := server.Write(certFile, keyFile); err != nil {
		t.Fatalf("write the server certificate: %v", err)
	}

	tb.certFile, tb.keyFile = certFile, keyFile
	opts.Addr, opts.CertFile, opts.KeyFile, opts.CAFile, opts.Log = "127.0.0.1:0", certFile, keyFile, tb.caFile, tb.log
	b, err := broker.Start(opts)
	if err != nil {
		t.Fatalf("start the broker: %v", err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Errorf("stop the broker: %v", err)
		}
		if t.Failed() {
			tb.log.mu.Lock()
			defer tb.log.mu.Unlock()
			t.Logf("the broker's log:\n%s", tb.log.buf.String())
		}
	})
	tb.broker, tb.addr = b, b.Addr()
	return tb
}

// certFor issues a client certificate for commonName under ca, valid from
// now.
func certFor(t *testing.T, ca *pki.KeyPair, now time.Time, commonName string) *pki.KeyPair {
	t.Helper()
	cert, err := pki.NewClientCert(ca, now, commonName)
	if err != nil {
		t.Fatalf("NewClientCert: %v", err)
	}
	return cert
}

// message is a publication a client received.
type message struct{ topic, payload string }

// client is an MQTT 5 client of the tests.
type client struct {
	conn *tls.Conn
	paho *paho.Client

	mu       sync.Mutex
	messages []message
	// dropped receives the DISCONNECT the broker sent, if it sent one.
	dropped chan *paho.Disconnect
}

var clientIDs atomic.Int64

// newConnect is a CONNECT with a client id no other client of the test
// process uses.
func newConnect() *paho.Connect {
	return &paho.Connect{
		ClientID:   fmt.Sprintf("test-client-%d", clientIDs.Add(1)),
		KeepAlive:  30,
		CleanStart: true,
	}
}

// attempt connects with cert, or with no certificate when cert is nil, and
// returns the client when the broker admitted it. Otherwise it returns the
// CONNACK, if the broker sent one, and the error.
func (tb *testBroker) attempt(t *testing.T, cert *pki.KeyPair, connect *paho.Connect) (*client, *paho.Connack, error) {
	t.Helper()
	return tb.attemptAt(t, tb.addr, "127.0.0.1", cert, connect)
}

// attemptAt is attempt for a client that reaches the broker at addr and
// calls it name.
func (tb *testBroker) attemptAt(t *testing.T, addr, name string, cert *pki.KeyPair, connect *paho.Connect) (*client, *paho.Connack, error) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(tb.ca.Cert)
	cfg := &tls.Config{RootCAs: roots, ServerName: name}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{{Certificate: [][]byte{cert.Cert.Raw}, PrivateKey: cert.Key}}
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: patience}, "tcp", addr, cfg)
	if err != nil {
		return nil, nil, err
	}

	c := &client{conn: conn, dropped: make(chan *paho.Disconnect, 1)}
	c.paho = paho.NewClient(paho.ClientConfig{
		// A packet is several writes, and the client's keep-alive writes
		// beside the test's calls: without the lock of this wrapper a
		// PINGREQ lands in the middle of another packet.
		Conn:          packets.NewThreadSafeConn(conn),
		PacketTimeout: patience,
		OnPublishReceived: []func(paho.PublishReceived) (bool, error){
			func(r paho.PublishReceived) (bool, error) {
				c.mu.Lock()
				defer c.mu.Unlock()
				c.messages = append(c.messages, message{r.Packet.Topic, string(r.Packet.Payload)})
				return true, nil
			},
		},
		OnServerDisconnect: func(d *paho.Disconnect) {
			select {
			case c.dropped <- d:
			default:
			}
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	ack, err := c.paho.Connect(ctx, connect)
	if err != nil {
		conn.Close()
		return nil, ack, err
	}
	t.Cleanup(func() { _ = c.paho.Disconnect(&paho.Disconnect{}) })
	return c, ack, nil
}

// connect connects with a certificate for commonName under the broker's CA
// and fails the test unless the broker admits the client.
func (tb *testBroker) connect(t *testing.T, commonName string) *client {
	t.Helper()
	c, ack, err := tb.attempt(t, certFor(t, tb.ca, time.Now(), commonName), newConnect())
	if err != nil {
		t.Fatalf("connect as %s: %v (CONNACK %+v)", commonName, err, ack)
	}
	if ack.ReasonCode != 0 {
		t.Fatalf("connect as %s: CONNACK reason 0x%02X, want success", commonName, ack.ReasonCode)
	}
	return c
}

// publish publishes payload on topic and returns the broker's answer, which
// a publication with QoS 0 does not get.
func (c *client) publish(topic, payload string, qos byte, retain bool) (*paho.PublishResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	return c.paho.Publish(ctx, &paho.Publish{Topic: topic, Payload: []byte(payload), QoS: qos, Retain: retain})
}

// mustPublish publishes payload on topic with QoS 1 and fails the test
// unless the broker accepts it.
func (c *client) mustPublish(t *testing.T, topic, payload string) {
	t.Helper()
	if resp, err := c.publish(topic, payload, 1, false); err != nil {
		t.Fatalf("publish on %s: %v (PUBACK %+v)", topic, err, resp)
	}
}

// publishList publishes the enrolled DIDs as the fleet service does.
func (c *client) publishList(t *testing.T, dids ...string) {
	t.Helper()
	if dids == nil {
		dids = []string{}
	}
	payload, err := json.Marshal(map[string][]string{"devices": dids})
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := c.publish(broker.ListTopic, string(payload), 1, true); err != nil {
		t.Fatalf("publish the list %s: %v (PUBACK %+v)", payload, err, resp)
	}
}

// subscribe subscribes to filter and returns the broker's answer.
func (c *client) subscribe(filter string) (*paho.Suback, error) {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	return c.paho.Subscribe(ctx, &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: filter, QoS: 1}}})
}

func (c *client) mustSubscribe(t *testing.T, filter string) {
	t.Helper()
	if ack, err := c.subscribe(filter); err != nil {
		t.Fatalf("subscribe to %s: %v (SUBACK %+v)", filter, err, ack)
	}
}

func (c *client) received() []message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.messages)
}

// expectExactly waits until the client has received as many messages as
// want holds, and fails the test unless they are want, in that order. A test
// ends what it sends with a message of its own, so that a message the broker
// should have dropped would have arrived before it.
func (c *client) expectExactly(t *testing.T, who string, want ...message) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for len(c.received()) < len(want) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := c.received(); !slices.Equal(got, want) {
		t.Fatalf("%s received %v, want %v", who, got, want)
	}
}

// expectDropped waits for the broker to close the client's connection with
// the reason Not authorized, within limit.
func (c *client) expectDropped(t *testing.T, limit time.Duration) {
	t.Helper()
	select {
	case d := <-c.dropped:
		if d.ReasonCode != notAuthorized {
			t.Errorf("DISCONNECT reason 0x%02X, want 0x%02X", d.ReasonCode, notAuthorized)
		}
	case <-time.After(limit):
		t.Fatalf("the broker sent no DISCONNECT within %s", limit)
	}
	select {
	case <-c.paho.Done():
	case <-time.After(limit):
		t.Fatalf("the connection was not closed within %s", limit)
	}
}

// expectRefused fails the test unless a connection attempt ended in a
// CONNACK with the reason Not authorized.
func expectRefused(t *testing.T, c *client, ack *paho.Connack, err error) {
	t.Helper()
	if err == nil || c != nil {
		t.Fatalf("the broker admitted the client (CONNACK %+v)", ack)
	}
	if ack == nil {
		t.Fatalf("no CONNACK: %v", err)
	}
	if ack.ReasonCode != notAuthorized {
		t.Fatalf("CONNACK reason 0x%02X, want 0x%02X", ack.ReasonCode, notAuthorized)
	}
}

func TestAdmitsTheFleetServiceAndAnEnrolledDeviceAndLogsEachAsConnected(t *testing.T) {
	tb := startBroker(t)

	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)
	tb.connect(t, deviceD)

	var names []any
	waitFor(t, "two connected lines", func() bool {
		names = nil
		for _, line := range tb.log.with(t, map[string]any{"event": "connected"}) {
			names = append(names, line["common_name"])
		}
		return len(names) >= 2
	})
	if want := []any{broker.FleetService, deviceD}; !slices.Equal(names, want) {
		t.Errorf("connected lines name %v, want %v", names, want)
	}
	if refused := tb.log.with(t, map[string]any{"event": "refused"}); len(refused) > 0 {
		t.Errorf("the log holds refusals: %v", refused)
	}
}

func TestRefusesAConnectionItCannotAdmitAndLogsTheReason(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		// list is what the fleet service published before; nil is no list.
		list []string
		// cert makes the client's certificate; nil is a client without one.
		cert func(t *testing.T, tb *testBroker) *pki.KeyPair
		// handshake says that the TLS handshake fails, as it does for a
		// client that shows no certificate; otherwise the broker answers
		// the CONNECT with Not authorized, which tells a device that
		// shows a certificate that it was heard and refused.
		handshake  bool
		commonName string
		reason     string
	}{
		{
			name:      "no certificate",
			list:      []string{deviceD},
			handshake: true,
			reason:    "no-certificate",
		},
		{
			name: "a certificate under another CA",
			list: []string{deviceD},
			cert: func(t *testing.T, _ *testBroker) *pki.KeyPair {
				return certFor(t, newCA(t), now, deviceD)
			},
			commonName: deviceD,
			reason:     "untrusted",
		},
		{
			name: "an expired certificate",
			list: []string{deviceD},
			cert: func(t *testing.T, tb *testBroker) *pki.KeyPair {
				return certFor(t, tb.ca, now.Add(-2*365*24*time.Hour), deviceD)
			},
			commonName: deviceD,
			reason:     "expired",
		},
		{
			name: "a common name that is no enrolled DID",
			list: []string{deviceD},
			cert: func(t *testing.T, tb *testBroker) *pki.KeyPair {
				return certFor(t, tb.ca, now, deviceE)
			},
			commonName: deviceE,
			reason:     "not-enrolled",
		},
		{
			name: "a device before the first list",
			cert: func(t *testing.T, tb *testBroker) *pki.KeyPair {
				return certFor(t, tb.ca, now, deviceD)
			},
			commonName: deviceD,
			reason:     "no-device-list",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tb := startBroker(t)
			watcher := tb.connect(t, broker.FleetService)
			watcher.mustSubscribe(t, "#")
			var seen []message
			if tc.list != nil {
				watcher.publishList(t, tc.list...)
				seen = append(seen, message{broker.ListTopic, `{"devices":["` + deviceD + `"]}`})
			}

			var cert *pki.KeyPair
			if tc.cert != nil {
				cert = tc.cert(t, tb)
			}
			connect := newConnect()
			connect.WillMessage = &paho.WillMessage{Topic: deviceD + "/fleet", Payload: []byte("will"), QoS: 1}
			c, ack, err := tb.attempt(t, cert, connect)

			if tc.handshake {
				if err == nil || c != nil {
					t.Fatalf("the broker admitted the client (CONNACK %+v)", ack)
				}
				if ack != nil {
					t.Fatalf("the broker answered the CONNECT (reason 0x%02X); the TLS handshake should have failed", ack.ReasonCode)
				}
			} else {
				expectRefused(t, c, ack, err)
			}

			want := map[string]any{"event": "refused", "reason": tc.reason}
			if tc.commonName != "" {
				want["common_name"] = tc.commonName
			}
			line := tb.log.expect(t, want)
			if _, named := line["common_name"]; named && tc.commonName == "" {
				t.Errorf("the refusal %v names a common name; the client had no certificate", line)
			}
			if refused := tb.log.with(t, map[string]any{"event": "refused"}); len(refused) != 1 {
				t.Errorf("refused lines = %v, want the one refusal", refused)
			}
			if connected := tb.log.with(t, map[string]any{"event": "connected"}); len(connected) != 1 {
				t.Errorf("connected lines = %v, want the watcher's only", connected)
			}

			watcher.mustPublish(t, "tests/end", "end")
			watcher.expectExactly(t, "a subscriber of #", append(seen, message{"tests/end", "end"})...)
		})
	}
}

func TestDeliversBetweenADeviceAndTheFleetServiceOnTheDevicesOwnTopics(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)
	fleet.mustSubscribe(t, "+/fleet")
	device := tb.connect(t, deviceD)

	device.mustSubscribe(t, "fleet/"+deviceD)
	device.mustPublish(t, deviceD+"/fleet", "a")
	fleet.mustPublish(t, "fleet/"+deviceD, "b")

	fleet.expectExactly(t, "the fleet service", message{deviceD + "/fleet", "a"})
	device.expectExactly(t, "the device", message{"fleet/" + deviceD, "b"})
	if refused := tb.log.with(t, map[string]any{"event": "refused"}); len(refused) > 0 {
		t.Errorf("the log holds refusals: %v", refused)
	}
}

func TestRefusesADevicesPublicationsAndSubscriptionsOutsideItsOwnTopics(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD, deviceE)
	fleet.mustSubscribe(t, "#")
	// The list is retained, so the subscription delivers it.
	list := message{broker.ListTopic, `{"devices":["` + deviceD + `","` + deviceE + `"]}`}
	fleet.expectExactly(t, "the fleet service", list)
	other := tb.connect(t, deviceE)
	other.mustSubscribe(t, "fleet/"+deviceE)
	device := tb.connect(t, deviceD)

	refusal := func(topic string) map[string]any {
		return map[string]any{"event": "refused", "did": deviceD, "topic": topic, "reason": "not-your-topic"}
	}

	for _, topic := range []string{deviceE + "/fleet", "fleet/" + deviceD, broker.ListTopic, deviceD + "/other"} {
		t.Run("a publication on "+topic, func(t *testing.T) {
			resp, err := device.publish(topic, `{"devices":[]}`, 1, false)
			if err == nil {
				t.Fatalf("the broker accepted it (PUBACK %+v)", resp)
			}
			if resp == nil || resp.ReasonCode != notAuthorized {
				t.Fatalf("PUBACK %+v (%v), want the reason 0x%02X", resp, err, notAuthorized)
			}
			tb.log.expect(t, refusal(topic))
		})
	}

	t.Run("a publication the broker does not acknowledge", func(t *testing.T) {
		topic := deviceE + "/unacknowledged"
		if _, err := device.publish(topic, "x", 0, false); err != nil {
			t.Fatalf("publish with QoS 0: %v", err)
		}
		tb.log.expect(t, refusal(topic))
	})

	filters := []string{"fleet/" + deviceE, "#", "+/fleet", "fleet/+"}
	for _, filter := range filters {
		t.Run("a subscription to "+filter, func(t *testing.T) {
			ack, err := device.subscribe(filter)
			if err == nil {
				t.Fatalf("the broker accepted it (SUBACK %+v)", ack)
			}
			if ack == nil || len(ack.Reasons) != 1 || ack.Reasons[0] != notAuthorized {
				t.Fatalf("SUBACK %+v (%v), want the reason 0x%02X", ack, err, notAuthorized)
			}
			tb.log.expect(t, refusal(filter))
		})
	}

	// The refused subscriptions deliver nothing, the device is still
	// connected and still admitted, and the list it published was not taken.
	fleet.mustPublish(t, "fleet/"+deviceE, "for E")
	fleet.mustPublish(t, deviceE+"/fleet", "from E")
	device.mustSubscribe(t, "fleet/"+deviceD)
	fleet.mustPublish(t, "fleet/"+deviceD, "for D")
	device.mustPublish(t, deviceD+"/fleet", "from D")
	tb.connect(t, deviceD)

	device.expectExactly(t, "the device", message{"fleet/" + deviceD, "for D"})
	other.expectExactly(t, "the other device", message{"fleet/" + deviceE, "for E"})
	fleet.expectExactly(t, "the fleet service",
		list,
		message{"fleet/" + deviceE, "for E"},
		message{deviceE + "/fleet", "from E"},
		message{"fleet/" + deviceD, "for D"},
		message{deviceD + "/fleet", "from D"},
	)
	select {
	case d := <-device.dropped:
		t.Errorf("the broker disconnected the device (reason 0x%02X)", d.ReasonCode)
	default:
	}
}

func TestDisconnectsADeviceThatLeftTheListAndAdmitsItAgainOnceListed(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD, deviceE)
	device := tb.connect(t, deviceD)
	other := tb.connect(t, deviceE)

	fleet.publishList(t, deviceE)

	device.expectDropped(t, 2*time.Second)
	tb.log.expect(t, map[string]any{"event": "disconnected", "did": deviceD, "reason": "not-enrolled"})
	c, ack, err := tb.attempt(t, certFor(t, tb.ca, time.Now(), deviceD), newConnect())
	expectRefused(t, c, ack, err)
	tb.log.expect(t, map[string]any{"event": "refused", "common_name": deviceD, "reason": "not-enrolled"})

	// The device that is still listed was left alone.
	other.mustPublish(t, deviceE+"/fleet", "still here")

	fleet.publishList(t)
	other.expectDropped(t, 2*time.Second)

	fleet.publishList(t, deviceD)
	again := tb.connect(t, deviceD)
	again.mustPublish(t, deviceD+"/fleet", "back")
}

func TestKeepsTheListWhenTheFleetServicePublishesOneItCannotRead(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)
	device := tb.connect(t, deviceD)

	for _, payload := range []string{"", "not JSON", `{"devices":"all"}`, `{}`, `{"devices":null}`} {
		resp, err := fleet.publish(broker.ListTopic, payload, 1, true)
		if err == nil {
			t.Errorf("the broker accepted the list %q (PUBACK %+v)", payload, resp)
		}
	}

	tb.log.expect(t, map[string]any{"event": "refused", "common_name": broker.FleetService, "topic": broker.ListTopic, "reason": "invalid-device-list"})
	device.mustPublish(t, deviceD+"/fleet", "still here")
	tb.connect(t, deviceD)
}

func TestReadsTheCAFileAnewForEachConnection(t *testing.T) {
	tb := startBroker(t)
	tb.connect(t, broker.FleetService)

	next := newCA(t)
	if err := next.Write(tb.caFile, filepath.Join(t.TempDir(), "ca.key")); err != nil {
		t.Fatalf("replace the CA file: %v", err)
	}

	c, ack, err := tb.attempt(t, certFor(t, next, time.Now(), broker.FleetService), newConnect())
	if err != nil {
		t.Fatalf("connect with a certificate under the file's new CA: %v (CONNACK %+v)", err, ack)
	}
	c.mustPublish(t, "tests/admitted", "x")
	if c, _, err := tb.attempt(t, certFor(t, tb.ca, time.Now(), broker.FleetService), newConnect()); err == nil || c != nil {
		t.Fatalf("the broker admitted a certificate under the CA the file no longer holds")
	}
	tb.log.expect(t, map[string]any{"event": "refused", "common_name": broker.FleetService, "reason": "untrusted"})
}

// publishListWithCAs publishes the enrolled DIDs with the CA certificates
// cas, as the fleet service does, and returns the broker's answer.
func (c *client) publishListWithCAs(cas any, dids ...string) (*paho.PublishResponse, error) {
	payload, err := json.Marshal(map[string]any{"devices": dids, "cas": cas})
	if err != nil {
		return nil, err
	}
	return c.publish(broker.ListTopic, string(payload), 1, true)
}

func TestAdmitsACertificateUnderACAOfTheFleetServicesListBesideTheCAsOfItsFile(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	other, third := newCA(t), newCA(t)
	under := func(ca *pki.KeyPair) (*client, *paho.Connack, error) {
		t.Helper()
		return tb.attempt(t, certFor(t, ca, time.Now(), deviceD), newConnect())
	}
	admitted := func(what string, ca *pki.KeyPair) {
		t.Helper()
		if c, ack, err := under(ca); err != nil || c == nil {
			t.Fatalf("a device with a certificate under %s is not admitted: %v (CONNACK %+v)", what, err, ack)
		}
	}
	refused := func(ca *pki.KeyPair) {
		t.Helper()
		c, ack, err := under(ca)
		expectRefused(t, c, ack, err)
	}

	// A list without CAs: the file's alone count.
	fleet.publishList(t, deviceD)
	admitted("the CA of the file", tb.ca)
	refused(other)
	tb.log.expect(t, map[string]any{"event": "refused", "common_name": deviceD, "reason": "untrusted"})

	// With a list that names two CAs, a certificate under either of them
	// or under the file's is admitted, from the next connection on.
	both := string(other.CertPEM()) + string(third.CertPEM())
	if resp, err := fleet.publishListWithCAs(both, deviceD); err != nil {
		t.Fatalf("publish a list with two CA certificates: %v (PUBACK %+v)", err, resp)
	}
	tb.log.expect(t, map[string]any{"event": "device-list", "devices": float64(1), "cas": float64(2)})
	admitted("the first CA of the list", other)
	admitted("the second CA of the list", third)
	admitted("the CA of the file", tb.ca)
	if c, _, err := under(newCA(t)); err == nil || c != nil {
		t.Fatalf("the broker admitted a certificate under a CA that is neither in its file nor in the list")
	}

	// A list whose cas are not PEM certificates is refused whole: the list
	// before it stays, with its CAs.
	key, err := other.KeyPEM()
	if err != nil {
		t.Fatalf("encode a key: %v", err)
	}
	for name, cas := range map[string]any{
		"a text that is no PEM":       "the CA",
		"a PEM block that is a key":   string(key),
		"a certificate and more text": string(other.CertPEM()) + "and more",
		"a certificate cut short":     string(other.CertPEM()[:len(other.CertPEM())/2]),
		"a number":                    7,
		"an array":                    []string{string(other.CertPEM())},
	} {
		if resp, err := fleet.publishListWithCAs(cas); err == nil {
			t.Errorf("the broker accepted a list whose cas is %s (PUBACK %+v)", name, resp)
		}
	}
	tb.log.expect(t, map[string]any{"event": "refused", "common_name": broker.FleetService, "topic": broker.ListTopic, "reason": "invalid-device-list"})
	admitted("a CA of the list before the ones it refused", third)

	// A list without CAs again: the broker trusts its file alone.
	fleet.publishList(t, deviceD)
	refused(other)
	admitted("the CA of the file", tb.ca)
}

func TestClosesTheConnectionsUnderACAThatLeftTheFleetServicesListAndRefusesThemFromThenOn(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	old := newCA(t)
	if resp, err := fleet.publishListWithCAs(string(old.CertPEM()), deviceD, deviceE); err != nil {
		t.Fatalf("publish a list with the old CA: %v (PUBACK %+v)", err, resp)
	}
	underOld := func(commonName string) (*client, *paho.Connack, error) {
		t.Helper()
		return tb.attempt(t, certFor(t, old, time.Now(), commonName), newConnect())
	}
	// A device under the old CA, one under the CA of the file, and a
	// connection of the fleet service whose certificate is still under the
	// old CA, as it is until cert-manager has issued it anew.
	left, ack, err := underOld(deviceD)
	if err != nil {
		t.Fatalf("a device under a CA of the list is not admitted: %v (CONNACK %+v)", err, ack)
	}
	renewed := tb.connect(t, deviceE)
	service, ack, err := underOld(broker.FleetService)
	if err != nil {
		t.Fatalf("the fleet service under a CA of the list is not admitted: %v (CONNACK %+v)", err, ack)
	}
	fleet.mustSubscribe(t, "+/fleet")

	// The next list names the old CA no more: the device under it is cut
	// off, with a reason of its own.
	fleet.publishList(t, deviceD, deviceE)
	left.expectDropped(t, patience)
	closed := tb.log.expect(t, map[string]any{"event": "disconnected", "did": deviceD, "reason": "untrusted"})
	if closed["level"] != "warn" {
		t.Errorf("the closed connection is logged as %v, want a warning", closed)
	}

	// The device under a CA that still counts stays, and so does the fleet
	// service's connection: cut off, it could not come back before its
	// certificate is issued anew, and nobody else tells the broker its list.
	renewed.mustPublish(t, deviceE+"/fleet", "still here")
	fleet.expectExactly(t, "the fleet service", message{deviceE + "/fleet", "still here"})
	service.publishList(t, deviceD, deviceE)
	for _, name := range []string{deviceE, broker.FleetService} {
		if lines := tb.log.with(t, map[string]any{"event": "disconnected", "common_name": name}); len(lines) != 0 {
			t.Errorf("the broker closed a connection of %s: %v", name, lines)
		}
	}
	if lines := tb.log.with(t, map[string]any{"event": "disconnected", "reason": "not-enrolled"}); len(lines) != 0 {
		t.Errorf("the broker logged a connection closed for its CA as one of a device that is not enrolled: %v", lines)
	}

	// From then on a certificate under the old CA is refused, the fleet
	// service's too.
	c, ack, err := underOld(deviceD)
	expectRefused(t, c, ack, err)
	tb.log.expect(t, map[string]any{"event": "refused", "common_name": deviceD, "reason": "untrusted"})
	c, ack, err = underOld(broker.FleetService)
	expectRefused(t, c, ack, err)

	// A list that names the same CAs as the one before closes nothing.
	fleet.publishList(t, deviceD, deviceE)
	renewed.mustPublish(t, deviceE+"/fleet", "and here")
	fleet.expectExactly(t, "the fleet service", message{deviceE + "/fleet", "still here"}, message{deviceE + "/fleet", "and here"})
}

func TestServesTheServerCertificateOfItsFilesAsTheyAreAtEachConnection(t *testing.T) {
	tb := startBroker(t)
	// served is the certificate the broker shows a client that trusts ca
	// alone.
	served := func(ca *pki.KeyPair) (*x509.Certificate, error) {
		roots := x509.NewCertPool()
		roots.AddCert(ca.Cert)
		shown := certFor(t, tb.ca, time.Now(), deviceD)
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: patience}, "tcp", tb.addr, &tls.Config{
			RootCAs: roots, ServerName: "127.0.0.1",
			Certificates: []tls.Certificate{{Certificate: [][]byte{shown.Cert.Raw}, PrivateKey: shown.Key}},
		})
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		return conn.ConnectionState().PeerCertificates[0], nil
	}
	first, err := served(tb.ca)
	if err != nil {
		t.Fatalf("the broker's certificate does not verify under its CA: %v", err)
	}

	// cert-manager issues the certificate anew, under another CA: the next
	// connection is shown that one, without a restart.
	next := newCA(t)
	reissued, err := pki.NewServerCert(next, time.Now(), nil, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("NewServerCert: %v", err)
	}
	if err := reissued.Write(tb.certFile, tb.keyFile); err != nil {
		t.Fatalf("write the certificate issued anew: %v", err)
	}
	second, err := served(next)
	if err != nil {
		t.Fatalf("after its files were replaced the broker's certificate does not verify under the new CA: %v", err)
	}
	if !second.Equal(reissued.Cert) || second.Equal(first) {
		t.Errorf("the broker shows the certificate with the serial %s, want the one issued anew, %s", second.SerialNumber, reissued.Cert.SerialNumber)
	}

	// Files that cannot be used leave the certificate the broker last read,
	// and are logged.
	if err := os.WriteFile(tb.certFile, []byte("no certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	third, err := served(next)
	if err != nil {
		t.Fatalf("with a certificate file that cannot be read the broker takes no connection: %v", err)
	}
	if !third.Equal(reissued.Cert) {
		t.Errorf("with a certificate file that cannot be read the broker shows the certificate with the serial %s, want the one it last read, %s", third.SerialNumber, reissued.Cert.SerialNumber)
	}
	line := tb.log.expect(t, map[string]any{"event": "certificate-unreadable"})
	if line["level"] != "error" || line["error"] == nil {
		t.Errorf("the unreadable certificate is logged as %v, want an error that says what is wrong", line)
	}
}

func TestKeepsClientsWithOneClientIDAndDifferentCertificatesApart(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD, deviceE)
	fleet.mustSubscribe(t, "+/fleet")

	connectAs := func(commonName string) *client {
		connect := newConnect()
		connect.ClientID = "one-client-id"
		c, ack, err := tb.attempt(t, certFor(t, tb.ca, time.Now(), commonName), connect)
		if err != nil {
			t.Fatalf("connect as %s: %v (CONNACK %+v)", commonName, err, ack)
		}
		return c
	}
	first := connectAs(deviceD)
	first.mustSubscribe(t, "fleet/"+deviceD)
	second := connectAs(deviceE)
	second.mustSubscribe(t, "fleet/"+deviceE)

	// Neither took the other's session over: both are connected and each
	// receives what is published for it.
	fleet.mustPublish(t, "fleet/"+deviceD, "for D")
	fleet.mustPublish(t, "fleet/"+deviceE, "for E")
	first.mustPublish(t, deviceD+"/fleet", "from D")
	second.mustPublish(t, deviceE+"/fleet", "from E")

	first.expectExactly(t, "the first client", message{"fleet/" + deviceD, "for D"})
	second.expectExactly(t, "the second client", message{"fleet/" + deviceE, "for E"})
	fleet.expectExactly(t, "the fleet service", message{deviceD + "/fleet", "from D"}, message{deviceE + "/fleet", "from E"})
	select {
	case d := <-first.dropped:
		t.Errorf("the broker disconnected the first client (reason 0x%02X)", d.ReasonCode)
	default:
	}
}

func TestSendsADevicesWillOnItsOwnTopicOnly(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD, deviceE)
	fleet.mustSubscribe(t, "+/+")
	// The list is retained, so the subscription delivers it.
	list := message{broker.ListTopic, `{"devices":["` + deviceD + `","` + deviceE + `"]}`}

	for i, topic := range []string{"fleet/" + deviceE, deviceD + "/fleet"} {
		connect := newConnect()
		connect.WillMessage = &paho.WillMessage{Topic: topic, Payload: []byte("gone"), QoS: 1}
		c, ack, err := tb.attempt(t, certFor(t, tb.ca, time.Now(), deviceD), connect)
		if err != nil {
			t.Fatalf("connect with a will on %s: %v (CONNACK %+v)", topic, err, ack)
		}
		c.mustPublish(t, deviceD+"/fleet", "here")
		// The connection ends without a DISCONNECT, which is when a broker
		// sends the will.
		c.conn.Close()
		// The broker sends the will before it logs the end of the
		// connection: of this connection, not of the one before it.
		waitFor(t, fmt.Sprintf("%d disconnected lines of the device", i+1), func() bool {
			return len(tb.log.with(t, map[string]any{"event": "disconnected", "did": deviceD})) > i
		})
		fleet.mustPublish(t, "tests/end", "end of "+topic)
	}

	tb.log.expect(t, map[string]any{"event": "refused", "did": deviceD, "topic": "fleet/" + deviceE, "reason": "not-your-topic"})
	fleet.expectExactly(t, "the fleet service",
		list,
		message{deviceD + "/fleet", "here"},
		message{"tests/end", "end of fleet/" + deviceE},
		message{deviceD + "/fleet", "here"},
		message{deviceD + "/fleet", "gone"},
		message{"tests/end", "end of " + deviceD + "/fleet"},
	)
}

// A device is enrolled, not trusted: what it can make the broker hold has an
// end. A packet over the limit ends the connection before it is read.
func TestClosesTheConnectionOfAClientThatSendsAPacketOverTheLimitItTellsInTheCONNACK(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)
	fleet.mustSubscribe(t, "+/fleet")

	device, ack, err := tb.attempt(t, certFor(t, tb.ca, time.Now(), deviceD), newConnect())
	if err != nil {
		t.Fatalf("connect as the device: %v (CONNACK %+v)", err, ack)
	}
	if limit := ack.Properties.MaximumPacketSize; limit == nil || *limit != broker.MaxPacketSize {
		t.Fatalf("the CONNACK tells the maximum packet size %v, want %d", limit, broker.MaxPacketSize)
	}
	if resp, err := device.publish(deviceD+"/fleet", strings.Repeat("x", broker.MaxPacketSize), 1, false); err == nil {
		t.Fatalf("the broker took a packet over its limit (PUBACK %+v)", resp)
	}
	select {
	case <-device.paho.Done():
	case <-time.After(patience):
		t.Fatalf("the connection that sent a packet over the limit was not closed within %s", patience)
	}
	tb.log.expect(t, map[string]any{"event": "disconnected", "did": deviceD, "reason": "packet-too-large", "level": "warn"})

	// The limit ends a connection, not the device's place in the fleet: it
	// connects again, a packet within the limit passes, and its topics are
	// still its own alone.
	again := tb.connect(t, deviceD)
	large := strings.Repeat("y", broker.MaxPacketSize/2)
	again.mustPublish(t, deviceD+"/fleet", large)
	if resp, err := again.publish(deviceE+"/fleet", "x", 1, false); err == nil || resp == nil || resp.ReasonCode != notAuthorized {
		t.Errorf("a publication on another device's topic: PUBACK %+v (%v), want the reason 0x%02X", resp, err, notAuthorized)
	}
	fleet.expectExactly(t, "the fleet service", message{deviceD + "/fleet", large})
}

func TestKeepsTheSessionOfADisconnectedClientForAnHourAtMost(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)

	connect := newConnect()
	week := uint32(7 * 24 * 60 * 60)
	connect.Properties = &paho.ConnectProperties{SessionExpiryInterval: &week}
	_, ack, err := tb.attempt(t, certFor(t, tb.ca, time.Now(), deviceD), connect)
	if err != nil {
		t.Fatalf("connect as the device: %v (CONNACK %+v)", err, ack)
	}
	if kept := ack.Properties.SessionExpiryInterval; kept == nil || *kept != 3600 {
		t.Errorf("the CONNACK tells the session expiry %v for a client that asked for a week, want 3600 s", kept)
	}
}

func TestRefusesADeviceWhileAsManyClientsAreConnectedAsItTakesAndStillAdmitsTheFleetService(t *testing.T) {
	tb := startBrokerWith(t, broker.Options{MaxClients: 2})
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD, deviceE)
	device := tb.connect(t, deviceD)

	const serverBusy = 0x89
	c, ack, err := tb.attempt(t, certFor(t, tb.ca, time.Now(), deviceE), newConnect())
	if err == nil || c != nil {
		t.Fatalf("the broker admitted a third client (CONNACK %+v)", ack)
	}
	if ack == nil || ack.ReasonCode != serverBusy {
		t.Fatalf("CONNACK %+v (%v), want the reason 0x%02X", ack, err, serverBusy)
	}
	tb.log.expect(t, map[string]any{"event": "refused", "common_name": deviceE, "reason": "too-many-clients"})

	// The devices cannot keep the fleet service out, which is who takes a
	// device off the list.
	second := tb.connect(t, broker.FleetService)
	second.publishList(t, deviceE)
	device.expectDropped(t, 2*time.Second)
	if err := second.paho.Disconnect(&paho.Disconnect{}); err != nil {
		t.Fatalf("disconnect the second client of the fleet service: %v", err)
	}
	waitFor(t, "the broker to admit the other device in the place of the one that left", func() bool {
		c, _, err := tb.attempt(t, certFor(t, tb.ca, time.Now(), deviceE), newConnect())
		return err == nil && c != nil
	})
}

// What a device left at the broker goes with its place in the list: a
// device that is enrolled again later is a new device to the fleet.
func TestForgetsTheSessionAndTheRetainedMessageOfADeviceThatLeftTheList(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)

	hour := uint32(3600)
	session := func() *paho.Connect {
		return &paho.Connect{
			ClientID: "kept", KeepAlive: 30,
			Properties: &paho.ConnectProperties{SessionExpiryInterval: &hour},
		}
	}
	cert := certFor(t, tb.ca, time.Now(), deviceD)
	device, ack, err := tb.attempt(t, cert, session())
	if err != nil {
		t.Fatalf("connect as the device: %v (CONNACK %+v)", err, ack)
	}
	device.mustSubscribe(t, "fleet/"+deviceD)
	if resp, err := device.publish(deviceD+"/fleet", "last words", 1, true); err != nil {
		t.Fatalf("publish a retained message: %v (PUBACK %+v)", err, resp)
	}

	fleet.publishList(t)
	device.expectDropped(t, 2*time.Second)
	// A session that was kept would be sent this once the device is back.
	fleet.mustPublish(t, "fleet/"+deviceD, "while it was away")
	fleet.publishList(t, deviceD)

	again, ack, err := tb.attempt(t, cert, session())
	if err != nil {
		t.Fatalf("connect again as the device: %v (CONNACK %+v)", err, ack)
	}
	if ack.SessionPresent {
		t.Errorf("the broker kept the session of the device that left the list")
	}
	fleet.mustSubscribe(t, "#")
	fleet.mustPublish(t, "tests/end", "end")
	fleet.expectExactly(t, "the fleet service",
		message{broker.ListTopic, `{"devices":["` + deviceD + `"]}`},
		message{"tests/end", "end"},
	)
	if got := again.received(); len(got) != 0 {
		t.Errorf("the device that is listed again received %v, published while it was not", got)
	}
}

func TestRefusesAClientThatDoesNotSpeakMQTT5(t *testing.T) {
	tb := startBroker(t)
	roots := x509.NewCertPool()
	roots.AddCert(tb.ca.Cert)
	cert := certFor(t, tb.ca, time.Now(), broker.FleetService)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: patience}, "tcp", tb.addr, &tls.Config{
		RootCAs:      roots,
		ServerName:   "127.0.0.1",
		Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Cert.Raw}, PrivateKey: cert.Key}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(patience))

	// A CONNECT of MQTT 3.1.1: clean session, keep-alive 60 s, client id "a".
	connect := []byte{0x10, 13, 0, 4, 'M', 'Q', 'T', 'T', 4, 0x02, 0, 60, 0, 1, 'a'}
	if _, err := conn.Write(connect); err != nil {
		t.Fatalf("send CONNECT: %v", err)
	}
	answer, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read the answer: %v", err)
	}
	// MQTT 3.1.1's CONNACK: no session, return code 1, unacceptable
	// protocol version.
	if want := []byte{0x20, 2, 0, 1}; !bytes.Equal(answer, want) {
		t.Errorf("the broker answered % x, want % x and the connection closed", answer, want)
	}
}

func TestStopsWhileClientsAreConnectedOrStillConnecting(t *testing.T) {
	tb := startBroker(t)
	// A client that has connected and says nothing, not even a TLS hello.
	silent, err := net.DialTimeout("tcp", tb.addr, patience)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer silent.Close()
	// The broker accepts its connections in the order they came, so once
	// this client is admitted the silent one is in the broker's hands. One
	// the listener had not accepted yet would be reset when it closes,
	// instead of closed by the broker.
	fleet := tb.connect(t, broker.FleetService)

	stopped := make(chan error, 1)
	go func() { stopped <- tb.broker.Close() }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("stop the broker: %v", err)
		}
	case <-time.After(patience):
		t.Fatalf("the broker has not stopped after %s", patience)
	}

	select {
	case d := <-fleet.dropped:
		// 0x8B is Server shutting down.
		if d.ReasonCode != 0x8B {
			t.Errorf("DISCONNECT reason 0x%02X, want 0x8B", d.ReasonCode)
		}
	case <-time.After(patience):
		t.Errorf("the broker sent its client no DISCONNECT")
	}
	_ = silent.SetReadDeadline(time.Now().Add(patience))
	if _, err := silent.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("the silent client's connection is not closed: %v", err)
	}
	if conn, err := net.DialTimeout("tcp", tb.addr, time.Second); err == nil {
		conn.Close()
		t.Errorf("something still listens on %s", tb.addr)
	}
	tb.log.expect(t, map[string]any{"event": "stopped"})
}

// errNamePeeked ends the handshake a passthrough hop starts only to read the
// name its client asked for.
var errNamePeeked = errors.New("the name was read")

// recorded is a connection that keeps what was read from it and takes no
// writes, so that the bytes read can be sent on as they came.
type recorded struct {
	net.Conn
	read bytes.Buffer
}

func (r *recorded) Read(p []byte) (int, error) {
	n, err := r.Conn.Read(p)
	r.read.Write(p[:n])
	return n, err
}

func (r *recorded) Write(p []byte) (int, error) { return 0, io.ErrClosedPipe }

// startPassthroughHop listens on 127.0.0.1 as a router with a passthrough
// route does: it reads the server name of a client's TLS hello, without
// ending TLS, and passes the connection on to backend, byte for byte, when
// the name is host. A client that asks for another name is closed. It
// returns the hop's address.
func startPassthroughHop(t *testing.T, host, backend string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var conns sync.WaitGroup
	t.Cleanup(func() {
		ln.Close()
		conns.Wait()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() {
				defer conns.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(4 * patience))
				hello := &recorded{Conn: conn}
				var name string
				_ = tls.Server(hello, &tls.Config{GetConfigForClient: func(info *tls.ClientHelloInfo) (*tls.Config, error) {
					name = info.ServerName
					return nil, errNamePeeked
				}}).Handshake()
				if name != host {
					return
				}
				up, err := net.DialTimeout("tcp", backend, patience)
				if err != nil {
					return
				}
				defer up.Close()
				if _, err := up.Write(hello.read.Bytes()); err != nil {
					return
				}
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(up, conn); done <- struct{}{} }()
				go func() { _, _ = io.Copy(conn, up); done <- struct{}{} }()
				<-done
			}()
		}
	}()
	return ln.Addr().String()
}

func TestAdmitsADeviceThroughATLSPassthroughHopAndTheFleetServiceDirectly(t *testing.T) {
	// On OpenShift the fleet service reaches the broker through its Service
	// and a device through a passthrough route, where the router picks the
	// broker by the name the device asked for and never sees inside TLS: the
	// broker itself ends TLS and reads the device's certificate.
	const routeHost = "fleetd-broker.apps.example.test"
	tb := startBrokerNamed(t, routeHost)
	hop := startPassthroughHop(t, routeHost, tb.addr)

	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)

	device, ack, err := tb.attemptAt(t, hop, routeHost, certFor(t, tb.ca, time.Now(), deviceD), newConnect())
	if err != nil {
		t.Fatalf("connect as the device through the hop: %v (CONNACK %+v)", err, ack)
	}
	if ack.ReasonCode != 0 {
		t.Fatalf("the device's CONNACK through the hop has the reason 0x%02X, want success", ack.ReasonCode)
	}
	tb.log.expect(t, map[string]any{"event": "connected", "common_name": deviceD, "did": deviceD})

	// The connection is the device's own behind the hop as well: it gets
	// what the fleet service sends it, and is still held to its own topics.
	device.mustSubscribe(t, "fleet/"+deviceD)
	fleet.mustPublish(t, "fleet/"+deviceD, "to the device")
	device.expectExactly(t, "the device", message{"fleet/" + deviceD, "to the device"})
	if _, err := device.publish(deviceE+"/fleet", "as another device", 1, false); err == nil {
		t.Error("the broker accepted the device's publication under another DID through the hop")
	}

	// The hop passes nothing on that asks for another name, and without a
	// certificate the broker behind it refuses as it does directly.
	if _, ack, err := tb.attemptAt(t, hop, "127.0.0.1", certFor(t, tb.ca, time.Now(), deviceD), newConnect()); err == nil {
		t.Errorf("the hop passed on a client that asked for another name (CONNACK %+v)", ack)
	}
	if _, ack, err := tb.attemptAt(t, hop, routeHost, nil, newConnect()); err == nil {
		t.Errorf("the broker admitted a client without a certificate through the hop (CONNACK %+v)", ack)
	}
	tb.log.expect(t, map[string]any{"event": "refused", "reason": "no-certificate"})
}

func TestEndsAConnectionWithoutACONNACKWhileItsCAFileCannotBeRead(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)
	file, err := os.ReadFile(tb.caFile)
	if err != nil {
		t.Fatalf("read the CA file: %v", err)
	}
	if err := os.Remove(tb.caFile); err != nil {
		t.Fatalf("remove the CA file: %v", err)
	}

	// The broker cannot tell whether the certificate admits the device. A
	// CONNACK would tell the device that it is refused, which it is not: the
	// connection ends as one that failed.
	c, ack, err := tb.attempt(t, certFor(t, tb.ca, time.Now(), deviceD), newConnect())
	if err == nil || c != nil {
		t.Fatalf("the broker admitted a client without a CA file to verify it under (CONNACK %+v)", ack)
	}
	if ack != nil {
		t.Errorf("the broker answered the CONNACK reason 0x%02X, want the connection ended without a CONNACK", ack.ReasonCode)
	}
	line := tb.log.expect(t, map[string]any{"event": "ca-unreadable"})
	if line["level"] != "error" || line["remote"] == nil || line["error"] == nil {
		t.Errorf("the line %v, want an error with the client's address as remote and what failed as error", line)
	}
	if lines := tb.log.with(t, map[string]any{"event": "refused", "common_name": deviceD}); len(lines) != 0 {
		t.Errorf("the broker logged the device as refused: %v", lines)
	}

	// With the file back the device is admitted.
	if err := os.WriteFile(tb.caFile, file, 0o644); err != nil {
		t.Fatalf("write the CA file back: %v", err)
	}
	tb.connect(t, deviceD)
}

func TestSaysWhenItsCAFileCannotBeReadAsAListArrivesAndVerifiesTheConnectionsAgainAtTheNextList(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)
	file, err := os.ReadFile(tb.caFile)
	if err != nil {
		t.Fatalf("read the CA file: %v", err)
	}
	if err := os.Remove(tb.caFile); err != nil {
		t.Fatalf("remove the CA file: %v", err)
	}

	// A list that names another CA arrives while the file cannot be read:
	// nobody is verified, and the broker says so.
	other := newCA(t)
	if resp, err := fleet.publishListWithCAs(string(other.CertPEM()), deviceD); err != nil {
		t.Fatalf("publish a list with another CA: %v (PUBACK %+v)", err, resp)
	}
	line := tb.log.expect(t, map[string]any{"event": "ca-unreadable"})
	if line["level"] != "error" || line["error"] == nil {
		t.Errorf("the line %v, want an error with what failed as error", line)
	}

	// With the file back, a device under that CA is admitted.
	if err := os.WriteFile(tb.caFile, file, 0o644); err != nil {
		t.Fatalf("write the CA file back: %v", err)
	}
	under, ack, err := tb.attempt(t, certFor(t, other, time.Now(), deviceD), newConnect())
	if err != nil {
		t.Fatalf("a device under the CA of the list is not admitted: %v (CONNACK %+v)", err, ack)
	}

	// The next list names that CA no more. Its CAs are those of the last
	// list the broker verified its connections for, and still it verifies
	// them now: the one in between verified nobody.
	fleet.publishList(t, deviceD)
	under.expectDropped(t, patience)
	tb.log.expect(t, map[string]any{"event": "disconnected", "did": deviceD, "reason": "untrusted"})
}

func TestAdmitsTheRegistryFrontBeyondTheListAndTheLimitAndSendsItEveryShardAndTheList(t *testing.T) {
	tb := startBrokerWith(t, broker.Options{MaxClients: 2})
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)
	for i := 0; i < 4096; i++ {
		if resp, err := fleet.publish(fmt.Sprintf("%s%03x", broker.ImagesTopicPrefix, i), `{"devices":{}}`, 1, true); err != nil {
			t.Fatalf("publish the shard %03x: %v (PUBACK %+v)", i, err, resp)
		}
	}
	// As many clients are connected as the broker takes.
	tb.connect(t, deviceD)

	fronts := []*client{tb.connect(t, broker.FleetRegistry), tb.connect(t, broker.FleetRegistry)}
	for i, front := range fronts {
		front.mustSubscribe(t, broker.ListTopic)
		front.mustSubscribe(t, broker.ImagesTopicPrefix+"#")
		waitFor(t, fmt.Sprintf("front %d to receive the list and every shard", i), func() bool { return len(front.received()) >= 4097 })
		shards := map[string]bool{}
		for _, m := range front.received() {
			if shard, ok := strings.CutPrefix(m.topic, broker.ImagesTopicPrefix); ok {
				shards[shard] = true
			}
		}
		if len(shards) != 4096 {
			t.Errorf("front %d received %d shards, want 4096", i, len(shards))
		}
	}
	// One shard alone may be subscribed to as well.
	fronts[0].mustSubscribe(t, broker.ImagesTopicPrefix+"0af")

	// A list that does not name the front leaves both connected.
	fleet.publishList(t, deviceD, deviceE)
	for i, front := range fronts {
		waitFor(t, fmt.Sprintf("front %d to receive the new list", i), func() bool {
			got := front.received()
			return slices.Contains(got, message{broker.ListTopic, `{"devices":["` + deviceD + `","` + deviceE + `"]}`})
		})
		select {
		case d := <-front.dropped:
			t.Errorf("the broker disconnected front %d (reason 0x%02X)", i, d.ReasonCode)
		default:
		}
	}
}

func TestRefusesTheRegistryFrontsPublicationsAndWhatItMayNotReadAndKeepsADeviceFromTheImages(t *testing.T) {
	tb := startBroker(t)
	fleet := tb.connect(t, broker.FleetService)
	fleet.publishList(t, deviceD)
	front := tb.connect(t, broker.FleetRegistry)
	device := tb.connect(t, deviceD)

	refusal := func(name, topic string) map[string]any {
		return map[string]any{"event": "refused", "common_name": name, "topic": topic, "reason": "not-your-topic"}
	}
	for _, topic := range []string{broker.ImagesTopicPrefix + "abc", broker.ListTopic} {
		t.Run("the front publishes on "+topic, func(t *testing.T) {
			resp, err := front.publish(topic, `{"devices":[]}`, 1, false)
			if err == nil || resp == nil || resp.ReasonCode != notAuthorized {
				t.Fatalf("PUBACK %+v (%v), want the reason 0x%02X", resp, err, notAuthorized)
			}
			tb.log.expect(t, refusal(broker.FleetRegistry, topic))
		})
	}
	for _, filter := range []string{"#", "fleet/" + deviceD, deviceD + "/fleet", broker.ImagesTopicPrefix + "zzzz"} {
		t.Run("the front subscribes to "+filter, func(t *testing.T) {
			ack, err := front.subscribe(filter)
			if err == nil || ack == nil || len(ack.Reasons) != 1 || ack.Reasons[0] != notAuthorized {
				t.Fatalf("SUBACK %+v (%v), want the reason 0x%02X", ack, err, notAuthorized)
			}
			tb.log.expect(t, refusal(broker.FleetRegistry, filter))
		})
	}
	for _, filter := range []string{broker.ImagesTopicPrefix + "#", broker.ImagesTopicPrefix + deviceD[:3], broker.ListTopic} {
		t.Run("a device subscribes to "+filter, func(t *testing.T) {
			ack, err := device.subscribe(filter)
			if err == nil || ack == nil || len(ack.Reasons) != 1 || ack.Reasons[0] != notAuthorized {
				t.Fatalf("SUBACK %+v (%v), want the reason 0x%02X", ack, err, notAuthorized)
			}
			tb.log.expect(t, refusal(deviceD, filter))
		})
	}
	// The list the front published was not taken: the device is admitted
	// still.
	tb.connect(t, deviceD)
}
