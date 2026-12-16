// Package fleetdtest runs the real fleet service for the tests of packages
// whose routes it serves, and sends it requests as an operator would. Only
// tests import it.
//
// NewBroker and StartBroker give a test the MQTT broker beside the fleet
// service, both under one CA, CaptureLog what the fleet service logs and
// Broker.FollowLog what it logs about one broker, ConnectMQTT a client of a
// broker, and Broker.Connect one that publishes as a device does, such as an
// InventoryPublication, a DesiredStateRequest, a FeatureRequest or a
// RenewalRequest, reads what the broker sends
// it, and acknowledges the fleet service's nudges (AnswerNudges,
// NudgeResponse). NewSigner gives the fleet service a signer of device
// certificates the test steers.
//
// A test that starts the fleet service with a broker may run in parallel
// with others that do: the fleet service is given the CA and the broker's
// address as options, and XDG_CONFIG_HOME, where apikit's first start writes
// the admin token and which apikit takes from the environment alone, is set
// only while one fleet service is being started. A test that asks a fleet
// service without a broker to take an enrollment request, or that captures
// the log, changes its process and runs alone.
package fleetdtest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/enrollment"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/kube"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/testutil"
)

// Service is a fleet service started for one test on a fresh database that
// went through apikit's first start.
type Service struct {
	// Server is the running fleet service.
	Server *fleetd.Server
	// URL is where it listens, http://127.0.0.1:<port>.
	URL string
	// AdminToken is the admin token its first start made.
	AdminToken string
	// Dir is the directory of its database and of apikit's configuration.
	Dir string

	// ownCA says that the fleet service was started with the CA of its
	// broker, whatever the environment names.
	ownCA bool
	stop  func(testing.TB)
}

// starting is held while a fleet service is being started: XDG_CONFIG_HOME
// names its directory for that long, and no longer.
var starting sync.Mutex

// withConfigDir runs start with XDG_CONFIG_HOME naming dir, which is where
// apikit looks for its configuration and writes the admin token of a first
// start, and then puts back what the variable held. Only one start runs at a
// time.
func withConfigDir(t testing.TB, dir string, start func()) {
	t.Helper()
	starting.Lock()
	defer starting.Unlock()
	const name = "XDG_CONFIG_HOME"
	before, was := os.LookupEnv(name)
	if err := os.Setenv(name, dir); err != nil {
		t.Fatalf("set %s: %v", name, err)
	}
	defer func() {
		if was {
			_ = os.Setenv(name, before)
		} else {
			_ = os.Unsetenv(name)
		}
	}()
	start()
}

// ErrorBody is the error envelope every refusal of the fleet service carries.
type ErrorBody struct {
	Error struct {
		Code      int    `json:"code"`
		Message   string `json:"message"`
		ErrorType string `json:"error_type"`
	} `json:"error"`
}

// Start bootstraps a fresh database in a temporary directory, which is also
// apikit's configuration directory, and starts the fleet service on a free
// loopback port. The service is stopped when the test ends.
func Start(t testing.TB) *Service {
	t.Helper()
	return StartWith(t, Config{})
}

// Config is how StartWith starts the fleet service.
type Config struct {
	// Dir is the directory of the database and of apikit's configuration;
	// a new temporary directory when empty. When it holds the database of an
	// earlier start, the fleet service starts again on it, with no first
	// start.
	Dir string
	// AdminToken is the admin token of the database in Dir when the fleet
	// service starts again on it, which only its first start answered.
	AdminToken string
	// Now is the clock of the fleet service's enrollment; time.Now when nil.
	Now func() time.Time
	// Signer issues the certificates of approved devices; the signer
	// FLEETD_SIGNER names when nil.
	Signer enrollment.Signer
	// SignTimeout is how long an approval waits for the signer; 30 s when 0.
	SignTimeout time.Duration
	// Extensions are parts of the fleet service beyond its own, such as a
	// test's routes and the MCP tools of their actions.
	Extensions []fleetd.Extension
	// Commands are the names of fleetctl's commands every MCP tool needs one
	// of; fleetctl's own when nil.
	Commands []string
	// Broker is the broker the fleet service connects to, running or not,
	// with the client certificate the broker made for it; none when nil. The
	// fleet service then runs under the broker's CA, whatever
	// FLEETD_CA_CERT_FILE and FLEETD_CA_KEY_FILE name, and tells approved
	// devices the broker's URL, unless FLEETD_BROKER_PUBLIC_URL names another.
	Broker *Broker
	// BrokerRetryCap is the longest the fleet service waits between two
	// attempts to connect to the broker; 60 s when 0.
	BrokerRetryCap time.Duration
	// NoNudges keeps the fleet service from telling a device that its desired
	// state changed, so that a test sees the device find a change by itself.
	NoNudges bool
	// EntitlementPassInterval is how often the fleet service looks for
	// entitlements that ended; 60 s when 0.
	EntitlementPassInterval time.Duration
	// RenewalSignTimeout is how long a device's renewal waits for the signer;
	// 60 s when 0.
	RenewalSignTimeout time.Duration
	// CAOverlap is how long the overlap lasts that starts when the CA is
	// replaced; 30 days when 0.
	CAOverlap time.Duration
	// CAPollInterval is how often the fleet service looks whether the CA of
	// its file was replaced; 60 s when 0.
	CAPollInterval time.Duration
	// Kube is the Kubernetes API the fleet service asks cert-manager through
	// to issue its server certificates anew when an overlap ends; none when
	// nil.
	Kube *kube.Config
	// ServerCertificates are the names of the Certificates it asks for; those
	// FLEETD_SERVER_CERTIFICATES names, else the two of the manifests, when
	// nil.
	ServerCertificates []string
	// RegistryPublicURL and RegistryCredentialURL are the two addresses of
	// the registry front devices pull through; no front when both are "".
	RegistryPublicURL     string
	RegistryCredentialURL string
}

