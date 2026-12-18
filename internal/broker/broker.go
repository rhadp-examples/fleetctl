// Package broker is the MQTT 5 broker between the devices and the fleet
// service.
//
// A client is who its TLS client certificate says it is: the certificate
// must be under a CA of the broker's CA file or under one of the CAs the
// fleet service last published with its list, and its common name is either
// FleetService or the DID of a device. A client that shows no certificate
// gets no TLS session. One whose certificate is under none of these CAs, or
// is not valid at the time, gets one and is answered Not authorized when it
// sends its CONNECT, as a device that is not enrolled is: a device is told
// that the broker heard it and refuses it, which it could not tell from a
// broker it cannot reach otherwise. The fleet service may publish and
// subscribe everywhere. A device is admitted only while its DID is in the
// list the fleet service last published on ListTopic, and may publish on
// "<did>/fleet" and subscribe to "fleet/<did>" only.
//
// The list is kept in memory, and so are its CAs: a broker that was started
// again admits no device until the fleet service has published the list
// again, and until then trusts the CAs of its file alone.
//
// When a list names other CAs than the one before, the broker closes the
// connection of every device whose certificate is under none of the CAs that
// are left, logged as disconnected with the reason untrusted: that is how an
// overlap ends at the broker. A connection of the fleet service is not closed
// for its CA; its certificate is judged when it connects. The broker's own
// certificate is read from its files for each connection, so that one issued
// anew is shown without a restart.
package broker

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/packets"

	"github.com/rhadp/fleetctl/internal/pki"
)

// FleetService is the common name of the fleet service's certificate.
const FleetService = "fleet-service"

// ListTopic is where the fleet service publishes the enrolled DIDs and the
// CA certificates it trusts, as the JSON object {"devices": ["<did>", ...],
// "cas": "<PEM certificates>"}. During an overlap the fleet service names
// the old and the new CA there, and the broker admits a certificate under
// either from the next connection on. A list without cas names none.
const ListTopic = "fleet/broker"

// FleetRegistry is the common name of the registry front's certificate. A
// client under it is admitted whether or not the list names it, and may read
// the list and the images of the devices, and publish nothing.
const FleetRegistry = "fleet-registry"

// ImagesTopicPrefix is where the fleet service publishes what each device may
// pull, retained: on ImagesTopicPrefix and a shard, the first three
// characters of a DID (ImagesShard), the JSON object {"devices": {"<did>":
// ["<host>/<path>@sha256:<hex>", ...]}} with every device of that shard, and
// an empty payload for a shard without devices. 4096 shards and the list are
// fewer retained messages than the library sends a new subscriber, which a
// message for each device would not be.
const ImagesTopicPrefix = "registry/images/"

// DefaultAddr is where the broker listens unless Options.Addr says otherwise.
const DefaultAddr = ":8883"

// MaxPacketSize is the largest MQTT packet the broker reads, in bytes. The
// list of the fleet service is one packet: about 29 000 DIDs fit.
const MaxPacketSize = 1 << 20

// DefaultMaxClients is how many clients may be connected at once unless
// Options.MaxClients says otherwise. A list of that many DIDs is well within
// MaxPacketSize.
const DefaultMaxClients = 10000

// maxSessionExpiry is how long the broker keeps the session of a client
// that disconnected and asked for it to be kept, in seconds.
const maxSessionExpiry = 60 * 60

// Options are what a broker is started with.
type Options struct {
	// Addr is the address to accept TLS connections on, [host]:port;
	// DefaultAddr when empty. Port 0 is a free port, which Addr tells.
	Addr string
	// CertFile and KeyFile hold the broker's server certificate and its
	// private key, PEM. They must be usable when the broker is started, and
	// are read anew for each connection.
	CertFile string
	KeyFile  string
	// CAFile holds CA certificates a client's certificate may be under,
	// PEM. It is read anew for each connection. The fleet service's list
	// names more.
	CAFile string
	// MaxClients is how many clients may be connected at once;
	// DefaultMaxClients when 0. A device that connects beyond it is refused
	// until another client has left; the fleet service is admitted always.
	MaxClients int
	// Log receives the broker's log, one JSON object per line; nothing is
	// logged when nil.
	Log io.Writer
}

// FileError says which file of the Options a broker cannot be started with.
type FileError struct {
	// Field is the Options field that names the file: "CertFile",
	// "KeyFile" or "CAFile".
	Field string
	Path  string
	Err   error
}

func (e *FileError) Error() string { return e.Err.Error() }

func (e *FileError) Unwrap() error { return e.Err }

// Broker is a running broker.
type Broker struct {
	server   *mqtt.Server
	listener *listener
	log      *logger

	closeOnce sync.Once
	closeErr  error
}

