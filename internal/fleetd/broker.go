package fleetd

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"
	"github.com/sirupsen/logrus"

	"github.com/txsvc/fleetctl/internal/broker"
	"github.com/txsvc/fleetctl/internal/enrollment"
	"github.com/txsvc/fleetctl/internal/fleets"
)

// The settings of the fleet service's connection to the MQTT broker. The
// broker's server certificate must be under a CA of the file
// FLEETD_CA_CERT_FILE names, which is read for each connection.
const (
	// BrokerURLEnv names the broker, tls://host:port. Without it the fleet
	// service runs without a broker.
	BrokerURLEnv = "FLEETD_BROKER_URL"
	// BrokerClientCertFileEnv and BrokerClientKeyFileEnv name the files of
	// the certificate the fleet service shows the broker, whose common name
	// is fleet-service, and of its private key, PEM.
	BrokerClientCertFileEnv = "FLEETD_BROKER_CLIENT_CERT_FILE"
	BrokerClientKeyFileEnv  = "FLEETD_BROKER_CLIENT_KEY_FILE"
)

// DefaultBrokerRetryCap is the longest the fleet service waits between two
// attempts to connect to the broker.
const DefaultBrokerRetryCap = 60 * time.Second

// The events of the broker connection in the fleet service's log, each the
// "event" of its line.
const (
	eventBrokerConnected     = "broker-connected"
	eventBrokerUnreachable   = "broker-unreachable"
	eventBrokerListPublished = "broker-list-published"
	eventBrokerListFailed    = "broker-list-not-published"
)

const (
	// brokerConnectTimeout bounds one attempt to connect, the TLS handshake
	// and the CONNECT included.
	brokerConnectTimeout = 10 * time.Second
	// brokerPublishTimeout bounds reading the devices and publishing them.
	brokerPublishTimeout = 10 * time.Second
	// brokerStopTimeout bounds how long stopping waits for the connection
	// to close.
	brokerStopTimeout = 5 * time.Second
	// brokerKeepAlive is the keep-alive of the connection, in seconds.
	brokerKeepAlive = 30
	// brokerListPage is how many devices are read from the store at a time.
	brokerListPage = 500
)

// brokerConfig is a broker the fleet service connects to.
type brokerConfig struct {
	url      *url.URL
	certFile string
	keyFile  string
	retryCap time.Duration
}

// newBrokerConfig reads the broker's settings from opts and the environment.
// It returns nil when none names a broker. With one, a URL that is not
// tls://host:port, and a client certificate or key that is not set or cannot
// be used, is an error naming the setting.
func newBrokerConfig(opts Options) (*brokerConfig, error) {
	raw := firstOf(opts.BrokerURL, os.Getenv(BrokerURLEnv))
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "tls" || u.Hostname() == "" || u.Port() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%s: %q is not tls://host:port", BrokerURLEnv, raw)
	}
	cfg := &brokerConfig{
		url:      u,
		certFile: firstOf(opts.BrokerClientCertFile, os.Getenv(BrokerClientCertFileEnv)),
		keyFile:  firstOf(opts.BrokerClientKeyFile, os.Getenv(BrokerClientKeyFileEnv)),
		retryCap: opts.BrokerRetryCap,
	}
	if cfg.retryCap <= 0 {
		cfg.retryCap = DefaultBrokerRetryCap
	}
	for _, s := range []struct{ env, value string }{
		{BrokerClientCertFileEnv, cfg.certFile},
		{BrokerClientKeyFileEnv, cfg.keyFile},
	} {
		if s.value == "" {
			return nil, fmt.Errorf("%s is not set, which the broker of %s needs", s.env, BrokerURLEnv)
		}
	}
	// The files are read for each connection; reading them here as well
	// makes a fleet service the broker could never admit fail when it is
	// started.
	if _, err := cfg.clientCert(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// clientCert reads the fleet service's client certificate and its key. Its
// error names the setting of the file that cannot be used.
func (cfg *brokerConfig) clientCert() (tls.Certificate, error) {
	fail := func(env string, err error) (tls.Certificate, error) {
		return tls.Certificate{}, fmt.Errorf("%s: %w", env, err)
	}
	certPEM, err := os.ReadFile(cfg.certFile)
	if err != nil {
		return fail(BrokerClientCertFileEnv, fmt.Errorf("reading the certificate: %w", err))
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return fail(BrokerClientCertFileEnv, fmt.Errorf("%s holds no PEM certificate", cfg.certFile))
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return fail(BrokerClientCertFileEnv, fmt.Errorf("parsing the certificate in %s: %w", cfg.certFile, err))
	}
	keyPEM, err := os.ReadFile(cfg.keyFile)
	if err != nil {
		return fail(BrokerClientKeyFileEnv, fmt.Errorf("reading the private key: %w", err))
	}
	if block, _ := pem.Decode(keyPEM); block == nil {
		return fail(BrokerClientKeyFileEnv, fmt.Errorf("%s holds no PEM private key", cfg.keyFile))
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fail(BrokerClientKeyFileEnv, fmt.Errorf("using the private key in %s with the certificate in %s: %w", cfg.keyFile, cfg.certFile, err))
	}
	return cert, nil
}

// tlsConfig is the TLS configuration of a connection to the broker. The
// client certificate and the CA certificates are read for each connection,
// so that a renewed certificate and a changed CA file need no restart.
func (cfg *brokerConfig) tlsConfig() *tls.Config {
	host := cfg.url.Hostname()
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: host,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := cfg.clientCert()
			if err != nil {
				return nil, err
			}
			return &cert, nil
		},
		// The library verifies against roots fixed when the configuration
		// is made. VerifyConnection below verifies the broker's certificate
		// and its name in its place, against the CA file as it is now.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyBroker(cs, host)
		},
	}
}