// StartWith starts the fleet service as cfg says on a free loopback port: on
// a fresh database that it bootstraps, or again on the database of an
// earlier start. The service is stopped when the test ends, unless the test
// stopped it before.
func StartWith(t testing.TB, cfg Config) *Service {
	t.Helper()
	dir := cfg.Dir
	if dir == "" {
		dir = t.TempDir()
	}
	dbPath := filepath.Join(dir, "fleetd.db")
	token := cfg.AdminToken
	opts := fleetd.Options{
		DBPath: dbPath, Addr: "127.0.0.1:0", Now: cfg.Now, Signer: cfg.Signer, SignTimeout: cfg.SignTimeout,
		Extensions: cfg.Extensions, Commands: cfg.Commands, BrokerRetryCap: cfg.BrokerRetryCap, NoNudges: cfg.NoNudges,
		EntitlementPassInterval: cfg.EntitlementPassInterval, RenewalSignTimeout: cfg.RenewalSignTimeout,
		CAOverlap: cfg.CAOverlap, CAPollInterval: cfg.CAPollInterval,
		Kube: cfg.Kube, ServerCertificates: cfg.ServerCertificates,
		RegistryPublicURL: cfg.RegistryPublicURL, RegistryCredentialURL: cfg.RegistryCredentialURL,
	}
	if b := cfg.Broker; b != nil {
		opts.BrokerURL = b.URL
		opts.BrokerClientCertFile, opts.BrokerClientKeyFile = b.ClientCertFile, b.ClientKeyFile
		opts.CACertFile, opts.CAKeyFile = b.CAFile, b.CAKeyFile
		if os.Getenv(enrollment.BrokerPublicURLEnv) == "" {
			opts.BrokerPublicURL = b.URL
		}
	}
	var srv *fleetd.Server
	withConfigDir(t, dir, func() {
		if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
			token, err = fleetd.Bootstrap(fleetd.Options{DBPath: dbPath, AdminEmail: "admin@example.invalid"})
			if err != nil {
				t.Fatalf("first start: %v", err)
			}
		}
		var err error
		if srv, err = fleetd.New(opts); err != nil {
			t.Fatalf("fleetd.New: %v", err)
		}
	})
	errc := make(chan error, 1)
	go func() { errc <- srv.Start() }()

	deadline := time.Now().Add(10 * time.Second)
	for srv.Addr() == "" {
		select {
		case err := <-errc:
			t.Fatalf("Start returned before listening: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the fleet service did not listen within 10s")
		}
		time.Sleep(10 * time.Millisecond)
	}

	var once sync.Once
	stop := func(t testing.TB) {
		once.Do(func() {
			_ = srv.Shutdown(context.Background())
			if err := <-errc; err != nil {
				t.Errorf("Start: %v", err)
			}
		})
	}
	t.Cleanup(func() { stop(t) })
	return &Service{Server: srv, URL: "http://" + srv.Addr(), AdminToken: token, Dir: dir, ownCA: cfg.Broker != nil, stop: stop}
}

// Stop shuts the fleet service down and closes its database, so that a test
// can read the database file or start the service again on Dir.
func (s *Service) Stop(t testing.TB) {
	t.Helper()
	s.stop(t)
}

// Do sends one request to path, such as /api/v1/device-types, with an
// optional bearer token and body, and returns the status and the body of the
// answer. A []byte body is sent as it is, any other body that is not nil as
// JSON.
func (s *Service) Do(t testing.TB, method, path, token string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		r = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.URL+path, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, raw
}

// Decode parses a JSON body into v, and fails the test when it cannot.
func Decode(t testing.TB, raw []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
}

// DecodeError parses the error envelope of a refusal, and fails the test when
// the body is not one.
func DecodeError(t testing.TB, raw []byte) ErrorBody {
	t.Helper()
	var e ErrorBody
	Decode(t, raw, &e)
	if e.Error.Code == 0 {
		t.Fatalf("body %s is not an error envelope", raw)
	}
	return e
}

// CreateLocalUser creates a user without an identity provider, with the admin
// token, and returns its id.
func (s *Service) CreateLocalUser(t testing.TB, username string) string {
	t.Helper()
	status, raw := s.Do(t, http.MethodPost, "/api/v1/users", s.AdminToken, map[string]string{
		"username": username,
		"email":    username + "@example.invalid",
	})
	if status != http.StatusCreated {
		t.Fatalf("create user %s: status %d: %s", username, status, raw)
	}
	var user struct {
		ID string `json:"id"`
	}
	Decode(t, raw, &user)
	return user.ID
}

