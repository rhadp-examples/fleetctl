package registry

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
	"strings"
	"sync"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/pki"
)

// data is what the front was told over the broker: who is enrolled, the CA
// certificates the fleet service trusts, and what each device may pull. It
// is kept in memory alone; a front that was started again knows nothing
// until the broker has sent it the retained messages.
type data struct {
	mu sync.RWMutex
	// listed says that a list was read since the front was started.
	listed  bool
	devices map[string]struct{}
	cas     []*x509.Certificate
	// shards holds, for each shard that was published with devices, the
	// images of each of them.
	shards map[string]map[string][]string
}

// validDID says whether did is 32 lowercase hexadecimal characters.
func validDID(did string) bool {
	if len(did) != 32 {
		return false
	}
	return isHex(did)
}

// isHex says whether s is lowercase hexadecimal characters alone.
func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ready says whether the list was read.
func (d *data) ready() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.listed
}

// enrolled says whether the list names did.
func (d *data) enrolled(did string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	_, ok := d.devices[did]
	return ok
}

// trusted are the CA certificates of the last list.
func (d *data) trusted() []*x509.Certificate {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cas
}

// images are the images did may pull, and whether a shard names the device
// at all: one that no shard names is not known yet, which is not the same
// as one that may pull nothing.
func (d *data) images(did string) ([]string, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	set, ok := d.shards[broker.ImagesShard(did)][did]
	return set, ok
}

// setList takes a payload of the list topic. It returns the DIDs that were
// enrolled and are no more.
func (d *data) setList(payload []byte) (left []string, err error) {
	devices, cas, err := broker.ParseList(payload)
	if err != nil {
		return nil, err
	}
	for did := range devices {
		if !validDID(did) {
			return nil, errors.New("a device is listed under a name that is no DID")
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for did := range d.devices {
		if _, ok := devices[did]; !ok {
			left = append(left, did)
		}
	}
	d.listed, d.devices, d.cas = true, devices, cas
	return left, nil
}

// setShard takes a payload of the topic of shard: the images of its devices,
// or nothing, which forgets the shard. A shard is kept whether or not the
// list names its devices: the two arrive in any order.
func (d *data) setShard(shard string, payload []byte) error {
	if len(shard) != 3 || !isHex(shard) {
		return errors.New("the topic names no shard")
	}
	if len(payload) == 0 {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.shards, shard)
		return nil
	}
	var read struct {
		Devices map[string]*[]string `json:"devices"`
	}
	if err := json.Unmarshal(payload, &read); err != nil {
		return err
	}
	if read.Devices == nil {
		return errors.New(`no object "devices"`)
	}
	devices := make(map[string][]string, len(read.Devices))
	for did, set := range read.Devices {
		if !validDID(did) || !strings.HasPrefix(did, shard) {
			return errors.New("a device is named that is no DID of the shard")
		}
		if set == nil {
			return fmt.Errorf("the images of the device %s are no array", did)
		}
		for _, image := range *set {
			host, _, tag, digest, ok := catalog.SplitReference(image)
			if !ok || host == "" || tag != "" || digest == "" {
				return fmt.Errorf("%q is not <host>/<path>@sha256:<hex>", image)
			}
		}
		devices[did] = *set
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.shards == nil {
		d.shards = map[string]map[string][]string{}
	}
	d.shards[shard] = devices
	return nil
}

// Deliver takes a message the broker delivered: a list on broker.ListTopic,
// or a shard of the devices' images. A payload it cannot read is logged as
// invalid-front-data and changes nothing.
func (f *Front) Deliver(topic string, payload []byte) {
	var err error
	switch shard, isShard := strings.CutPrefix(topic, broker.ImagesTopicPrefix); {
	case topic == broker.ListTopic:
		var left []string
		if left, err = f.data.setList(payload); err == nil {
			f.left(left)
		}
	case isShard:
		err = f.data.setShard(shard, payload)
	default:
		err = errors.New("no topic the front reads")
	}
	if err != nil {
		f.log.write(entry{Level: levelWarn, Event: "invalid-front-data", Topic: topic, Error: err.Error()})
	}
}

// Enrolled says whether the list the front last read names the device did.
func (f *Front) Enrolled(did string) bool { return f.data.enrolled(did) }

// Images returns what the device did may pull as the front was last told,
// and whether it was told of the device at all.
func (f *Front) Images(did string) ([]string, bool) { return f.data.images(did) }

const (
	// brokerConnectTimeout bounds one attempt to connect to the broker, and
	// brokerSubscribeTimeout one attempt to subscribe.
	brokerConnectTimeout   = 10 * time.Second
	brokerSubscribeTimeout = 10 * time.Second
	// brokerKeepAlive is the keep-alive of the connection, in seconds.
	brokerKeepAlive = 30
	// DefaultBrokerRetryCap is the longest the front waits between two
	// attempts to connect to the broker.
	DefaultBrokerRetryCap = 30 * time.Second
)

// brokerClient is the front's connection to the broker.
type brokerClient struct {
	cancel context.CancelFunc
	conn   *autopaho.ConnectionManager
}

// stop closes the connection and ends the attempts to connect.
func (c *brokerClient) stop() {
	c.cancel()
	select {
	case <-c.conn.Done():
	case <-time.After(5 * time.Second):
	}
}

// parseBrokerURL reads tls://host:port.
func parseBrokerURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "tls" || u.Hostname() == "" || u.Port() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%q is not tls://host:port", raw)
	}
	return u, nil
}