// verifyBroker checks that the certificate the broker showed is for host and
// under a CA of the file FLEETD_CA_CERT_FILE names.
func verifyBroker(cs tls.ConnectionState, host string) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("the broker showed no certificate")
	}
	path := os.Getenv(enrollment.CACertFileEnv)
	if path == "" {
		return fmt.Errorf("%s is not set", enrollment.CACertFileEnv)
	}
	caPEM, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading the file %s names: %w", enrollment.CACertFileEnv, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return fmt.Errorf("the file %s names holds no PEM certificate", enrollment.CACertFileEnv)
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

// brokerBackoff is the wait before each attempt to connect: none before the
// first, then 1 s, 2 s, 4 s and so on, never longer than limit.
func brokerBackoff(limit time.Duration) func(attempt int) time.Duration {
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

// brokerClient is the fleet service's connection to the broker. It connects
// in the background, again whenever the connection is lost, and publishes
// the DIDs of the devices the store holds, retained, each time it connects
// and each time it is told that the devices changed.
type brokerClient struct {
	cfg    *brokerConfig
	fleets *fleets.Store
	// changed holds one token while a list is due.
	changed chan struct{}
	// lost is why the connection that was up went down, for the log; nil
	// when nothing said why.
	lost atomic.Pointer[string]

	mu     sync.Mutex
	cancel context.CancelFunc
	conn   *autopaho.ConnectionManager
	done   chan struct{}
}

func newBrokerClient(cfg *brokerConfig, fl *fleets.Store) *brokerClient {
	return &brokerClient{cfg: cfg, fleets: fl, changed: make(chan struct{}, 1)}
}

// devicesChanged makes a list due. It never blocks: a list that is due
// already covers the change, since the devices are read when it is
// published.
func (c *brokerClient) devicesChanged() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// start begins connecting to the broker and returns at once.
func (c *brokerClient) start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		return nil
	}
	// Each fleet service has a client id of its own: a broker closes the
	// connection of a client whose id another one connects with.
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Errorf("making the broker client's id: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := autopaho.NewConnection(ctx, autopaho.ClientConfig{
		ServerUrls:                    []*url.URL{c.cfg.url},
		TlsCfg:                        c.cfg.tlsConfig(),
		KeepAlive:                     brokerKeepAlive,
		CleanStartOnInitialConnection: true,
		ReconnectBackoff:              brokerBackoff(c.cfg.retryCap),
		ConnectTimeout:                brokerConnectTimeout,
		OnConnectionUp: func(*autopaho.ConnectionManager, *paho.Connack) {
			c.log(eventBrokerConnected).Info("connected to the broker")
			// The broker keeps no list over a restart, and a change made
			// while the connection was down was not published.
			c.devicesChanged()
		},
		OnConnectionDown: func() bool {
			reason := "the connection was lost"
			if said := c.lost.Swap(nil); said != nil {
				reason = *said
			}
			c.log(eventBrokerUnreachable).WithField("error", reason).Warn("the connection to the broker was lost")
			return true
		},
		OnConnectError: func(err error) {
			c.log(eventBrokerUnreachable).WithField("error", err.Error()).Warn("the broker cannot be reached")
		},
		ClientConfig: paho.ClientConfig{
			ClientID: broker.FleetService + "-" + hex.EncodeToString(suffix),
			OnClientError: func(err error) {
				reason := err.Error()
				c.lost.Store(&reason)
			},
			OnServerDisconnect: func(d *paho.Disconnect) {
				reason := fmt.Sprintf("the broker closed the connection with reason 0x%02X", d.ReasonCode)
				c.lost.Store(&reason)
			},
		},
	})
	if err != nil {
		cancel()
		return fmt.Errorf("connecting to the broker: %w", err)
	}
	c.cancel, c.conn, c.done = cancel, conn, make(chan struct{})
	go c.run(ctx, conn, c.done)
	return nil
}

