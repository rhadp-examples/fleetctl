package fleetd

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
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

	"github.com/txsvc/fleetctl/internal/approvals"
	"github.com/txsvc/fleetctl/internal/broker"
	"github.com/txsvc/fleetctl/internal/enrollment"
	"github.com/txsvc/fleetctl/internal/fleets"
	"github.com/txsvc/fleetctl/internal/pki"
)

// The settings of the fleet service's connection to the MQTT broker. The
// broker's server certificate must be under a CA the fleet service trusts,
// those of the file FLEETD_CA_CERT_FILE names, which is read for each
// connection.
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
	eventBrokerNotSubscribed = "broker-not-subscribed"
)

const (
	// brokerConnectTimeout bounds one attempt to connect, the TLS handshake
	// and the CONNECT included.
	brokerConnectTimeout = 10 * time.Second
	// brokerPublishTimeout bounds reading the devices and publishing them,
	// and a subscription.
	brokerPublishTimeout = 10 * time.Second
	// brokerStopTimeout bounds how long stopping waits for the connection
	// to close.
	brokerStopTimeout = 5 * time.Second
	// brokerKeepAlive is the keep-alive of the connection, in seconds.
	brokerKeepAlive = 30
	// brokerListPage is how many devices are read from the store at a time.
	brokerListPage = 500
)

// connackNotAuthorized is the reason code of the CONNACK the broker refuses a
// certificate with.
const connackNotAuthorized = 0x87

// brokerConfig is a broker the fleet service connects to.
type brokerConfig struct {
	url      *url.URL
	certFile string
	keyFile  string
	retryCap time.Duration
	// trusted gives the CA certificates the broker's certificate is verified
	// under, as they are at each connection: every CA the fleet service
	// trusts (enrollment.Store.TrustedCAs). It is set before the first
	// connection.
	trusted func() ([]*x509.Certificate, error)
	// admitted gives the CA certificates the broker is told with the list of
	// the devices, as they are at each publication: those the fleet service
	// trusts, and the CA it has recorded while the file holds a new one it
	// has not seen yet (enrollment.Store.AdmittedCAs). It is set before the
	// first connection.
	admitted func() ([]*x509.Certificate, error)
	// renewalSignTimeout is how long a device's renewal waits for the
	// signer.
	renewalSignTimeout time.Duration
	// noNudges keeps the fleet service from nudging a device whose desired
	// state changed; only tests set it.
	noNudges bool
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
		noNudges: opts.NoNudges,

		renewalSignTimeout: opts.RenewalSignTimeout,
	}
	if cfg.retryCap <= 0 {
		cfg.retryCap = DefaultBrokerRetryCap
	}
	if cfg.renewalSignTimeout <= 0 {
		cfg.renewalSignTimeout = DefaultRenewalSignTimeout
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
	cert, err := pki.LoadTLSCertificate(cfg.certFile, cfg.keyFile)
	var file *pki.FileError
	if errors.As(err, &file) {
		env := BrokerClientCertFileEnv
		if file.Key {
			env = BrokerClientKeyFileEnv
		}
		return cert, fmt.Errorf("%s: %w", env, file.Err)
	}
	return cert, err
}

// tlsConfig is the TLS configuration of a connection to the broker. The
// client certificate and the trusted CA certificates are read for each
// connection, so that a renewed certificate and a changed CA file need no
// restart.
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
		// and its name in its place, against the trusted CAs as they are now.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyBroker(cs, host, cfg.trusted)
		},
	}
}

