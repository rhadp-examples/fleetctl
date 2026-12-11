// Package broker is the MQTT 5 broker between the devices and the fleet
// service.
//
// A client is who its TLS client certificate says it is: the certificate
// must be under a CA of the broker's CA file, and its common name is either
// FleetService or the DID of a device. The fleet service may publish and
// subscribe everywhere. A device is admitted only while its DID is in the
// list the fleet service last published on ListTopic, and may publish on
// "<did>/fleet" and subscribe to "fleet/<did>" only.
//
// The list is kept in memory: a broker that was started again admits no
// device until the fleet service has published the list again.
package broker

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/packets"
)

// FleetService is the common name of the fleet service's certificate.
const FleetService = "fleet-service"

// ListTopic is where the fleet service publishes the enrolled DIDs, as the
// JSON object {"devices": ["<did>", ...]}.
const ListTopic = "fleet/broker"

// DefaultAddr is where the broker listens unless Options.Addr says otherwise.
const DefaultAddr = ":8883"

// Options are what a broker is started with.
type Options struct {
	// Addr is the address to accept TLS connections on, [host]:port;
	// DefaultAddr when empty. Port 0 is a free port, which Addr tells.
	Addr string
	// CertFile and KeyFile hold the broker's server certificate and its
	// private key, PEM.
	CertFile string
	KeyFile  string
	// CAFile holds the CA certificates a client's certificate must be
	// under, PEM. It is read anew for each connection.
	CAFile string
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
	if _, err := readCAs(opts.CAFile); err != nil {
		return nil, &FileError{Field: "CAFile", Path: opts.CAFile, Err: err}
	}

	log := &logger{w: opts.Log}
	capabilities := mqtt.NewDefaultServerCapabilities()
	// A client of MQTT 3 cannot be told that one publication was refused:
	// the library disconnects it instead.
	capabilities.MinimumProtocolVersion = 5
	server := mqtt.New(&mqtt.Options{
		Capabilities: capabilities,
		// The library's own log is text and prints whole packets.
		Logger: slog.New(slog.DiscardHandler),
	})
	if err := server.AddHook(&hook{server: server, log: log}, nil); err != nil {
		return nil, fmt.Errorf("starting the broker: %w", err)
	}
	listener := newListener("tls", addr, serverTLS(cert, opts.CAFile, log), func() {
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
	fail := func(field, path string, err error) (tls.Certificate, error) {
		return tls.Certificate{}, &FileError{Field: field, Path: path, Err: err}
	}
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return fail("CertFile", certFile, fmt.Errorf("reading the certificate: %w", err))
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return fail("CertFile", certFile, fmt.Errorf("%s holds no PEM certificate", certFile))
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return fail("CertFile", certFile, fmt.Errorf("parsing the certificate in %s: %w", certFile, err))
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return fail("KeyFile", keyFile, fmt.Errorf("reading the private key: %w", err))
	}
	if block, _ := pem.Decode(keyPEM); block == nil {
		return fail("KeyFile", keyFile, fmt.Errorf("%s holds no PEM private key", keyFile))
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fail("KeyFile", keyFile, fmt.Errorf("using the private key in %s with the certificate in %s: %w", keyFile, certFile, err))
	}
	return cert, nil
}

// readCAs reads the CA certificates in caFile, which must hold one at least.
func readCAs(caFile string) (*x509.CertPool, error) {
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("reading the CA certificates: %w", err)
	}
	pool := x509.NewCertPool()
	found := false
	for {
		var block *pem.Block
		block, caPEM = pem.Decode(caPEM)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parsing a CA certificate in %s: %w", caFile, err)
		}
		pool.AddCert(cert)
		found = true
	}
	if !found {
		return nil, fmt.Errorf("%s holds no PEM certificate", caFile)
	}
	return pool, nil
}

// serverTLS is the listener's TLS configuration. Every connection gets a
// configuration of its own, made from the CA file as it is at that moment.
func serverTLS(cert tls.Certificate, caFile string, log *logger) *tls.Config {
	certificates := []tls.Certificate{cert}
	return &tls.Config{
		Certificates: certificates,
		MinVersion:   tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			remote := hello.Conn.RemoteAddr().String()
			roots, err := readCAs(caFile)
			if err != nil {
				log.write(entry{Level: levelError, Event: "ca-unreadable", Remote: remote, Error: err.Error()})
				return nil, err
			}
			return &tls.Config{
				Certificates: certificates,
				MinVersion:   tls.VersionTLS12,
				// The certificate is asked for and verified below, not by
				// crypto/tls: a refusal is logged with its reason, which
				// tls.RequireAndVerifyClientCert cannot tell. No ClientCAs
				// either: a client that is told the CAs sends no
				// certificate when it has none under them, and its
				// refusal would read no-certificate instead of untrusted.
				ClientAuth: tls.RequestClientCert,
				// A resumed session would be verified again all the same;
				// without tickets there is none to resume.
				SessionTicketsDisabled: true,
				VerifyConnection: func(cs tls.ConnectionState) error {
					commonName, reason := verifyClient(cs, roots, time.Now())
					if reason == "" {
						return nil
					}
					log.write(entry{Level: levelWarn, Event: "refused", CommonName: commonName, Reason: reason, Remote: remote})
					return errors.New("broker: client certificate refused: " + reason)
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

// verifyClient checks the certificate a client presented against roots at
// the time now. It returns the certificate's common name, and why the
// client is refused, "" when it is not.
func verifyClient(cs tls.ConnectionState, roots *x509.CertPool, now time.Time) (commonName, reason string) {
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