// Start starts a broker that accepts connections until Close. A file of opts
// that cannot be used is a *FileError.
func Start(opts Options) (*Broker, error) {
	addr := opts.Addr
	if addr == "" {
		addr = DefaultAddr
	}
	cert, err := loadServerCert(opts.CertFile, opts.KeyFile)
	if err != nil {
		return nil, err
	}
	// The file is read for each connection; reading it here as well makes
	// a broker that could admit nobody fail when it is started.
	if _, err := pki.ReadCAs(opts.CAFile); err != nil {
		return nil, &FileError{Field: "CAFile", Path: opts.CAFile, Err: err}
	}

	log := &logger{w: opts.Log}
	capabilities := mqtt.NewDefaultServerCapabilities()
	// A client of MQTT 3 cannot be told that one publication was refused:
	// the library disconnects it instead.
	capabilities.MinimumProtocolVersion = 5
	// What an enrolled device can make the broker hold has an end. The
	// library closes the connection of a client whose packet is larger,
	// before it reads the packet, and answers a client that asks for a
	// longer session with the one it gets. The limit on clients is the
	// hook's, which admits the fleet service beyond it.
	capabilities.MaximumPacketSize = MaxPacketSize
	capabilities.MaximumSessionExpiryInterval = maxSessionExpiry
	server := mqtt.New(&mqtt.Options{
		Capabilities: capabilities,
		// The library's own log is text and prints whole packets.
		Logger: slog.New(slog.DiscardHandler),
	})
	maxClients := opts.MaxClients
	if maxClients == 0 {
		maxClients = DefaultMaxClients
	}
	if err := server.AddHook(&hook{server: server, log: log, maxClients: int64(maxClients), caFile: opts.CAFile}, nil); err != nil {
		return nil, fmt.Errorf("starting the broker: %w", err)
	}
	listener := newListener("tls", addr, serverTLS(&serverCert{certFile: opts.CertFile, keyFile: opts.KeyFile, last: cert, log: log}, log), func() {
		for _, cl := range server.Clients.GetAll() {
			if !cl.Closed() {
				_ = server.DisconnectClient(cl, packets.ErrServerShuttingDown)
			}
		}
	})
	if err := server.AddListener(listener); err != nil {
		return nil, fmt.Errorf("listening on %s: %w", addr, err)
	}
	if err := server.Serve(); err != nil {
		_ = server.Close()
		return nil, fmt.Errorf("starting the broker: %w", err)
	}

	b := &Broker{server: server, listener: listener, log: log}
	log.write(entry{Level: levelInfo, Event: "listening", Address: b.Addr()})
	return b, nil
}

// Addr is the address the broker listens on, host:port.
func (b *Broker) Addr() string { return b.listener.Address() }

// Close disconnects every client and stops the broker. It returns once no
// connection is left.
func (b *Broker) Close() error {
	b.closeOnce.Do(func() {
		b.closeErr = b.server.Close()
		b.log.write(entry{Level: levelInfo, Event: "stopped"})
	})
	return b.closeErr
}

// loadServerCert reads the broker's server certificate and its key.
func loadServerCert(certFile, keyFile string) (tls.Certificate, error) {
	cert, err := pki.LoadTLSCertificate(certFile, keyFile)
	var file *pki.FileError
	if errors.As(err, &file) {
		field := "CertFile"
		if file.Key {
			field = "KeyFile"
		}
		return cert, &FileError{Field: field, Path: file.Path, Err: file.Err}
	}
	return cert, err
}

// serverCert is the broker's server certificate, read from its files for
// each connection: a certificate that was issued anew, as cert-manager does
// after the CA was replaced, is shown from the next connection on, without a
// restart.
type serverCert struct {
	certFile, keyFile string
	log               *logger

	mu sync.Mutex
	// last is the certificate of the last read that could be used.
	last tls.Certificate
}

// current reads the certificate and its key from their files. When they
// cannot be used, which they cannot while one of the two is being replaced,
// it logs that and returns the certificate it last read.
func (c *serverCert) current() tls.Certificate {
	cert, err := loadServerCert(c.certFile, c.keyFile)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.log.write(entry{Level: levelError, Event: "certificate-unreadable", Error: err.Error()})
		return c.last
	}
	c.last = cert
	return cert
}