// brokerCAs are the CA certificates the broker's certificate may be under:
// those of the CA file as it is now and those of the list last read, so
// that a broker whose certificate was issued under a new CA is known by the
// list that named that CA.
func (f *Front) brokerCAs() ([]*x509.Certificate, error) {
	file, err := pki.ReadCertificates(f.opts.CAFile)
	if err != nil {
		return nil, fmt.Errorf("reading the CA certificates: %w", err)
	}
	return append(file, f.data.trusted()...), nil
}

// connectBroker begins connecting to the broker at u and returns at once.
// The front connects again whenever the connection is lost, with waits that
// double from 1 s to the retry cap, and subscribes each connection to the
// list and to every shard.
func (f *Front) connectBroker(u *url.URL) (*brokerClient, error) {
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return nil, fmt.Errorf("making the broker client's id: %w", err)
	}
	limit := f.opts.BrokerRetryCap
	if limit <= 0 {
		limit = DefaultBrokerRetryCap
	}
	host := u.Hostname()
	ctx, cancel := context.WithCancel(context.Background())
	down := func(err string) {
		f.log.write(entry{Level: levelWarn, Event: "disconnected", Broker: u.String(), Error: err})
	}
	conn, err := autopaho.NewConnection(ctx, autopaho.ClientConfig{
		ServerUrls: []*url.URL{u},
		TlsCfg: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: host,
			// The certificate is read for each attempt: one that was issued
			// anew needs no restart.
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				cert, err := pki.LoadTLSCertificate(f.opts.BrokerClientCertFile, f.opts.BrokerClientKeyFile)
				if err != nil {
					return nil, err
				}
				return &cert, nil
			},
			// The library verifies against roots fixed when the
			// configuration is made; the CAs are those of this moment.
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				return broker.VerifyServer(cs, host, f.brokerCAs)
			},
		},
		KeepAlive:                     brokerKeepAlive,
		CleanStartOnInitialConnection: true,
		ConnectTimeout:                brokerConnectTimeout,
		ReconnectBackoff: func(attempt int) time.Duration {
			if attempt <= 0 {
				return 0
			}
			return min(time.Second<<min(attempt-1, 20), limit)
		},
		OnConnectionUp: func(cm *autopaho.ConnectionManager, _ *paho.Connack) {
			f.log.write(entry{Level: levelInfo, Event: "connected", Broker: u.String()})
			// The session of the connection before is gone with it.
			go f.subscribe(ctx, cm)
		},
		OnConnectionDown: func() bool {
			down("the connection was lost")
			return true
		},
		OnConnectError: func(err error) { down(err.Error()) },
		ClientConfig: paho.ClientConfig{
			// Each front has a client id of its own: the broker closes the
			// connection of a client whose id another one connects with.
			ClientID: "fleetreg-" + hex.EncodeToString(suffix),
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){
				func(r paho.PublishReceived) (bool, error) {
					f.Deliver(r.Packet.Topic, r.Packet.Payload)
					return true, nil
				},
			},
		},
	})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("connecting to the broker: %w", err)
	}
	return &brokerClient{cancel: cancel, conn: conn}, nil
}

// subscribe subscribes the connection that came up to the list and to every
// shard, with QoS 1, and tries again until it has or the connection is gone.
func (f *Front) subscribe(ctx context.Context, conn *autopaho.ConnectionManager) {
	for {
		attempt, cancel := context.WithTimeout(ctx, brokerSubscribeTimeout)
		_, err := conn.Subscribe(attempt, &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{
			{Topic: broker.ListTopic, QoS: 1},
			{Topic: broker.ImagesTopicPrefix + "#", QoS: 1},
		}})
		cancel()
		if err == nil || ctx.Err() != nil || errors.Is(err, autopaho.ConnectionDownError) {
			return
		}
		f.log.write(entry{Level: levelWarn, Event: "not-subscribed", Error: err.Error()})
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
