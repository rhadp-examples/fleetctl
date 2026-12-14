package device_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/local"
	"github.com/txsvc/fleetctl/internal/pki"
	"github.com/txsvc/fleetctl/internal/testutil"
)

// deviceType is the device type the tests' devices are images of.
const deviceType = "demo-a"

// fleetctlTimeout bounds one run of fleetctl.
const fleetctlTimeout = 30 * time.Second

// cloud is the cloud side of one test: the fleet service with the broker,
// both under one CA, and the fleet service's TLS proxy, which is where a
// device and the operator reach it.
type cloud struct {
	// Service is the running fleet service and Broker the running broker.
	Service *fleetdtest.Service
	Broker  *fleetdtest.Broker
	// Endpoint is the fleet service's address behind TLS,
	// https://127.0.0.1:<port>: what a seed's endpoint holds. Nothing listens
	// there before Listen.
	Endpoint string
	// CAFile holds the CA's certificate as PEM: what a seed's ca.crt holds.
	CAFile string
	// Asked is every request that arrived at the fleet service through the
	// TLS proxy, with its answer.
	Asked *asked
	// Log is what this cloud's fleet service logged about its broker and the
	// devices' messages, such as message-dropped: its own lines alone, though
	// the tests share one process and its log goes nowhere.
	Log *fleetdtest.Log
	// Signer is the signer of device certificates the test steers, in a cloud
	// that startSigningCloud started, and nil in every other, whose fleet
	// service signs as it does by itself.
	Signer *fleetdtest.Signer

	addr string
	// stopProxy stops the TLS proxy Listen started; nil before Listen.
	stopProxy func()
}

// startCloud starts the fleet service, the broker and the TLS proxy, and
// adds the device type the tests' devices have. Everything stops when the
// test ends.
func startCloud(t *testing.T) *cloud {
	t.Helper()
	c := newCloud(t)
	c.Listen(t, c.Broker.CA)
	return c
}

// newCloud is startCloud without the TLS proxy: Endpoint names a port
// nothing listens on until Listen. It is the first thing a test does, and
// from it on the test runs in parallel with the others: what a test waits
// for is its devices' own timing, and nothing of a cloud or of a device is
// shared with another test.
func newCloud(t *testing.T) *cloud {
	t.Helper()
	return newCloudWith(t, fleetdtest.Config{})
}

// newCloudWith is newCloud with a fleet service started as cfg says, beside
// the broker and the wait newCloud gives every fleet service.
func newCloudWith(t *testing.T, cfg fleetdtest.Config) *cloud {
	t.Helper()
	return newCloudSigning(t, cfg, false)
}

// newCloudSigning is newCloudWith, and when steered says so its fleet service
// issues device certificates with a signer the test steers, the cloud's
// Signer, under the broker's CA.
func newCloudSigning(t *testing.T, cfg fleetdtest.Config, steered bool) *cloud {
	t.Helper()
	build(t)
	t.Parallel()
	broker := fleetdtest.StartBroker(t)
	followed := broker.FollowLog(t)
	var signer *fleetdtest.Signer
	if steered {
		signer = fleetdtest.NewSigner(broker)
		cfg.Signer = signer
	}
	// A fleet service that lost its broker tries again within a second, so
	// that a test of a broker that comes back does not wait a minute for the
	// list of devices.
	cfg.Broker, cfg.BrokerRetryCap = broker, time.Second
	service := fleetdtest.StartWith(t, cfg)
	status, raw := service.Do(t, http.MethodPost, "/api/v1/device-types", service.AdminToken, map[string]any{
		"name": deviceType, "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
	})
	if status != http.StatusCreated {
		t.Fatalf("create the device type %s: status %d: %s", deviceType, status, raw)
	}

	// The TLS proxy's port, which is the test's until it ends.
	addr := testutil.ClaimPort(t)
	c := &cloud{
		Service: service, Broker: broker,
		Endpoint: "https://" + addr, CAFile: broker.CAFile,
		Asked: &asked{}, Log: followed, Signer: signer, addr: addr,
	}
	return c
}