// CreateToken creates a personal access token for userID that carries
// permissions, each "resource:action", with the admin token, and returns its
// plaintext.
func (s *Service) CreateToken(t testing.TB, userID string, permissions ...string) string {
	t.Helper()
	status, raw := s.Do(t, http.MethodPost, "/api/v1/users/"+userID+"/tokens", s.AdminToken, map[string]any{
		"name":        "agent-" + strings.ReplaceAll(strings.Join(permissions, "-"), ":", "-"),
		"permissions": permissions,
	})
	if status != http.StatusCreated {
		t.Fatalf("create token %v: status %d: %s", permissions, status, raw)
	}
	var tok struct {
		Token string `json:"token"`
	}
	Decode(t, raw, &tok)
	return tok.Token
}

// RequestEnrollment has a new device with the DID did ask to enroll as a
// device of the device type deviceType, for aarch64, with an enrollment token
// it issues with the admin token, as RequestEnrollmentWith does.
func (s *Service) RequestEnrollment(t testing.TB, did, deviceType string) {
	t.Helper()
	status, raw := s.Do(t, http.MethodPost, "/api/v1/enrollment-tokens", s.AdminToken, map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("issue enrollment token: status %d: %s", status, raw)
	}
	var issued struct {
		Items []struct {
			Token string `json:"token"`
		} `json:"items"`
	}
	Decode(t, raw, &issued)
	if len(issued.Items) != 1 {
		t.Fatalf("issued %d enrollment tokens, want 1: %s", len(issued.Items), raw)
	}
	s.RequestEnrollmentWith(t, issued.Items[0].Token, did, deviceType)
}

// RequestEnrollmentWith has a new device with the DID did ask to enroll as a
// device of the device type deviceType, for aarch64, with the enrollment token
// token: it sends the device's enrollment request with a signing request of a
// new key with did as its common name, and fails the test unless the request
// is Pending. When the fleet service has no broker and FLEETD_CA_CERT_FILE
// names no CA, it first gives the fleet service a CA of its own, in files of
// a temporary directory, for the rest of the test, so that an approval of the
// request with POST /api/v1/enrollments/<did>/approve adds the device.
func (s *Service) RequestEnrollmentWith(t testing.TB, token, did, deviceType string) {
	t.Helper()
	if !s.ownCA && os.Getenv(enrollment.CACertFileEnv) == "" {
		ca, err := pki.NewCA(time.Now())
		if err != nil {
			t.Fatalf("make CA: %v", err)
		}
		dir := t.TempDir()
		certFile, keyFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
		if err := ca.Write(certFile, keyFile); err != nil {
			t.Fatalf("write CA: %v", err)
		}
		t.Setenv(enrollment.CACertFileEnv, certFile)
		t.Setenv(enrollment.CAKeyFileEnv, keyFile)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate device key: %v", err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: did}}, key)
	if err != nil {
		t.Fatalf("create signing request: %v", err)
	}
	status, raw := s.Do(t, http.MethodPost, "/enroll/requests", "", map[string]string{
		"token":        token,
		"did":          did,
		"device_type":  deviceType,
		"architecture": "aarch64",
		"csr":          string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})),
	})
	if status != http.StatusAccepted {
		t.Fatalf("enrollment request of %s: status %d, want 202: %s", did, status, raw)
	}
}

// Signer is a stand-in for the signer of device certificates that a test
// steers while the fleet service runs: it signs under the CA in the broker's
// CA files as they are at each issue, so that a test that replaces them gets
// certificates under the new CA, with a validity the test sets, from the
// machine's time, counts how often it was asked, and blocks or refuses on
// demand.
type Signer struct {
	certFile, keyFile string

	mu       sync.Mutex
	validity time.Duration
	calls    int
	refusal  string
	blocked  chan struct{}
}

// NewSigner returns a signer under the CA of b that issues certificates valid
// for enrollment.DeviceCertValidity from the machine's time, as the fleet
// service's own signer does; give it to the fleet service as Config.Signer.
func NewSigner(b *Broker) *Signer {
	return &Signer{certFile: b.CAFile, keyFile: b.CAKeyFile, validity: enrollment.DeviceCertValidity}
}

// SetValidity makes every certificate issued from now on valid for validity
// from the time it is issued at.
func (s *Signer) SetValidity(validity time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.validity = validity
}

// Calls is how often the signer was asked to sign, whatever became of it.
func (s *Signer) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// Refuse makes the signer refuse every request from now on with reason, and
// sign again when reason is "".
func (s *Signer) Refuse(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusal = reason
}

// Block makes every request from now on wait, whatever becomes of its
// context, until release is called; each then goes on as if it had just
// arrived. release may be called more than once.
func (s *Signer) Block() (release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	blocked := make(chan struct{})
	s.blocked = blocked
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			if s.blocked == blocked {
				s.blocked = nil
			}
			s.mu.Unlock()
			close(blocked)
		})
	}
}

// Sign issues the certificate for csr's key with did as its common name, as
// the fleet service's local signer does but for the validity the test set,
// from the machine's time; it waits first while the signer is blocked, and
// refuses while it is told to.
func (s *Signer) Sign(_ context.Context, csr *x509.CertificateRequest, did string) ([]byte, error) {
	s.mu.Lock()
	s.calls++
	blocked := s.blocked
	s.mu.Unlock()
	if blocked != nil {
		<-blocked
	}
	s.mu.Lock()
	refusal, validity := s.refusal, s.validity
	s.mu.Unlock()
	if refusal != "" {
		return nil, &enrollment.SignerRefusedError{Reason: refusal}
	}
	ca, err := pki.Load(s.certFile, s.keyFile)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", enrollment.ErrSignerUnavailable, err)
	}
	return issue(ca, csr.PublicKey, did, time.Now(), validity)
}

