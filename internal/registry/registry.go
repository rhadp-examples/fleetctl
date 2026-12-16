// Package registry is the registry front: the one registry devices pull
// every image through.
//
// It has two endpoints. On the credential endpoint, over TLS, an enrolled
// device shows its device certificate and is given a pull credential. On the
// registry endpoint, plain HTTP behind a router that ends TLS, a device asks
// for manifests and blobs with that credential, and is served those its
// desired state names and no others, fetched from the registry the image's
// reference names with the credentials the front alone holds.
//
// The front opens no database. Who is enrolled and what each device may pull
// is what the fleet service publishes retained at the broker
// (broker.ListTopic, broker.ImagesTopicPrefix), which the front reads with a
// client certificate of its own, common name broker.FleetRegistry. Any
// number of fronts run side by side: a credential is signed with a key every
// one of them is given, and nothing else is shared.
package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rhadp/fleetctl/internal/pki"
)

const (
	// DefaultRegistryAddr and DefaultCredentialAddr are where the two
	// endpoints listen unless the Options say otherwise.
	DefaultRegistryAddr   = ":8884"
	DefaultCredentialAddr = ":8885"
	// MinSigningKey is the fewest bytes a signing key holds.
	MinSigningKey = 32
	// DefaultMaxRequests is how many requests under /v2/ are in progress in
	// one front at most.
	DefaultMaxRequests = 1000
	// DefaultUpstreamIdleTimeout is how long an upstream may send nothing
	// of a blob before the front ends the transfer.
	DefaultUpstreamIdleTimeout = 30 * time.Second
	// retryAfter is the Retry-After of every answer that says the front is
	// not ready or busy, in seconds.
	retryAfter = "10"
)

// Options are what a front is started with.
type Options struct {
	// RegistryAddr is the address of the registry endpoint, [host]:port,
	// plain HTTP; DefaultRegistryAddr when empty. CredentialAddr is that of
	// the credential endpoint, TLS; DefaultCredentialAddr when empty. Port 0
	// is a free port, which RegistryAddr and CredentialAddr tell.
	RegistryAddr   string
	CredentialAddr string
	// CertFile and KeyFile hold the credential endpoint's server certificate
	// and its key, PEM, and CAFile the CA certificates a device's
	// certificate and the broker's may be under. They must be usable when
	// the front is started and are read anew for each connection.
	CertFile string
	KeyFile  string
	CAFile   string
	// SigningKeyFile holds the key pull credentials are signed with: its
	// bytes, MinSigningKey or more. Every front of a fleet is given the same.
	// It is read once.
	SigningKeyFile string
	// UpstreamCredentialsFile holds the credentials of the upstream
	// registries as the JSON object {"registries": {"<host>": {"username":
	// "…", "password": "…"}}}. It is read once.
	UpstreamCredentialsFile string
	// UpstreamCAFile holds CA certificates an upstream registry's
	// certificate may be under beside the system's, PEM; none when empty.
	UpstreamCAFile string
	// BrokerURL is the broker, tls://host:port, and BrokerClientCertFile and
	// BrokerClientKeyFile hold the certificate the front shows it, whose
	// common name is broker.FleetRegistry, and its key; they are read for
	// each attempt to connect. Without a URL the front connects to no
	// broker and knows what Deliver is given alone, which only tests want.
	BrokerURL            string
	BrokerClientCertFile string
	BrokerClientKeyFile  string
	// Version is what the line started names.
	Version string
	// Log receives the front's log, one JSON object per line; nothing is
	// logged when nil.
	Log io.Writer

	// What follows is for tests: the time, the longest wait between two
	// attempts to connect to the broker, how long the front waits for an
	// upstream's response header (DefaultUpstreamHeaderTimeout when 0), and
	// the address to connect to in place of an upstream host's, by host
	// name, so that a test registry can stand under a name of its own; the
	// certificate is still verified for the upstream host's name.
	Now                   func() time.Time
	BrokerRetryCap        time.Duration
	UpstreamHeaderTimeout time.Duration
	UpstreamDial          map[string]string
	// Still for tests: how long an upstream may send nothing of a blob
	// (DefaultUpstreamIdleTimeout when 0), and how many requests under /v2/
	// are in progress at most (DefaultMaxRequests when 0).
	UpstreamIdleTimeout time.Duration
	MaxRequests         int
}