// Listen starts the TLS proxy on Endpoint's port with a server certificate
// under ca, which is the cloud's own CA unless the test means a server a
// device must not trust. The proxy stops when the test ends.
func (c *cloud) Listen(t *testing.T, ca *pki.KeyPair) {
	t.Helper()
	// Between the proxy and the fleet service, a hop that records what
	// passes: a request the proxy never passed on never arrived.
	target, err := url.Parse(c.Service.URL)
	if err != nil {
		t.Fatalf("the fleet service's URL: %v", err)
	}
	forward := httputil.NewSingleHostReverseProxy(target)
	recorder := &http.Server{Handler: c.Asked.recording(forward), ReadHeaderTimeout: 30 * time.Second}
	plain, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the recording hop: %v", err)
	}
	go func() { _ = recorder.Serve(plain) }()

	cert, err := pki.NewServerCert(ca, time.Now(), []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make the proxy's server certificate: %v", err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	if err := cert.Write(certFile, keyFile); err != nil {
		t.Fatalf("write the proxy's server certificate: %v", err)
	}
	var proxy *local.Proxy
	err = testutil.ListenWhenFree(func() (err error) {
		proxy, err = local.ListenProxy(local.ProxyOptions{
			Listen: c.addr, Upstream: plain.Addr().String(), CertFile: certFile, KeyFile: keyFile,
			// A device that does not trust the certificate ends the handshake,
			// which the proxy would log for every attempt.
			ErrorLog: log.New(io.Discard, "", 0),
		})
		return err
	})
	if err != nil {
		t.Fatalf("start the TLS proxy on %s: %v", c.addr, err)
	}
	go func() { _ = proxy.Serve() }()
	var once sync.Once
	c.stopProxy = func() {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = proxy.Shutdown(ctx)
			_ = recorder.Shutdown(ctx)
		})
	}
	t.Cleanup(c.stopProxy)
}

// ListenAnew stops the TLS proxy and starts it again on the same port with a
// server certificate under ca: what the fleet service's address shows once
// its certificate was issued anew after the CA was replaced. What Asked
// holds stays.
func (c *cloud) ListenAnew(t *testing.T, ca *pki.KeyPair) {
	t.Helper()
	if c.stopProxy == nil {
		t.Fatalf("the cloud's TLS proxy was never started")
	}
	c.stopProxy()
	c.Listen(t, ca)
}

// A cloud's endpoint is its own before its TLS proxy listens: the system
// gives the port to no listener on port 0 and to no connection that leaves,
// and a proxy whose port something else holds for a moment listens once the
// port is free, instead of failing the test.
func TestACloudsEndpointIsAPortTheSystemGivesNobodyElseAndItsProxyWaitsForIt(t *testing.T) {
	c := newCloud(t)
	_, port, err := net.SplitHostPort(c.addr)
	if err != nil {
		t.Fatalf("the endpoint's address %q: %v", c.addr, err)
	}
	if n, err := strconv.Atoi(port); err != nil || n < testutil.FirstClaimedPort || n > testutil.LastClaimedPort {
		t.Errorf("the endpoint's port is %s, want one of %d to %d, which the system hands out to nobody",
			port, testutil.FirstClaimedPort, testutil.LastClaimedPort)
	}

	taken, err := net.Listen("tcp", c.addr)
	if err != nil {
		t.Fatalf("take the endpoint's port: %v", err)
	}
	freed := time.AfterFunc(300*time.Millisecond, func() { _ = taken.Close() })
	defer freed.Stop()
	defer taken.Close()

	c.Listen(t, c.Broker.CA)
	// The proxy answers there, not the listener that held the port.
	c.Fleetctl(t, "enrollment", "list")
}

// Fleetctl runs the built fleetctl as the operator, with the admin's
// credential, against the fleet service's TLS endpoint, and returns its
// stdout. A run that does not exit 0 fails the test.
func (c *cloud) Fleetctl(t *testing.T, args ...string) string {
	t.Helper()
	args = append(args, "--endpoint-url", c.Endpoint, "--ca-file", c.CAFile, "--api-key", c.Service.AdminToken)
	stdout, stderr, exit := testutil.Run(t, built.fleetctl, testutil.FleetctlEnv(t.TempDir()), nil, fleetctlTimeout, args...)
	if exit != 0 {
		t.Fatalf("fleetctl %s: exit %d: %s", strings.Join(args[:len(args)-6], " "), exit, stderr)
	}
	return stdout
}

// enrollmentToken is an enrollment token as the fleet service answers it
// once, when it is issued.
type enrollmentToken struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

// Token issues one enrollment token with the admin's credential. It asks the
// fleet service itself, so that a test has a token before its TLS proxy
// listens.
func (c *cloud) Token(t *testing.T) enrollmentToken {
	t.Helper()
	status, raw := c.Service.Do(t, http.MethodPost, "/api/v1/enrollment-tokens", c.Service.AdminToken, map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("issue an enrollment token: status %d: %s", status, raw)
	}
	var issued struct {
		Items []enrollmentToken `json:"items"`
	}
	fleetdtest.Decode(t, raw, &issued)
	if len(issued.Items) != 1 || issued.Items[0].Token == "" || issued.Items[0].ID == "" {
		t.Fatalf("the fleet service issued %s, want one token with its id", raw)
	}
	return issued.Items[0]
}