// verifyBroker checks that the certificate the broker showed is for host and
// under one of the CA certificates trusted gives, which are those the fleet
// service trusts: the certificates of the file FLEETD_CA_CERT_FILE names
// unless the fleet service was started with another.
func verifyBroker(cs tls.ConnectionState, host string, trusted func() ([]*x509.Certificate, error)) error {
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
// the DIDs of the devices the store holds with the CA certificates the fleet
// service trusts, retained, each time it connects and each time it is told
// that the devices or those CAs changed. On every connection it
// subscribes to what the devices send the fleet service, and works each
// message in (receive): it keeps a device's inventory, with the changes the
// device holds back, answers a device that asks for its desired state,
// with the operator's decisions on those changes, and issues a device that
// asks for it a new certificate (answerRenewal). It nudges each device
// whose desired state changed (desiredChanged) or for which a decision was
// stored (approvalDecided), and whatever it sends the devices goes through
// its outbox.
type brokerClient struct {
	cfg    *brokerConfig
	fleets *fleets.Store
	// approvals holds the changes the devices hold back and the operator's
	// decisions on them.
	approvals *approvals.Store
	// audit takes the entry of each change a device reports as forced, and
	// of each renewal.
	audit *auditRecorder
	// enrollment issues the certificate a device renews its own with.
	enrollment *enrollment.Store
	// renewals are the renewals whose certificates the signer is asked for.
	renewals *renewals
	// overlap tells a device under the old CA to renew when its inventory
	// arrives while an overlap runs, and the Online ones when a connection
	// is subscribed, and is told when the broker refuses the fleet service.
	// It is set before the client is started.
	overlap *overlapPass
	// changed holds one token while a list is due.
	changed chan struct{}
	// up holds one token while a connection that came up is not subscribed
	// yet.
	up chan struct{}
	// connected says whether the connection is up, and subscribed whether
	// that connection is subscribed to what the devices send.
	connected  atomic.Bool
	subscribed atomic.Bool
	// routes are the messages the fleet service takes.
	routes map[uplinkRoute]uplinkHandler
	// lost is why the connection that was up went down, for the log; nil
	// when nothing said why.
	lost atomic.Pointer[string]
	// outbox holds the messages that wait to be sent to devices.
	outbox *outbox
	// nudges are the nudges whose responses may still come.
	nudges nudges

	mu     sync.Mutex
	cancel context.CancelFunc
	conn   *autopaho.ConnectionManager
	// done is closed when run has ended, and sent when sendWaiting has.
	done chan struct{}
	sent chan struct{}
}

func newBrokerClient(cfg *brokerConfig, fl *fleets.Store, appr *approvals.Store, recorder *auditRecorder, enroll *enrollment.Store) *brokerClient {
	c := &brokerClient{
		cfg: cfg, fleets: fl, approvals: appr, audit: recorder, enrollment: enroll, renewals: newRenewals(),
		changed: make(chan struct{}, 1), up: make(chan struct{}, 1), outbox: newOutbox(),
	}
	c.routes = c.uplinkRoutes()
	return c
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
			c.subscribed.Store(false)
			c.connected.Store(true)
			c.log(eventBrokerConnected).Info("connected to the broker")
			// The connection starts clean, so the subscription of the one
			// before is gone.
			select {
			case c.up <- struct{}{}:
			default:
			}
			// The broker keeps no list over a restart, and a change made
			// while the connection was down was not published.
			c.devicesChanged()
		},
		OnConnectionDown: func() bool {
			c.connected.Store(false)
			reason := "the connection was lost"
			if said := c.lost.Swap(nil); said != nil {
				reason = *said
			}
			c.log(eventBrokerUnreachable).WithField("error", reason).Warn("the connection to the broker was lost")
			return true
		},
		OnConnectError: func(err error) {
			c.connected.Store(false)
			c.log(eventBrokerUnreachable).WithField("error", err.Error()).Warn("the broker cannot be reached")
			// A broker that answers Not authorized refuses the fleet
			// service's certificate: during an overlap, one that was started
			// again and trusts the new CA alone.
			var refused *autopaho.ConnackError
			if errors.As(err, &refused) && refused.ReasonCode == connackNotAuthorized && c.overlap != nil {
				c.overlap.brokerRefused()
			}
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
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){
				func(r paho.PublishReceived) (bool, error) {
					c.receive(ctx, r.Packet)
					return true, nil
				},
			},
		},
	})
	if err != nil {
		cancel()
		return fmt.Errorf("connecting to the broker: %w", err)
	}
	c.cancel, c.conn, c.done, c.sent = cancel, conn, make(chan struct{}), make(chan struct{})
	c.renewals.start()
	go c.run(ctx, conn, c.done)
	go c.sendWaiting(ctx, conn, c.sent)
	return nil
}

// stop closes the connection and ends the attempts to connect. It does
// nothing when the client was not started or is stopped already.
func (c *brokerClient) stop() {
	c.mu.Lock()
	cancel, conn, done, sent := c.cancel, c.conn, c.done, c.sent
	c.cancel, c.conn, c.done, c.sent = nil, nil, nil, nil
	c.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	c.connected.Store(false)
	// The store is closed after this returns, so the publishing has to
	// have ended, and so has every renewal that records a certificate; the
	// connection is given a moment to say goodbye.
	c.renewals.stop()
	<-done
	<-sent
	select {
	case <-conn.Done():
	case <-time.After(brokerStopTimeout):
	}
}

