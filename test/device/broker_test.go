package device_test

// A stand-in for a broker that fails when a test says so: it stands between
// a device and the cloud's broker, and keeps, refuses or holds back a
// SUBSCRIBE or a PUBLISH of the device that the test names.

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"

	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/uplink"
)

// notAuthorized is the MQTT 5 reason code a brokerBetween refuses a packet
// with.
const notAuthorized = 0x87

// devicePacket is a SUBSCRIBE or a PUBLISH a device sent a brokerBetween.
type devicePacket struct {
	// At is when it arrived.
	At time.Time
	// Connection numbers the device's connection it arrived on, from 1.
	Connection int
	// Subscribe says that it is a SUBSCRIBE; otherwise it is a PUBLISH, and
	// Message what it holds, as the fleet service's own mapping reads it.
	Subscribe bool
	Message   uplink.Message

	id uint16
}

// aSubscribe takes every SUBSCRIBE.
func aSubscribe(p devicePacket) bool { return p.Subscribe }

// aDesiredStateRequest takes a device's request for its desired state.
func aDesiredStateRequest(p devicePacket) bool {
	return !p.Subscribe && p.Message.Type == uplink.Request && p.Message.Sink == uplink.Fleet(1)
}

// fault is what a brokerBetween does with the next packet that applies
// takes, in place of passing it on.
type fault struct {
	applies func(devicePacket) bool
	// refuse answers the device that it is not authorized.
	refuse bool
	// hold is how long the packet waits before it is passed on, and for
	// ever when it is negative.
	hold time.Duration
}

// brokerBetween stands between a device and the cloud's broker. Everything
// passes, in both directions, as it was sent, but for the packets of the
// device a test named a fault for.
type brokerBetween struct {
	// Addr is where it listens, 127.0.0.1:<port>.
	Addr string

	broker   string
	asDevice *tls.Config

	mu          sync.Mutex
	faults      []fault
	sent        []devicePacket
	connections int
	open        []net.Conn
}

// startBrokerBetween starts a brokerBetween for the device did before the
// cloud's broker. It ends a device's TLS session with a server certificate
// under the cloud's CA and begins one of its own with the broker, as the
// device: with a client certificate for did that the test issues under the
// same CA.
func startBrokerBetween(t *testing.T, c *cloud, did string) *brokerBetween {
	t.Helper()
	server, err := pki.NewServerCert(c.Broker.CA, time.Now(), nil, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make the server certificate of the broker in between: %v", err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{server.Cert.Raw}, PrivateKey: server.Key}},
	})
	if err != nil {
		t.Fatalf("listen as the broker in between: %v", err)
	}
	b := &brokerBetween{
		Addr: ln.Addr().String(), broker: c.Broker.Addr,
		asDevice: c.Broker.ClientTLS(c.Broker.ClientCert(t, did)),
	}
	t.Cleanup(func() {
		_ = ln.Close()
		b.Cut()
	})
	go func() {
		for {
			device, err := ln.Accept()
			if err != nil {
				return
			}
			go b.pass(device)
		}
	}()
	return b
}

// Keep keeps the next packet of the device that applies takes to itself:
// the broker never has it, and the device never has an acknowledgement.
func (b *brokerBetween) Keep(applies func(devicePacket) bool) {
	b.add(fault{applies: applies, hold: -1})
}

// Refuse answers the next packet of the device that applies takes in the
// broker's place, which never has it: the device is told that it is not
// authorized.
func (b *brokerBetween) Refuse(applies func(devicePacket) bool) {
	b.add(fault{applies: applies, refuse: true})
}

// Hold passes the next packet of the device that applies takes on after d:
// until then the broker does not have it, and the device no acknowledgement.
// What the device sends meanwhile is not held up.
func (b *brokerBetween) Hold(applies func(devicePacket) bool, d time.Duration) {
	b.add(fault{applies: applies, hold: d})
}

func (b *brokerBetween) add(f fault) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.faults = append(b.faults, f)
}

// Sent returns the SUBSCRIBE and PUBLISH packets the device has sent so far
// that want takes, in order, those a fault applied to included.
func (b *brokerBetween) Sent(want func(devicePacket) bool) []devicePacket {
	b.mu.Lock()
	defer b.mu.Unlock()
	var found []devicePacket
	for _, p := range b.sent {
		if want(p) {
			found = append(found, p)
		}
	}
	return found
}

// Cut ends every connection the device has through here, as a network that
// fails does: neither side is told why.
func (b *brokerBetween) Cut() {
	b.mu.Lock()
	open := b.open
	b.open = nil
	b.mu.Unlock()
	for _, conn := range open {
		_ = conn.Close()
	}
}

// connected notes a connection of the device with its connection to the
// broker, and returns its number.
func (b *brokerBetween) connected(device, upstream net.Conn) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.open = append(b.open, device, upstream)
	b.connections++
	return b.connections
}