// issue signs a device certificate for the key public with commonName as its
// common name under ca, valid from 30 s before now for validity after it, and
// returns it as PEM.
func issue(ca *pki.KeyPair, public any, commonName string, now time.Time, validity time.Duration) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("make a serial number: %w", err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    now.Add(-30 * time.Second),
		NotAfter:     now.Add(validity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca.Cert, public, ca.Key)
	if err != nil {
		return nil, fmt.Errorf("sign the certificate of %s: %w", commonName, err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// DeviceCertificate issues a device certificate under ca for the key of csr,
// a PEM certificate signing request such as a device sends, with commonName
// as its common name whatever the request names, valid for validity from the
// machine's time: what a test answers a device with in the fleet service's
// place, under a CA of its choice. It returns the certificate as PEM.
func DeviceCertificate(t testing.TB, ca *pki.KeyPair, csr, commonName string, validity time.Duration) string {
	t.Helper()
	block, _ := pem.Decode([]byte(csr))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		t.Fatalf("%q is no PEM certificate signing request", csr)
	}
	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatalf("parse the certificate signing request: %v", err)
	}
	issued, err := issue(ca, request.PublicKey, commonName, time.Now(), validity)
	if err != nil {
		t.Fatalf("issue a device certificate: %v", err)
	}
	return string(issued)
}

// Broker is an MQTT broker of internal/broker for one test, on a port of
// 127.0.0.1 it keeps when it is stopped and started again, with the CA that
// everything of the test is under: the broker's server certificate, the
// fleet service's client certificate, and the certificates of the devices the
// fleet service approves.
type Broker struct {
	// CA is the CA's certificate and key; CAFile and CAKeyFile hold them as
	// PEM. A fleet service started with the broker runs under it.
	CA        *pki.KeyPair
	CAFile    string
	CAKeyFile string
	// Addr is where the broker listens while it runs, 127.0.0.1:<port>, and
	// URL the same as tls://127.0.0.1:<port>.
	Addr string
	URL  string
	// Log is what the broker logged, over every start.
	Log *Log
	// ClientCertFile and ClientKeyFile hold the fleet service's client
	// certificate, common name fleet-service, and its key as PEM.
	ClientCertFile string
	ClientKeyFile  string

	certFile, keyFile string

	mu      sync.Mutex
	running *broker.Broker
}

// NewBroker makes the CA, the broker's server certificate for 127.0.0.1 and
// the fleet service's client certificate in a temporary directory, and claims
// a port, which is the broker's until the test ends. A fleet service that StartWith starts with the broker signs
// device certificates under the CA, which the broker admits. The broker does
// not run until Start.
func NewBroker(t testing.TB) *Broker {
	t.Helper()
	now := time.Now()
	ca, err := pki.NewCA(now)
	if err != nil {
		t.Fatalf("make CA: %v", err)
	}
	server, err := pki.NewServerCert(ca, now, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make the broker's server certificate: %v", err)
	}
	client, err := pki.NewClientCert(ca, now, broker.FleetService)
	if err != nil {
		t.Fatalf("make the fleet service's client certificate: %v", err)
	}
	dir := t.TempDir()
	b := &Broker{
		CA: ca, CAFile: filepath.Join(dir, "ca.crt"), CAKeyFile: filepath.Join(dir, "ca.key"),
		Log:            &Log{},
		ClientCertFile: filepath.Join(dir, "fleet-service.crt"), ClientKeyFile: filepath.Join(dir, "fleet-service.key"),
		certFile: filepath.Join(dir, "broker.crt"), keyFile: filepath.Join(dir, "broker.key"),
	}
	for _, f := range []struct {
		pair      *pki.KeyPair
		cert, key string
	}{
		{ca, b.CAFile, b.CAKeyFile},
		{server, b.certFile, b.keyFile},
		{client, b.ClientCertFile, b.ClientKeyFile},
	} {
		if err := f.pair.Write(f.cert, f.key); err != nil {
			t.Fatalf("write %s: %v", f.cert, err)
		}
	}

	b.Addr = testutil.ClaimPort(t)
	b.URL = "tls://" + b.Addr

	t.Cleanup(func() { b.Stop(t) })
	return b
}

// StartBroker is NewBroker with the broker started.
func StartBroker(t testing.TB) *Broker {
	t.Helper()
	b := NewBroker(t)
	b.Start(t)
	return b
}

// Start starts the broker on Addr, once the port is free; it must not be
// running. A broker that is
// started again knows no device list until the fleet service publishes one.
// The broker is stopped when the test ends, unless the test stopped it before.
func (b *Broker) Start(t testing.TB) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running != nil {
		t.Fatalf("the broker on %s is running already", b.Addr)
	}
	var running *broker.Broker
	err := testutil.ListenWhenFree(func() (err error) {
		running, err = broker.Start(broker.Options{
			Addr: b.Addr, CertFile: b.certFile, KeyFile: b.keyFile, CAFile: b.CAFile, Log: b.Log,
		})
		return err
	})
	if err != nil {
		t.Fatalf("start the broker on %s: %v", b.Addr, err)
	}
	b.running = running
}