// run subscribes each connection that came up and publishes a list whenever
// one is due, until ctx is done.
func (c *brokerClient) run(ctx context.Context, conn *autopaho.ConnectionManager, done chan<- struct{}) {
	defer close(done)
	// What failed over a connection that is up is tried again, with the
	// waits of the attempts to connect.
	backoff := brokerBackoff(c.cfg.retryCap)
	failures := 0
	var retry <-chan time.Time
	subscribeDue, listDue := false, false
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.up:
			subscribeDue = true
		case <-c.changed:
			listDue = true
		case <-retry:
		}
		retry = nil
		// A connection is subscribed before its list is published: the
		// broker admits a device once the list holds it, and what the device
		// sends then must find the subscription.
		select {
		case <-c.up:
			subscribeDue = true
		default:
		}
		failed := false
		if subscribeDue {
			err := c.subscribe(ctx, conn)
			switch {
			case err == nil:
				subscribeDue = false
				c.subscribed.Store(true)
				if c.overlap != nil {
					// The devices are reached from now on: those an overlap
					// could not tell to renew before are told.
					c.overlap.subscribed()
				}
			case ctx.Err() != nil:
				return
			case errors.Is(err, autopaho.ConnectionDownError):
				// The next connection is subscribed when it comes up.
				subscribeDue = false
			default:
				failed = true
				c.log(eventBrokerNotSubscribed).WithField("error", err.Error()).Warn("the devices' messages were not subscribed to")
			}
		}
		if listDue {
			devices, err := c.publish(ctx, conn)
			switch {
			case err == nil:
				listDue = false
				c.log(eventBrokerListPublished).WithField("devices", devices).Info("published the devices to the broker")
			case ctx.Err() != nil:
				return
			case errors.Is(err, autopaho.ConnectionDownError):
				// The next connection publishes the list.
				listDue = false
			default:
				failed = true
				c.log(eventBrokerListFailed).WithField("error", err.Error()).Warn("the devices were not published to the broker")
			}
		}
		if failed {
			failures++
			retry = time.After(backoff(failures))
		} else {
			failures = 0
		}
	}
}

// reachesDevices says whether the fleet service can send a device a message
// and hear its answer: the connection is up and subscribed to what the
// devices send. Until then a nudge's acknowledgement would be lost, and the
// status does not say connected.
func (c *brokerClient) reachesDevices() bool {
	return c.connected.Load() && c.subscribed.Load()
}

// subscribe subscribes the connection to what the devices send the fleet
// service, with QoS 1.
func (c *brokerClient) subscribe(ctx context.Context, conn *autopaho.ConnectionManager) error {
	ctx, cancel := context.WithTimeout(ctx, brokerPublishTimeout)
	defer cancel()
	_, err := conn.Subscribe(ctx, &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: uplinkFilter, QoS: 1}}})
	return err
}

// publish reads the DIDs of every device of the store, in ascending order,
// and every CA certificate the broker is to admit certificates under
// (enrollment.Store.AdmittedCAs), and publishes them
// retained with QoS 1 as {"devices": [...], "cas": <PEM>}: the broker admits
// a listed device with a certificate under any of these CAs, so that during
// an overlap it admits the old CA and the new one. It returns how many
// devices there are. CA certificates that cannot be read are an error, and
// nothing is published: the list the broker has stays, with its CAs.
func (c *brokerClient) publish(ctx context.Context, conn *autopaho.ConnectionManager) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, brokerPublishTimeout)
	defer cancel()

	dids := []string{}
	for after := ""; ; {
		page, err := c.fleets.ListDIDs(ctx, fleets.DeviceFilter{}, after, brokerListPage)
		if err != nil {
			return 0, err
		}
		dids = append(dids, page...)
		if len(page) < brokerListPage {
			break
		}
		after = page[len(page)-1]
	}
	trusted, err := c.cfg.admitted()
	if err != nil {
		return 0, fmt.Errorf("reading the CA certificates: %w", err)
	}
	payload, err := json.Marshal(struct {
		Devices []string `json:"devices"`
		CAs     string   `json:"cas"`
	}{dids, string(pki.EncodeCertificates(trusted))})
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