// stop closes the connection and ends the attempts to connect. It does
// nothing when the client was not started or is stopped already.
func (c *brokerClient) stop() {
	c.mu.Lock()
	cancel, conn, done := c.cancel, c.conn, c.done
	c.cancel, c.conn, c.done = nil, nil, nil
	c.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	// The store is closed after this returns, so the publishing has to
	// have ended; the connection is given a moment to say goodbye.
	<-done
	select {
	case <-conn.Done():
	case <-time.After(brokerStopTimeout):
	}
}

// run publishes a list whenever one is due, until ctx is done.
func (c *brokerClient) run(ctx context.Context, conn *autopaho.ConnectionManager, done chan<- struct{}) {
	defer close(done)
	// A list that was not published over a connection that is up is tried
	// again, with the waits of the attempts to connect.
	backoff := brokerBackoff(c.cfg.retryCap)
	failures := 0
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.changed:
		case <-retry:
		}
		retry = nil
		devices, err := c.publish(ctx, conn)
		switch {
		case err == nil:
			failures = 0
			c.log(eventBrokerListPublished).WithField("devices", devices).Info("published the devices to the broker")
		case ctx.Err() != nil:
			return
		case errors.Is(err, autopaho.ConnectionDownError):
			// The next connection publishes the list.
			failures = 0
		default:
			failures++
			c.log(eventBrokerListFailed).WithField("error", err.Error()).Warn("the devices were not published to the broker")
			retry = time.After(backoff(failures))
		}
	}
}

// publish reads the DIDs of every device of the store, in ascending order,
// and publishes them retained with QoS 1 as {"devices": [...]}. It returns
// how many there are.
func (c *brokerClient) publish(ctx context.Context, conn *autopaho.ConnectionManager) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, brokerPublishTimeout)
	defer cancel()

	dids := []string{}
	for after := ""; ; {
		page, err := c.fleets.ListDevices(ctx, fleets.DeviceFilter{}, after, brokerListPage)
		if err != nil {
			return 0, err
		}
		for _, d := range page {
			dids = append(dids, d.DID)
		}
		if len(page) < brokerListPage {
			break
		}
		after = page[len(page)-1].DID
	}
	payload, err := json.Marshal(struct {
		Devices []string `json:"devices"`
	}{dids})
	if err != nil {
		return 0, fmt.Errorf("encoding the devices: %w", err)
	}
	if _, err := conn.Publish(ctx, &paho.Publish{QoS: 1, Retain: true, Topic: broker.ListTopic, Payload: payload}); err != nil {
		return 0, err
	}
	return len(dids), nil
}

// log is a line of the fleet service's log about the broker, with event as
// its "event".
func (c *brokerClient) log(event string) *logrus.Entry {
	return logrus.WithFields(logrus.Fields{
		"event":  event,
		"broker": c.cfg.url.String(),
	})
}