// serverTLS is the listener's TLS configuration: the broker shows the
// certificate of its files as they are when a client connects, and a client
// has to show a certificate, and gets no session without one. Whether the
// certificate admits the client is decided when it sends its CONNECT, by the
// hook, which can answer it: a refusal inside the handshake reaches a client
// as a connection that failed, and says nothing of who refused it.
func serverTLS(cert *serverCert, log *logger) *tls.Config {
	return &tls.Config{
		// Every connection gets the configuration of GetConfigForClient;
		// this certificate is shown to none.
		Certificates: []tls.Certificate{cert.last},
		MinVersion:   tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			remote := hello.Conn.RemoteAddr().String()
			return &tls.Config{
				Certificates: []tls.Certificate{cert.current()},
				MinVersion:   tls.VersionTLS12,
				// The certificate is asked for here and verified by the
				// hook, not by crypto/tls: a refusal is logged with its
				// reason, which tls.RequireAndVerifyClientCert cannot
				// tell. No ClientCAs either: a client that is told the CAs
				// sends no certificate when it has none under them, and
				// its refusal would read no-certificate instead of
				// untrusted.
				ClientAuth: tls.RequestClientCert,
				// A resumed session shows no certificate to verify;
				// without tickets there is none to resume.
				SessionTicketsDisabled: true,
				VerifyConnection: func(cs tls.ConnectionState) error {
					if len(cs.PeerCertificates) != 0 {
						return nil
					}
					log.write(entry{Level: levelWarn, Event: "refused", Reason: reasonNoCertificate, Remote: remote})
					return errors.New("broker: client certificate refused: " + reasonNoCertificate)
				},
			}, nil
		},
	}
}

// The reasons a connection is refused for.
const (
	reasonNoCertificate = "no-certificate"
	reasonUntrusted     = "untrusted"
	reasonExpired       = "expired"
	reasonNotEnrolled   = "not-enrolled"
	reasonNoDeviceList  = "no-device-list"
)

// VerifyClient checks the certificate a client presented against roots at
// the time now. It returns the certificate's common name, and why the
// client is refused, "" when it is not.
func VerifyClient(cs tls.ConnectionState, roots *x509.CertPool, now time.Time) (commonName, reason string) {
	if len(cs.PeerCertificates) == 0 {
		return "", reasonNoCertificate
	}
	leaf := cs.PeerCertificates[0]
	opts := x509.VerifyOptions{
		Roots:         roots,
		Intermediates: x509.NewCertPool(),
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	for _, cert := range cs.PeerCertificates[1:] {
		opts.Intermediates.AddCert(cert)
	}
	if _, err := leaf.Verify(opts); err == nil {
		return leaf.Subject.CommonName, ""
	}
	// A certificate is expired only when it would be admitted at a time
	// within its validity. One under another CA is untrusted, valid or not.
	if now.After(leaf.NotAfter) || now.Before(leaf.NotBefore) {
		opts.CurrentTime = leaf.NotAfter
		if now.Before(leaf.NotBefore) {
			opts.CurrentTime = leaf.NotBefore
		}
		if _, err := leaf.Verify(opts); err == nil {
			return leaf.Subject.CommonName, reasonExpired
		}
	}
	return leaf.Subject.CommonName, reasonUntrusted
}

// VerifyServer checks that the certificate the broker showed a client is for
// host and under one of the CA certificates trusted gives, as they are at
// this connection. It is what a client of the broker sets as its TLS
// configuration's VerifyConnection, in place of roots that are fixed when
// the configuration is made.
func VerifyServer(cs tls.ConnectionState, host string, trusted func() ([]*x509.Certificate, error)) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("the broker showed no certificate")
	}
	if trusted == nil {
		return errors.New("the CA certificates the broker is verified under are not set")
	}
	cas, err := trusted()
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	for _, ca := range cas {
		roots.AddCert(ca)
	}
	intermediates := x509.NewCertPool()
	for _, cert := range cs.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	_, err = cs.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		DNSName:       host,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err
}

// ClientTLS is the TLS configuration of a client's connection to the broker
// at host. The client certificate cert gives, and the CA certificates trusted
// gives, are read for each connection, so that a certificate issued anew and
// a changed CA file need no restart: the broker's certificate is verified by
// VerifyServer, as the library would verify it only against roots fixed when
// the configuration is made.
func ClientTLS(host string, cert func() (tls.Certificate, error), trusted func() ([]*x509.Certificate, error)) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: host,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			c, err := cert()
			if err != nil {
				return nil, err
			}
			return &c, nil
		},
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			return VerifyServer(cs, host, trusted)
		},
	}
}

// Backoff is the wait of a client of the broker before each attempt to
// connect: none before the first, then 1 s, 2 s, 4 s and so on, never longer
// than limit.
func Backoff(limit time.Duration) func(attempt int) time.Duration {
	return func(attempt int) time.Duration {
		if attempt <= 0 {
			return 0
		}
		// Beyond 2^20 s the wait is past any limit, and the shift must not
		// overflow.
		wait := time.Second << min(attempt-1, 20)
		return min(wait, limit)
	}
}