// enrollmentRequest is an enrollment request as `fleetctl enrollment list`
// prints it.
type enrollmentRequest struct {
	DID          string `json:"did"`
	State        string `json:"state"`
	DeviceType   string `json:"device_type"`
	Architecture string `json:"architecture"`
}

// Enrollment returns the enrollment request of did as `fleetctl enrollment
// list` shows it, and whether there is one.
func (c *cloud) Enrollment(t *testing.T, did string) (enrollmentRequest, bool) {
	t.Helper()
	var listed struct {
		Items []enrollmentRequest `json:"items"`
	}
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "enrollment", "list"), &listed)
	for _, r := range listed.Items {
		if r.DID == did {
			return r, true
		}
	}
	return enrollmentRequest{}, false
}

// shownDevice is a device as the fleet service shows it: its state, its
// desired state, and its last inventory with the time it arrived, both nil
// before the first one.
type shownDevice struct {
	DID     string `json:"did"`
	State   string `json:"state"`
	Desired struct {
		Change     int64   `json:"change"`
		Release    *string `json:"release"`
		UpdateMode string  `json:"update_mode"`
	} `json:"desired"`
	Actual   map[string]any `json:"actual"`
	LastSeen *time.Time     `json:"last_seen"`
	// Certificate is what the fleet service recorded of the certificate it
	// last issued the device: when it expires and the CA it is under.
	Certificate *struct {
		NotAfter time.Time `json:"not_after"`
		CA       string    `json:"ca"`
	} `json:"certificate"`
}

// Show returns a device as `fleetctl device show` prints it.
func (c *cloud) Show(t *testing.T, did string) shownDevice {
	t.Helper()
	var shown shownDevice
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "device", "show", did), &shown)
	return shown
}

// Stored returns a device as the fleet service holds it now, asked without
// fleetctl and without the TLS proxy: what a test reads many times a second.
func (c *cloud) Stored(t *testing.T, did string) shownDevice {
	t.Helper()
	status, raw := c.Service.Do(t, http.MethodGet, "/api/v1/devices/"+did, c.Service.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("read the device %s: status %d: %s", did, status, raw)
	}
	var shown shownDevice
	fleetdtest.Decode(t, raw, &shown)
	return shown
}

// exchange is one request that arrived at the fleet service, and its answer.
type exchange struct {
	// At is when the request arrived.
	At     time.Time
	Method string
	Path   string
	// Body is the request's body and Answer the answer's.
	Body   []byte
	Status int
	Answer []byte
}

// State is the state the answer names, as the device's two endpoints answer
// it, or "" when the answer names none.
func (e exchange) State() string {
	var answer struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(e.Answer, &answer)
	return answer.State
}

// asked collects the exchanges of one cloud.
type asked struct {
	// Lose, when a test sets it before the device starts, is asked about
	// every exchange the fleet service has answered: an answer it claims
	// never reaches the device, whose connection is cut instead.
	Lose func(exchange) bool

	mu   sync.Mutex
	list []exchange
}

// recording passes every request on to next and keeps it with its answer,
// which it passes on unless Lose claims it.
func (a *asked) recording(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e := exchange{At: time.Now(), Method: r.Method, Path: r.URL.Path}
		e.Body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(e.Body))
		answer := httptest.NewRecorder()
		next.ServeHTTP(answer, r)
		e.Status, e.Answer = answer.Code, answer.Body.Bytes()
		a.mu.Lock()
		a.list = append(a.list, e)
		a.mu.Unlock()
		if a.Lose != nil && a.Lose(e) {
			// The server ends the connection without an answer.
			panic(http.ErrAbortHandler)
		}
		for name, values := range answer.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(answer.Code)
		_, _ = w.Write(e.Answer)
	})
}

// Of returns the exchanges of a device with the fleet service so far, in
// the order their answers were given: its enrollment requests, method POST,
// or its requests for the outcome, method GET. An empty method means both.
func (a *asked) Of(did, method string) []exchange {
	a.mu.Lock()
	defer a.mu.Unlock()
	var found []exchange
	for _, e := range a.list {
		var mine bool
		switch e.Method {
		case http.MethodPost:
			var body struct {
				DID string `json:"did"`
			}
			mine = e.Path == "/enroll/requests" && json.Unmarshal(e.Body, &body) == nil && body.DID == did
		case http.MethodGet:
			mine = e.Path == "/enroll/requests/"+did
		}
		if mine && (method == "" || method == e.Method) {
			found = append(found, e)
		}
	}
	return found
}

// ToDevices returns every exchange on the device's two endpoints so far,
// whatever the device.
func (a *asked) ToDevices() []exchange {
	a.mu.Lock()
	defer a.mu.Unlock()
	var found []exchange
	for _, e := range a.list {
		if strings.HasPrefix(e.Path, "/enroll/") {
			found = append(found, e)
		}
	}
	return found
}