// FileError says which setting of the Options a front cannot be started
// with.
type FileError struct {
	// Field is the Options field: one that names a file, or "BrokerURL".
	Field string
	Path  string
	Err   error
}

func (e *FileError) Error() string { return e.Err.Error() }

func (e *FileError) Unwrap() error { return e.Err }

// upstreamCredential is what the front shows one upstream registry.
type upstreamCredential struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Front is a running front.
type Front struct {
	opts Options
	log  *logger
	now  func() time.Time
	data *data

	signingKey  []byte
	credentials map[string]upstreamCredential
	// upstreamCAs are the CA certificates of the upstream CA file.
	upstreamCAs []*x509.Certificate

	// upstream fetches from the upstream registries, and manifests keeps
	// the manifests it verified.
	upstream  *upstream
	manifests *manifestCache

	// inProgress counts the requests under /v2/ in progress, of which there
	// are maxRequests at most; requests holds how to end each of them, and
	// idle is how long an upstream may send nothing of a blob.
	inProgress  atomic.Int64
	maxRequests int64
	requests    *tracked
	idle        time.Duration

	registry   net.Listener
	credential net.Listener
	servers    []*http.Server
	broker     *brokerClient

	closeOnce sync.Once
	closeErr  error
}

// readUpstreamCredentials reads the upstream credential file.
func readUpstreamCredentials(file string) (map[string]upstreamCredential, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var read struct {
		Registries *map[string]upstreamCredential `json:"registries"`
	}
	if err := json.Unmarshal(raw, &read); err != nil {
		return nil, fmt.Errorf("it is not JSON: %w", err)
	}
	if read.Registries == nil {
		return nil, errors.New(`it holds no object "registries"`)
	}
	for host, credential := range *read.Registries {
		if host == "" || credential.Username == "" || credential.Password == "" {
			return nil, fmt.Errorf("the registry %q needs a username and a password", host)
		}
	}
	return *read.Registries, nil
}