// Stop stops the broker, closing every connection; nothing listens on Addr
// until Start. It does nothing when the broker does not run.
func (b *Broker) Stop(t testing.TB) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running == nil {
		return
	}
	if err := b.running.Close(); err != nil {
		t.Errorf("stop the broker on %s: %v", b.Addr, err)
	}
	b.running = nil
}

// ReplaceCA makes a new CA and writes its certificate and key over CAFile and
// CAKeyFile, each in one step, the key first, as cert-manager replaces the CA
// under a running fleet service and broker: whoever reads the certificate
// finds the key that belongs to it. It returns the new CA. CA stays the CA
// the broker was made with, the old one from then on: the broker's server
// certificate and the fleet service's client certificate are still under it,
// and so is every certificate ClientCert and Connect issue.
func (b *Broker) ReplaceCA(t testing.TB) *pki.KeyPair {
	t.Helper()
	ca, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("make a new CA: %v", err)
	}
	keyPEM, err := ca.KeyPEM()
	if err != nil {
		t.Fatalf("encode the new CA's key: %v", err)
	}
	for _, f := range []struct {
		path string
		data []byte
		perm os.FileMode
	}{
		{b.CAKeyFile, keyPEM, 0o600},
		{b.CAFile, ca.CertPEM(), 0o644},
	} {
		next := f.path + ".next"
		if err := os.WriteFile(next, f.data, f.perm); err != nil {
			t.Fatalf("write %s: %v", next, err)
		}
		if err := os.Rename(next, f.path); err != nil {
			t.Fatalf("replace %s: %v", f.path, err)
		}
	}
	return ca
}

// ReissueCertificates issues the broker's server certificate and the fleet
// service's client certificate anew under ca and writes each over the one
// before, as cert-manager does when it is asked to issue them anew after the
// CA was replaced. The running broker and fleet service read them at their
// next connection, and ca is the CA of the test's own clients from then on
// (CA).
func (b *Broker) ReissueCertificates(t testing.TB, ca *pki.KeyPair) {
	t.Helper()
	server, err := pki.NewServerCert(ca, time.Now(), []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make the broker's server certificate: %v", err)
	}
	replacePair(t, server, b.certFile, b.keyFile)
	b.ReissueClientCertificate(t, ca)
	b.CA = ca
}

// ReissueClientCertificate issues the fleet service's client certificate
// anew under ca and writes it over the one before, as cert-manager does when
// it is asked to issue that Certificate alone. The running fleet service
// reads it at its next connection. The broker's server certificate and CA
// stay as they are.
func (b *Broker) ReissueClientCertificate(t testing.TB, ca *pki.KeyPair) {
	t.Helper()
	client, err := pki.NewClientCert(ca, time.Now(), broker.FleetService)
	if err != nil {
		t.Fatalf("make the fleet service's client certificate: %v", err)
	}
	replacePair(t, client, b.ClientCertFile, b.ClientKeyFile)
}

// replacePair writes the certificate and the key of pair over certFile and
// keyFile. The key first: a certificate read with the key before it is no
// pair, and each file is replaced whole.
func replacePair(t testing.TB, pair *pki.KeyPair, certFile, keyFile string) {
	t.Helper()
	keyPEM, err := pair.KeyPEM()
	if err != nil {
		t.Fatalf("encode the key of %s: %v", certFile, err)
	}
	for _, file := range []struct {
		path string
		data []byte
	}{{keyFile, keyPEM}, {certFile, pair.CertPEM()}} {
		next := file.path + ".next"
		if err := os.WriteFile(next, file.data, 0o600); err != nil {
			t.Fatalf("write %s: %v", next, err)
		}
		if err := os.Rename(next, file.path); err != nil {
			t.Fatalf("replace %s: %v", file.path, err)
		}
	}
}

// ClientCert issues a client certificate for commonName under the CA, as a
// test's own client of the broker needs one.
func (b *Broker) ClientCert(t testing.TB, commonName string) *pki.KeyPair {
	t.Helper()
	cert, err := pki.NewClientCert(b.CA, time.Now(), commonName)
	if err != nil {
		t.Fatalf("make a client certificate for %s: %v", commonName, err)
	}
	return cert
}

// ClientTLS is the TLS configuration of a client of the broker that shows
// cert and trusts the CA alone.
func (b *Broker) ClientTLS(cert *pki.KeyPair) *tls.Config {
	roots := x509.NewCertPool()
	roots.AddCert(b.CA.Cert)
	return &tls.Config{
		RootCAs:      roots,
		ServerName:   "127.0.0.1",
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Cert.Raw}, PrivateKey: cert.Key}},
	}
}