// note keeps what the packet of the device is, when it is a SUBSCRIBE or a
// PUBLISH, and returns it with the fault that applies to it, if one does.
func (b *brokerBetween) note(connection int, packet []byte) (devicePacket, *fault) {
	p := devicePacket{At: time.Now(), Connection: connection}
	read, err := packets.ReadPacket(bytes.NewReader(packet))
	if err != nil {
		return p, nil
	}
	switch content := read.Content.(type) {
	case *packets.Subscribe:
		p.Subscribe, p.id = true, content.PacketID
	case *packets.Publish:
		p.id = content.PacketID
		// What is no message of the device's library is a packet without one.
		p.Message, _ = uplink.Parse(paho.PublishFromPacketPublish(content))
	default:
		return p, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, p)
	for i, f := range b.faults {
		if f.applies(p) {
			b.faults = append(b.faults[:i], b.faults[i+1:]...)
			return p, &f
		}
	}
	return p, nil
}

// refusal is the acknowledgement that tells the device that its packet p
// was refused: a SUBACK or a PUBACK with the reason notAuthorized.
func refusal(p devicePacket) []byte {
	id := []byte{byte(p.id >> 8), byte(p.id)}
	if p.Subscribe {
		// The packet's id, no properties, and the reason for its one filter.
		return []byte{0x90, 4, id[0], id[1], 0, notAuthorized}
	}
	// The packet's id, the reason, and no properties.
	return []byte{0x40, 4, id[0], id[1], notAuthorized, 0}
}

// readPacket reads one MQTT packet: its type in the upper half of the first
// byte, the length of the rest in up to four bytes of seven bits each, then
// the rest.
func readPacket(from *bufio.Reader) ([]byte, error) {
	first, err := from.ReadByte()
	if err != nil {
		return nil, err
	}
	packet := []byte{first}
	length := 0
	for shift := 0; ; shift += 7 {
		digit, err := from.ReadByte()
		if err != nil {
			return nil, err
		}
		if shift > 21 {
			return nil, io.ErrUnexpectedEOF
		}
		packet = append(packet, digit)
		length |= int(digit&0x7f) << shift
		if digit&0x80 == 0 {
			break
		}
	}
	rest := make([]byte, length)
	if _, err := io.ReadFull(from, rest); err != nil {
		return nil, err
	}
	return append(packet, rest...), nil
}

// pass carries one connection of the device to the broker and back until
// either side ends it, packet by packet: an acknowledgement of this
// stand-in's own never lands in the middle of one of the broker's.
func (b *brokerBetween) pass(device net.Conn) {
	defer device.Close()
	upstream, err := tls.Dial("tcp", b.broker, b.asDevice)
	if err != nil {
		return
	}
	defer upstream.Close()
	connection := b.connected(device, upstream)
	var toDevice, toBroker sync.Mutex
	write := func(mu *sync.Mutex, to net.Conn, packet []byte) error {
		mu.Lock()
		defer mu.Unlock()
		_, err := to.Write(packet)
		return err
	}
	go func() {
		from := bufio.NewReader(upstream)
		for {
			packet, err := readPacket(from)
			if err != nil || write(&toDevice, device, packet) != nil {
				break
			}
		}
		_ = device.Close()
	}()
	from := bufio.NewReader(device)
	for {
		packet, err := readPacket(from)
		if err != nil {
			return
		}
		p, f := b.note(connection, packet)
		switch {
		case f == nil:
			err = write(&toBroker, upstream, packet)
		case f.refuse:
			err = write(&toDevice, device, refusal(p))
		case f.hold < 0:
		default:
			go func() {
				time.Sleep(f.hold)
				_ = write(&toBroker, upstream, packet)
			}()
		}
		if err != nil {
			return
		}
	}
}

// deviceBehind gives a test a device that is in the cloud's fleet and has
// taken its desired state in, and whose app agent then started again, with
// args, behind a brokerBetween: the device's stored address of the broker is
// replaced by the stand-in's. arm, when it is not nil, names the faults of
// the stand-in before the agent connects to it. It returns once the agent
// has logged the connection, with the agent that runs now.
func deviceBehind(t *testing.T, c *cloud, arm func(*brokerBetween), args ...string) (*device, *process, *brokerBetween) {
	t.Helper()
	d, qm, _ := connectedDevice(t, c)
	takenIn(t, c, d.DID, reconcileLimit)
	if code := qm.Stop(t); code != 0 {
		t.Fatalf("the app agent ended on SIGTERM with the exit code %d, want 0", code)
	}
	between := startBrokerBetween(t, c, d.DID)
	if arm != nil {
		arm(between)
	}
	if err := os.WriteFile(filepath.Join(d.StateDir, "broker"), []byte("tls://"+between.Addr+"\n"), 0o600); err != nil {
		t.Fatalf("replace the stored address of the broker: %v", err)
	}
	again := d.StartQM(t, args...)
	again.Wait(t, restartLimit, "connected", map[string]any{"did": d.DID})
	return d, again, between
}