// Start starts a front that serves until Close. A setting of opts that
// cannot be used is a *FileError, and nothing listens then.
func Start(opts Options) (*Front, error) {
	f := &Front{opts: opts, log: &logger{w: opts.Log}, now: opts.Now, data: &data{}, requests: &tracked{},
		maxRequests: int64(opts.MaxRequests), idle: opts.UpstreamIdleTimeout}
	if f.now == nil {
		f.now = time.Now
	}
	if f.maxRequests <= 0 {
		f.maxRequests = DefaultMaxRequests
	}
	if f.idle <= 0 {
		f.idle = DefaultUpstreamIdleTimeout
	}
	cert, err := loadServerCert(opts.CertFile, opts.KeyFile)
	if err != nil {
		return nil, err
	}
	// The file is read for each connection; reading it here as well makes a
	// front that could admit nobody fail when it is started.
	if _, err := pki.ReadCAs(opts.CAFile); err != nil {
		return nil, &FileError{Field: "CAFile", Path: opts.CAFile, Err: err}
	}
	if f.signingKey, err = os.ReadFile(opts.SigningKeyFile); err != nil {
		return nil, &FileError{Field: "SigningKeyFile", Path: opts.SigningKeyFile, Err: err}
	}
	if len(f.signingKey) < MinSigningKey {
		return nil, &FileError{Field: "SigningKeyFile", Path: opts.SigningKeyFile,
			Err: fmt.Errorf("the signing key holds %d bytes, fewer than %d", len(f.signingKey), MinSigningKey)}
	}
	if f.credentials, err = readUpstreamCredentials(opts.UpstreamCredentialsFile); err != nil {
		return nil, &FileError{Field: "UpstreamCredentialsFile", Path: opts.UpstreamCredentialsFile, Err: err}
	}
	if opts.UpstreamCAFile != "" {
		if f.upstreamCAs, err = pki.ReadCertificates(opts.UpstreamCAFile); err != nil {
			return nil, &FileError{Field: "UpstreamCAFile", Path: opts.UpstreamCAFile, Err: err}
		}
	}
	f.upstream = newUpstream(opts, f.upstreamCAs, f.credentials, f.now)
	f.manifests = newManifestCache(maxManifests, maxManifestBytes)
	var brokerURL = opts.BrokerURL
	if brokerURL != "" {
		if _, err := parseBrokerURL(brokerURL); err != nil {
			return nil, &FileError{Field: "BrokerURL", Path: brokerURL, Err: err}
		}
		if _, err := pki.LoadTLSCertificate(opts.BrokerClientCertFile, opts.BrokerClientKeyFile); err != nil {
			field, path := "BrokerClientCertFile", opts.BrokerClientCertFile
			var file *pki.FileError
			if errors.As(err, &file) {
				if path = file.Path; file.Key {
					field = "BrokerClientKeyFile"
				}
				err = file.Err
			}
			return nil, &FileError{Field: field, Path: path, Err: err}
		}
	}

	registryAddr, credentialAddr := opts.RegistryAddr, opts.CredentialAddr
	if registryAddr == "" {
		registryAddr = DefaultRegistryAddr
	}
	if credentialAddr == "" {
		credentialAddr = DefaultCredentialAddr
	}
	if f.registry, err = net.Listen("tcp", registryAddr); err != nil {
		return nil, fmt.Errorf("listening on %s: %w", registryAddr, err)
	}
	listener, err := net.Listen("tcp", credentialAddr)
	if err != nil {
		_ = f.registry.Close()
		return nil, fmt.Errorf("listening on %s: %w", credentialAddr, err)
	}
	f.credential = tls.NewListener(listener, serverTLS(&serverCert{certFile: opts.CertFile, keyFile: opts.KeyFile, last: cert, log: f.log}))

	for _, s := range []struct {
		listener net.Listener
		handler  http.Handler
	}{
		{f.registry, http.HandlerFunc(f.serveRegistry)},
		{f.credential, http.HandlerFunc(f.serveCredential)},
	} {
		server := &http.Server{Handler: s.handler, ReadHeaderTimeout: 10 * time.Second, ErrorLog: nil}
		f.servers = append(f.servers, server)
		go func() {
			// Serve ends when the front is closed; an endpoint that ends
			// by itself is said.
			if err := server.Serve(s.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				f.log.write(entry{Level: levelError, Event: "not-serving", Error: err.Error()})
			}
		}()
	}
	if brokerURL != "" {
		u, _ := parseBrokerURL(brokerURL)
		if f.broker, err = f.connectBroker(u); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	f.log.write(entry{Level: levelInfo, Event: "started", Version: opts.Version, RegistryAddress: f.RegistryAddr(), CredentialAddress: f.CredentialAddr()})
	return f, nil
}

// RegistryAddr is the address the registry endpoint listens on, host:port.
func (f *Front) RegistryAddr() string { return f.registry.Addr().String() }

// CredentialAddr is the address the credential endpoint listens on,
// host:port.
func (f *Front) CredentialAddr() string { return f.credential.Addr().String() }

// Close stops both endpoints, ends every request in progress and closes the
// connection to the broker.
func (f *Front) Close() error {
	f.closeOnce.Do(func() {
		f.requests.cancelAll(errClosing)
		for _, server := range f.servers {
			if err := server.Close(); err != nil && f.closeErr == nil {
				f.closeErr = err
			}
		}
		if f.broker != nil {
			f.broker.stop()
		}
		f.upstream.close()
		f.log.write(entry{Level: levelInfo, Event: "stopped"})
	})
	return f.closeErr
}

// left is told the DIDs a list no longer names: what the front is doing
// for them ends, a blob transfer before its last byte.
func (f *Front) left(dids []string) {
	for _, did := range dids {
		f.requests.cancel(did, errLeft)
	}
}

// Why the front ends a request in progress.
var (
	errLeft    = errors.New("the device left the list of enrolled devices")
	errClosing = errors.New("the front is stopping")
	errStalled = errors.New("the upstream sent nothing in time")
)

// tracked holds, for each request under /v2/ in progress, how to end it,
// by the device it is of.
type tracked struct {
	mu     sync.Mutex
	next   uint64
	byDID  map[string]map[uint64]context.CancelCauseFunc
	closed bool
}

// add keeps cancel for a request of did until the function it returns is
// called. A request that comes while the front stops is ended at once.
func (t *tracked) add(did string, cancel context.CancelCauseFunc) (remove func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		cancel(errClosing)
		return func() {}
	}
	if t.byDID == nil {
		t.byDID = map[string]map[uint64]context.CancelCauseFunc{}
	}
	if t.byDID[did] == nil {
		t.byDID[did] = map[uint64]context.CancelCauseFunc{}
	}
	id := t.next
	t.next++
	t.byDID[did][id] = cancel
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		delete(t.byDID[did], id)
		if len(t.byDID[did]) == 0 {
			delete(t.byDID, did)
		}
	}
}