// ConnectMQTT connects an MQTT 5 client to the broker at addr, host:port,
// over TLS as tlsConfig says: the certificate the client shows, the CAs it
// trusts and the name it knows the broker by. The client sends connect and
// has the handlers of config, whose connection and packet timeout are set
// here; the dial, the CONNECT and every later packet get timeout each. It
// returns the client once the broker has admitted it, and the caller
// disconnects it; otherwise it returns the CONNACK, if the broker sent one,
// and the error.
func ConnectMQTT(addr string, tlsConfig *tls.Config, timeout time.Duration, connect *paho.Connect, config paho.ClientConfig) (*paho.Client, *paho.Connack, error) {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: timeout}, "tcp", addr, tlsConfig)
	if err != nil {
		return nil, nil, err
	}
	// A packet is several writes, and the client's keep-alive writes beside
	// the test's calls: without the lock of this wrapper a PINGREQ lands in
	// the middle of another packet.
	config.Conn = packets.NewThreadSafeConn(conn)
	config.PacketTimeout = timeout
	client := paho.NewClient(config)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ack, err := client.Connect(ctx, connect)
	if err != nil {
		conn.Close()
		return nil, ack, err
	}
	return client, ack, nil
}

// ConnackReason connects to the broker at addr as ConnectMQTT does, with
// clientID and nothing kept of an earlier session, and disconnects again. It
// returns the reason code of the CONNACK, 0 when the broker admitted the
// client, or the error when there was no CONNACK.
func ConnackReason(addr string, tlsConfig *tls.Config, timeout time.Duration, clientID string) (byte, error) {
	client, ack, err := ConnectMQTT(addr, tlsConfig, timeout,
		&paho.Connect{ClientID: clientID, KeepAlive: 30, CleanStart: true}, paho.ClientConfig{})
	if ack == nil {
		return 0, err
	}
	if err == nil {
		_ = client.Disconnect(&paho.Disconnect{})
	}
	return ack.ReasonCode, nil
}

// connectPatience is how long Connect waits for the broker to admit a client:
// a device is admitted once the fleet service has published a list with it.
const connectPatience = 10 * time.Second

// Client is a test's own client of the broker, connected with a certificate
// for CommonName. It keeps every publication the broker sends it, for Next.
type Client struct {
	CommonName string
	client     *paho.Client
	received   chan *paho.Publish
}

// receivedBacklog is how many publications a Client keeps that the test has
// not taken with Next; more than any test leaves waiting.
const receivedBacklog = 1024

// Connect connects a client that shows a certificate for commonName, a
// device's DID or the fleet service's name, to the running broker, and waits
// until the broker admits it: a device that was just approved is refused
// until the fleet service has told the broker of it. The client is
// disconnected when the test ends.
func (b *Broker) Connect(t testing.TB, commonName string) *Client {
	t.Helper()
	return b.ConnectWith(t, b.ClientCert(t, commonName))
}

// ConnectWith is Connect for a client that shows cert, which may be under
// another CA than the one the broker was made with: the new CA of a
// replacement.
func (b *Broker) ConnectWith(t testing.TB, cert *pki.KeyPair) *Client {
	t.Helper()
	commonName := cert.Cert.Subject.CommonName
	tlsConfig := b.ClientTLS(cert)
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatalf("make a client id: %v", err)
	}
	received := make(chan *paho.Publish, receivedBacklog)
	config := paho.ClientConfig{
		OnPublishReceived: []func(paho.PublishReceived) (bool, error){
			func(r paho.PublishReceived) (bool, error) {
				select {
				case received <- r.Packet:
				default:
					// A test that leaves this many waiting reads none of them.
				}
				return true, nil
			},
		},
	}
	deadline := time.Now().Add(connectPatience)
	for {
		client, _, err := ConnectMQTT(b.Addr, tlsConfig, connectPatience,
			&paho.Connect{ClientID: fmt.Sprintf("test-%x", suffix), KeepAlive: 30, CleanStart: true}, config)
		if err == nil {
			t.Cleanup(func() { _ = client.Disconnect(&paho.Disconnect{}) })
			return &Client{CommonName: commonName, client: client, received: received}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the broker did not admit %s within %s: %v", commonName, connectPatience, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Publish publishes p and fails the test unless the broker takes it.
func (c *Client) Publish(t testing.TB, p *paho.Publish) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), connectPatience)
	defer cancel()
	if _, err := c.client.Publish(ctx, p); err != nil {
		t.Fatalf("%s publishes on %s: %v", c.CommonName, p.Topic, err)
	}
}

// Subscribe subscribes the client to filter with QoS 1, and fails the test
// unless the broker grants it: a device may subscribe to fleet/<its DID>
// alone, the fleet service's name to anything.
func (c *Client) Subscribe(t testing.TB, filter string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), connectPatience)
	defer cancel()
	if _, err := c.client.Subscribe(ctx, &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: filter, QoS: 1}}}); err != nil {
		t.Fatalf("%s subscribes to %s: %v", c.CommonName, filter, err)
	}
}

// Next returns the next publication the broker sent the client, in the order
// they arrived, and fails the test when there is none within limit.
func (c *Client) Next(t testing.TB, limit time.Duration) *paho.Publish {
	t.Helper()
	p := c.Within(limit)
	if p == nil {
		t.Fatalf("the broker sent %s nothing within %s", c.CommonName, limit)
	}
	return p
}

// Within returns the next publication the broker sent the client, or nil
// when there is none within limit: what a test asks that expects none.
func (c *Client) Within(limit time.Duration) *paho.Publish {
	select {
	case p := <-c.received:
		return p
	case <-time.After(limit):
		return nil
	}
}

// UserProperty returns the user property key of the publication p, and ""
// when it has none.
func UserProperty(p *paho.Publish, key string) string {
	if p.Properties == nil {
		return ""
	}
	return p.Properties.User.Get(key)
}

