package broker

import (
	"crypto/tls"
	"errors"
	"net"
	"testing"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/packets"

	"github.com/rhadp/fleetctl/internal/pki"
)

// clientAs returns a client of the library as the hook sees one that
// connected with a certificate for commonName: the server's end of a TLS
// session in which the client showed that certificate.
func clientAs(t *testing.T, commonName string) *mqtt.Client {
	t.Helper()
	now := time.Now()
	ca, err := pki.NewCA(now)
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	server, err := pki.NewServerCert(ca, now, []string{"broker"}, nil)
	if err != nil {
		t.Fatalf("NewServerCert: %v", err)
	}
	shown, err := pki.NewClientCert(ca, now, commonName)
	if err != nil {
		t.Fatalf("NewClientCert: %v", err)
	}
	certificate := func(pair *pki.KeyPair) []tls.Certificate {
		return []tls.Certificate{{Certificate: [][]byte{pair.Cert.Raw}, PrivateKey: pair.Key}}
	}
	near, far := net.Pipe()
	t.Cleanup(func() { near.Close(); far.Close() })
	conn := tls.Server(near, &tls.Config{Certificates: certificate(server), ClientAuth: tls.RequireAnyClientCert})
	// The hook reads the name, which is all this session is for.
	peer := tls.Client(far, &tls.Config{Certificates: certificate(shown), InsecureSkipVerify: true})
	done := make(chan error, 1)
	go func() { done <- peer.Handshake() }()
	if err := conn.Handshake(); err != nil {
		t.Fatalf("the TLS session of the client: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the TLS session of the client: %v", err)
	}
	return &mqtt.Client{Net: mqtt.ClientConnection{Conn: conn}}
}

// The limit on what a device may publish keeps a device's publication from
// the list's topic today. Should it ever let one through, the list must not
// be taken from it, with or without an acknowledgement to refuse it in.
func TestTakesNoListFromADeviceWhateverTheQualityOfService(t *testing.T) {
	device := clientAs(t, "0123456789abcdef0123456789abcdef")
	for qos, want := range map[byte]packets.Code{0: packets.ErrRejectPacket, 1: packets.ErrNotAuthorized} {
		h := &hook{log: &logger{}}
		_, err := h.OnPublish(device, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: qos, Retain: true},
			TopicName:   ListTopic,
			Payload:     []byte(`{"devices":[]}`),
		})
		// The library drops a publication for these two errors alone: one
		// without an acknowledgement for the first, and one it answers with
		// the reason for the second.
		if !errors.Is(err, want) {
			t.Errorf("a device's list with QoS %d is answered %v, want %v", qos, err, want)
		}
		if h.listed {
			t.Errorf("a device's list with QoS %d was taken", qos)
		}
	}
}