// cancel ends the requests of did with cause.
func (t *tracked) cancel(did string, cause error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, cancel := range t.byDID[did] {
		cancel(cause)
	}
}

// cancelAll ends every request with cause, and every later one.
func (t *tracked) cancelAll(cause error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	for _, requests := range t.byDID {
		for _, cancel := range requests {
			cancel(cause)
		}
	}
}

// loadServerCert reads the credential endpoint's certificate and its key.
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

// serverCert is the credential endpoint's certificate, read from its files
// for each connection: one that was issued anew is shown from the next
// connection on, without a restart.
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

// serverTLS is the credential endpoint's TLS configuration. A client is
// asked for its certificate and not refused for it here: the handler
// verifies it and answers a refusal with its reason, which a failed
// handshake could not tell.
func serverTLS(cert *serverCert) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert.last},
		MinVersion:   tls.VersionTLS12,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{
				Certificates: []tls.Certificate{cert.current()},
				MinVersion:   tls.VersionTLS12,
				// No ClientCAs: a client that is told the CAs sends no
				// certificate when it has none under them, and its refusal
				// would read no-certificate instead of untrusted.
				ClientAuth: tls.RequestClientCert,
				// A resumed session shows no certificate to verify.
				SessionTicketsDisabled: true,
				NextProtos:             []string{"http/1.1"},
			}, nil
		},
	}
}

// registryError is one error of an answer of the registry endpoint, in the
// form of the distribution specification.
type registryError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// The error codes of the registry endpoint: those of the distribution
// specification, and UNAVAILABLE for every 503 and UPSTREAM for every 502.
const (
	codeUnauthorized = "UNAUTHORIZED"
	codeUnavailable  = "UNAVAILABLE"
	codeUnsupported  = "UNSUPPORTED"
)

// writeError answers a request of the registry endpoint with status and one
// error.
func writeError(w http.ResponseWriter, status int, code, message string) {
	body, _ := json.Marshal(struct {
		Errors []registryError `json:"errors"`
	}{[]registryError{{code, message}}})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// serveRegistry answers the registry endpoint.
func (f *Front) serveRegistry(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/healthz":
		// Whether the list was read, which is when the front can tell who
		// is enrolled.
		if !f.data.ready() {
			http.Error(w, "the list of enrolled devices was not read yet", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	case r.URL.Path == "/v2" || strings.HasPrefix(r.URL.Path, "/v2/"):
		f.serveV2(w, r)
	default:
		http.NotFound(w, r)
	}
}

// itoa is n in decimal.
func itoa(n int) string { return strconv.Itoa(n) }