// DesiredStateRequest is the publication the app agent of the device did asks
// for its desired state with, and the id it carries, which the response
// names as its correlation data: what up-transport-mqtt5 writes for a request
// from //<did>/2/1/0 to the method //fleet/1/1/1 that lives 5 s, under a new
// message id. Like InventoryPublication it is written out here.
func DesiredStateRequest(did string) (*paho.Publish, uuid.UUID) {
	return request(did, "//fleet/1/1/1", nil)
}

// FeatureRequest is the publication the app agent of the device did asks the
// fleet service for the feature with, and the id it carries: a request as
// DesiredStateRequest writes one, to the method //fleet/1/1/2, with the JSON
// payload {"feature": <feature>}.
func FeatureRequest(did, feature string) (*paho.Publish, uuid.UUID) {
	payload, err := json.Marshal(map[string]string{"feature": feature})
	if err != nil {
		panic(fmt.Sprintf("encode a feature request: %v", err))
	}
	return request(did, "//fleet/1/1/2", payload)
}

// RenewalRequest is the publication the app agent of the device did asks the
// fleet service for a new certificate with, and the id it carries: a request
// as DesiredStateRequest writes one, to the method //fleet/1/1/3, that lives
// 60 s, with the JSON payload {"csr": <csr>}, where csr is a PEM certificate
// signing request such as SigningRequest makes.
func RenewalRequest(did, csr string) (*paho.Publish, uuid.UUID) {
	payload, err := json.Marshal(map[string]string{"csr": csr})
	if err != nil {
		panic(fmt.Sprintf("encode a renewal request: %v", err))
	}
	return requestFor(did, "//fleet/1/1/3", payload, 60)
}

// SigningRequest makes a new ECDSA P-256 key and a PEM certificate signing
// request for it with commonName as its common name, as a device makes one
// for its DID when it enrolls and when it renews its certificate.
func SigningRequest(t testing.TB, commonName string) (string, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate a device key: %v", err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: commonName}}, key)
	if err != nil {
		t.Fatalf("create a signing request for %s: %v", commonName, err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})), key
}

// request is the publication of a request of the device did to the method
// sink of the fleet service that lives 5 s, under a new message id, which it
// returns too. A payload that is not nil is JSON.
func request(did, sink string, payload []byte) (*paho.Publish, uuid.UUID) {
	return requestFor(did, sink, payload, 5)
}

// requestFor is request with the time the request lives, in seconds.
func requestFor(did, sink string, payload []byte, seconds uint32) (*paho.Publish, uuid.UUID) {
	id, err := uuid.NewV7()
	if err != nil {
		panic(fmt.Sprintf("make a message id: %v", err))
	}
	expiry := seconds
	props := &paho.PublishProperties{
		MessageExpiry: &expiry,
		User: paho.UserProperties{
			{Key: "uP", Value: "1"},
			{Key: "1", Value: id.String()},
			{Key: "2", Value: "up-req.v1"},
			{Key: "3", Value: "//" + did + "/2/1/0"},
			{Key: "4", Value: sink},
			{Key: "5", Value: "CS4"},
		},
	}
	if payload != nil {
		props.ContentType = "3"
	}
	return &paho.Publish{QoS: 1, Topic: did + "/fleet", Properties: props, Payload: payload}, id
}

// IsNudge reports whether the publication p is a nudge for the device did: a
// request of the fleet service to the device's method 1, on fleet/<did>.
func IsNudge(p *paho.Publish, did string) bool {
	return p.Topic == "fleet/"+did && UserProperty(p, "2") == "up-req.v1" && UserProperty(p, "4") == "//"+did+"/2/1/1"
}

// NudgeResponse is the publication the app agent of a device acknowledges the
// nudge with: what up-transport-mqtt5 writes for the response to that
// request, from the method the nudge was for to where it came from, under a
// new message id, with the nudge's id as its correlation data and the
// nudge's priority and time-to-live. Like InventoryPublication it is written
// out here.
func NudgeResponse(nudge *paho.Publish) *paho.Publish {
	id, err := uuid.NewV7()
	if err != nil {
		panic(fmt.Sprintf("make a message id: %v", err))
	}
	request, err := uuid.Parse(UserProperty(nudge, "1"))
	if err != nil {
		panic(fmt.Sprintf("the nudge's id %q: %v", UserProperty(nudge, "1"), err))
	}
	did := strings.TrimPrefix(nudge.Topic, "fleet/")
	props := &paho.PublishProperties{
		CorrelationData: request[:],
		User: paho.UserProperties{
			{Key: "uP", Value: "1"},
			{Key: "1", Value: id.String()},
			{Key: "2", Value: "up-res.v1"},
			{Key: "3", Value: UserProperty(nudge, "4")},
			{Key: "4", Value: UserProperty(nudge, "3")},
			{Key: "5", Value: "CS4"},
		},
	}
	if nudge.Properties != nil && nudge.Properties.MessageExpiry != nil {
		expiry := *nudge.Properties.MessageExpiry
		props.MessageExpiry = &expiry
	}
	return &paho.Publish{QoS: 1, Topic: did + "/fleet", Properties: props}
}

// AnswerNudges subscribes the client, a device's, to what the fleet service
// sends the device, and has it acknowledge every nudge from now to the end
// of the test, each after delay, as the device's app agent does at once. It
// returns how many nudges the client has been sent so far. The client's
// publications are taken by it: a test that calls it does not call Next or
// Within.
func (c *Client) AnswerNudges(t testing.TB, delay time.Duration) (nudged func() int) {
	t.Helper()
	c.Subscribe(t, "fleet/"+c.CommonName)
	var count atomic.Int64
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case <-done:
				return
			case p := <-c.received:
				if !IsNudge(p, c.CommonName) {
					continue
				}
				count.Add(1)
				go func() {
					select {
					case <-done:
						return
					case <-time.After(delay):
					}
					ctx, cancel := context.WithTimeout(context.Background(), connectPatience)
					defer cancel()
					if _, err := c.client.Publish(ctx, NudgeResponse(p)); err != nil {
						select {
						case <-done:
						default:
							t.Errorf("%s acknowledges a nudge: %v", c.CommonName, err)
						}
					}
				}()
			}
		}
	}()
	return func() int { return int(count.Load()) }
}

// InventoryPublication is the publication the app agent of the device did
// sends payload as its inventory with: what up-transport-mqtt5 writes for a
// notification from //<did>/2/1/8001 to //fleet/1/1/0 with a JSON payload,
// under a new message id. It is written out here, not made by the fleet
// service's own mapping, so that a test of the fleet service holds it to the
// device's side.
func InventoryPublication(did string, payload []byte) *paho.Publish {
	id, err := uuid.NewV7()
	if err != nil {
		panic(fmt.Sprintf("make a message id: %v", err))
	}
	return &paho.Publish{
		QoS: 1, Topic: did + "/fleet", Payload: payload,
		Properties: &paho.PublishProperties{
			ContentType: "3",
			User: paho.UserProperties{
				{Key: "uP", Value: "1"},
				{Key: "1", Value: id.String()},
				{Key: "2", Value: "up-not.v1"},
				{Key: "3", Value: "//" + did + "/2/1/8001"},
				{Key: "4", Value: "//fleet/1/1/0"},
			},
		},
	}
}

// Log collects a log of one JSON object per line: the broker's, or the fleet
// service's.
type Log struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// String is everything logged so far.
func (l *Log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// Lines returns the complete lines logged so far that are JSON objects, in
// order.
func (l *Log) Lines() []map[string]any {
	text := l.String()
	var lines []map[string]any
	for {
		raw, rest, complete := strings.Cut(text, "\n")
		if !complete {
			return lines
		}
		text = rest
		var line map[string]any
		if json.Unmarshal([]byte(raw), &line) == nil && line != nil {
			lines = append(lines, line)
		}
	}
}

// With returns the logged lines that hold every field of want, in order.
func (l *Log) With(want map[string]any) []map[string]any {
	var found []map[string]any
	for _, line := range l.Lines() {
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

// Wait returns the first logged line that holds every field of want, and
// fails the test when there is none within limit.
func (l *Log) Wait(t testing.TB, limit time.Duration, want map[string]any) map[string]any {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		if found := l.With(want); len(found) > 0 {
			return found[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("no log line with %s within %s; the log:\n%s", fmt.Sprint(want), limit, l)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// followed are the logs FollowLog feeds, each with the broker whose lines it
// takes.
var followed struct {
	hook sync.Once
	mu   sync.Mutex
	logs map[*Log]string
}

// logFollower is the hook that hands every line of the process's log to the
// logs that follow its broker.
type logFollower struct{}

func (logFollower) Levels() []logrus.Level { return logrus.AllLevels }

func (logFollower) Fire(entry *logrus.Entry) error {
	about, _ := entry.Data["broker"].(string)
	followed.mu.Lock()
	defer followed.mu.Unlock()
	var line []byte
	for log, broker := range followed.logs {
		if broker != about {
			continue
		}
		if line == nil {
			var err error
			if line, err = (&logrus.JSONFormatter{}).Format(entry); err != nil {
				return nil
			}
		}
		_, _ = log.Write(line)
	}
	return nil
}

// FollowLog collects what a fleet service logs about its connection to the
// broker, from now to the end of the test: every line whose "broker" is the
// broker's URL, such as broker-connected and message-dropped, at the level
// the process logs at. Unlike CaptureLog it leaves the process's log where it
// goes, even when that is nowhere, and takes no line of another test's
// broker: tests that run in parallel each follow their own.
func (b *Broker) FollowLog(t testing.TB) *Log {
	t.Helper()
	followed.hook.Do(func() {
		followed.logs = map[*Log]string{}
		logrus.AddHook(logFollower{})
	})
	log := &Log{}
	followed.mu.Lock()
	followed.logs[log] = b.URL
	followed.mu.Unlock()
	t.Cleanup(func() {
		followed.mu.Lock()
		delete(followed.logs, log)
		followed.mu.Unlock()
	})
	return log
}

// CaptureLog collects what the fleet service logs from now to the end of the
// test, at the level info, in place of where the log went before. The fleet
// service logs an event such as broker-connected as a line whose "event" is
// its name.
func CaptureLog(t testing.TB) *Log {
	t.Helper()
	log := &Log{}
	out, level := logrus.StandardLogger().Out, logrus.GetLevel()
	logrus.SetOutput(log)
	logrus.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() {
		logrus.SetOutput(out)
		logrus.SetLevel(level)
	})
	return log
}
