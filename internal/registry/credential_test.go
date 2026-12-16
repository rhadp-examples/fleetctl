package registry_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/registry"
	"github.com/rhadp/fleetctl/internal/registry/registrytest"
)

// clock is a time the tests set.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Now()} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// startFrontAt starts a front whose time is that of a new clock.
func startFrontAt(t *testing.T, change func(*registry.Options)) (*testFront, *clock) {
	t.Helper()
	c := newClock()
	return startFront(t, func(o *registry.Options) {
		o.Now = c.Now
		if change != nil {
			change(o)
		}
	}), c
}

// newCA makes a CA that is three years old, so that a certificate under it
// can have expired since.
func newCA(t *testing.T) *pki.KeyPair {
	t.Helper()
	ca, err := pki.NewCA(time.Now().Add(-3 * 365 * 24 * time.Hour))
	if err != nil {
		t.Fatalf("make a CA: %v", err)
	}
	return ca
}

// certFor issues a client certificate for commonName under ca, valid from
// from.
func certFor(t *testing.T, ca *pki.KeyPair, from time.Time, commonName string) *pki.KeyPair {
	t.Helper()
	cert, err := pki.NewClientCert(ca, from, commonName)
	if err != nil {
		t.Fatalf("issue a certificate for %s: %v", commonName, err)
	}
	return cert
}

// credentialRequest sends method to path of the credential endpoint, with
// cert as the client certificate unless it is nil.
func (f *testFront) credentialRequest(t *testing.T, method, path string, cert *pki.KeyPair) response {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(f.ca.Cert)
	cfg := &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{{Certificate: [][]byte{cert.Cert.Raw}, PrivateKey: cert.Key}}
	}
	transport := &http.Transport{TLSClientConfig: cfg}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequest(method, "https://"+f.CredentialAddr()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: transport, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s at the credential endpoint: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(resp.Body)
	return response{resp.StatusCode, resp.Header, body, readErr}
}

// credential is a pull credential as the credential endpoint answers it.
type credential struct {
	Username  string `json:"username"`
	Password  string `json:"password"`
	ExpiresAt string `json:"expires_at"`
}

// issue has the front issue a pull credential for did, under the front's CA.
func (f *testFront) issue(t *testing.T, did string) credential {
	t.Helper()
	r := f.credentialRequest(t, http.MethodPost, "/credential", certFor(t, f.ca, time.Now(), did))
	if r.status != http.StatusOK {
		t.Fatalf("POST /credential for %s: status %d, body %s", did, r.status, r.body)
	}
	var c credential
	if err := json.Unmarshal(r.body, &c); err != nil {
		t.Fatalf("the credential %s is no JSON: %v", r.body, err)
	}
	return c
}

// basic is the header of a request with the user name and the password.
func basic(username, password string) http.Header {
	return http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))}}
}

// errorCode is the code of the first error of a registry answer.
func errorCode(t *testing.T, r response) string {
	t.Helper()
	var body struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(r.body, &body); err != nil || len(body.Errors) != 1 {
		t.Fatalf("the body %q is not one error in the registry's form (%v)", r.body, err)
	}
	return body.Errors[0].Code
}

// errorOf is the "error" of an answer of the credential endpoint.
func errorOf(t *testing.T, r response) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(r.body, &body); err != nil {
		t.Fatalf("the body %q is no JSON: %v", r.body, err)
	}
	return body.Error
}

// passwordOf is the password of did that expires at expiry under key.
func passwordOf(key []byte, did string, expiry time.Time) string {
	expiry8 := binary.BigEndian.AppendUint64(nil, uint64(expiry.Unix()))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(did))
	mac.Write([]byte{0})
	mac.Write(expiry8)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(expiry8))
}

func TestGivesAnEnrolledDeviceACredentialOfItsCertificateThatOpensTheRegistryEndpoint(t *testing.T) {
	f, c := startFrontAt(t, nil)
	f.Deliver("fleet/broker", list(t, "", deviceA))

	r := f.credentialRequest(t, http.MethodPost, "/credential", certFor(t, f.ca, time.Now(), deviceA))

	if r.status != http.StatusOK {
		t.Fatalf("POST /credential: status %d, body %s", r.status, r.body)
	}
	var got credential
	if err := json.Unmarshal(r.body, &got); err != nil {
		t.Fatalf("the body %s is no JSON: %v", r.body, err)
	}
	expiry := c.Now().Add(24 * time.Hour).Truncate(time.Second).UTC()
	if got.Username != deviceA {
		t.Errorf("username %q, want the DID %s", got.Username, deviceA)
	}
	if want := expiry.Format(time.RFC3339); got.ExpiresAt != want {
		t.Errorf("expires_at %q, want %q, 24 h from now in whole seconds", got.ExpiresAt, want)
	}
	if want := passwordOf(f.signingKey, deviceA, expiry); got.Password != want {
		t.Errorf("password %q, want %q", got.Password, want)
	}

	// The credential opens the registry endpoint whether or not the
	// device's images have arrived.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		ping := f.request(t, method, "/v2/", basic(got.Username, got.Password))
		if ping.status != http.StatusOK || ping.header.Get("Docker-Distribution-API-Version") != "registry/2.0" {
			t.Errorf("%s /v2/ with the credential: status %d and API version %q, want 200 and registry/2.0", method, ping.status, ping.header.Get("Docker-Distribution-API-Version"))
		}
		if method == http.MethodGet && string(ping.body) != "{}" {
			t.Errorf("GET /v2/ with the credential: body %q, want {}", ping.body)
		}
	}
	if lines := f.log.with(t, map[string]any{"event": "credential", "status": float64(200), "did": deviceA}); len(lines) != 1 {
		t.Errorf("the log holds %d lines credential with status 200 and the DID, want 1: %s", len(lines), f.log)
	}
	if strings.Contains(f.log.String(), got.Password) {
		t.Errorf("the log holds the password: %s", f.log)
	}
}

func TestRefusesACredentialForACertificateItCannotAdmit(t *testing.T) {
	now := time.Now()
	long := pki.ClientCertValidity + 24*time.Hour
	for _, tc := range []struct {
		name string
		// cert is the certificate the client shows, under own, the front's
		// CA, or other, another one.
		cert   func(t *testing.T, own, other *pki.KeyPair) *pki.KeyPair
		reason string
		// did says that the log line names the DID.
		did bool
	}{
		{"no certificate", func(*testing.T, *pki.KeyPair, *pki.KeyPair) *pki.KeyPair { return nil }, "no-certificate", false},
		{"a certificate of another CA", func(t *testing.T, _, other *pki.KeyPair) *pki.KeyPair { return certFor(t, other, now, deviceA) }, "untrusted", true},
		{"an expired certificate of another CA", func(t *testing.T, _, other *pki.KeyPair) *pki.KeyPair {
			return certFor(t, other, now.Add(-long), deviceA)
		}, "untrusted", true},
		{"an expired certificate", func(t *testing.T, own, _ *pki.KeyPair) *pki.KeyPair { return certFor(t, own, now.Add(-long), deviceA) }, "expired", true},
		{"a certificate that is not valid yet", func(t *testing.T, own, _ *pki.KeyPair) *pki.KeyPair {
			return certFor(t, own, now.Add(24*time.Hour), deviceA)
		}, "expired", true},
		{"a certificate whose DID is not listed", func(t *testing.T, own, _ *pki.KeyPair) *pki.KeyPair { return certFor(t, own, now, deviceB) }, "not-enrolled", true},
		{"the fleet service's certificate", func(t *testing.T, own, _ *pki.KeyPair) *pki.KeyPair {
			return certFor(t, own, now, "fleet-service")
		}, "not-enrolled", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := startFrontAt(t, nil)
			f.Deliver("fleet/broker", list(t, "", deviceA))

			r := f.credentialRequest(t, http.MethodPost, "/credential", tc.cert(t, f.ca, newCA(t)))

			if r.status != http.StatusUnauthorized || errorOf(t, r) != tc.reason {
				t.Errorf("status %d with the error %q, want 401 with %q; body %s", r.status, errorOf(t, r), tc.reason, r.body)
			}
			if bytes.Contains(r.body, []byte("password")) {
				t.Errorf("the refusal holds a password: %s", r.body)
			}
			lines := f.log.with(t, map[string]any{"event": "credential", "status": float64(401), "reason": tc.reason})
			if len(lines) != 1 {
				t.Fatalf("the log holds %d lines credential with status 401 and the reason %s, want 1: %s", len(lines), tc.reason, f.log)
			}
			if did, named := lines[0]["did"]; named != tc.did || (named && did != deviceA && did != deviceB) {
				t.Errorf("the log line names the DID %v (named %v), want named %v", did, named, tc.did)
			}
		})
	}

	t.Run("another method or path", func(t *testing.T) {
		f, _ := startFrontAt(t, nil)
		f.Deliver("fleet/broker", list(t, "", deviceA))
		cert := certFor(t, f.ca, now, deviceA)
		for _, tc := range []struct {
			method, path string
			status       int
		}{
			{http.MethodGet, "/credential", http.StatusMethodNotAllowed},
			{http.MethodPut, "/credential", http.StatusMethodNotAllowed},
			{http.MethodPost, "/", http.StatusNotFound},
			{http.MethodPost, "/credential/x", http.StatusNotFound},
			{http.MethodGet, "/v2/", http.StatusNotFound},
		} {
			r := f.credentialRequest(t, tc.method, tc.path, cert)
			if r.status != tc.status || errorOf(t, r) != "unsupported" {
				t.Errorf("%s %s: status %d with the error %q, want %d with unsupported", tc.method, tc.path, r.status, errorOf(t, r), tc.status)
			}
		}
	})
}

func TestAnswersThatItIsNotReadyBeforeItHasReadTheList(t *testing.T) {
	f, c := startFrontAt(t, nil)
	notReady := func(what string, r response) {
		t.Helper()
		if r.status != http.StatusServiceUnavailable || r.header.Get("Retry-After") != "10" {
			t.Errorf("%s before the list: status %d with Retry-After %q, want 503 with 10", what, r.status, r.header.Get("Retry-After"))
		}
	}

	issued := f.credentialRequest(t, http.MethodPost, "/credential", certFor(t, f.ca, time.Now(), deviceA))
	notReady("POST /credential", issued)
	if errorOf(t, issued) != "not-ready" {
		t.Errorf("POST /credential before the list: body %s, want the error not-ready", issued.body)
	}

	without := f.get(t, "/v2/")
	notReady("GET /v2/ without a credential", without)
	password := passwordOf(f.signingKey, deviceA, c.Now().Add(time.Hour))
	with := f.request(t, http.MethodGet, "/v2/", basic(deviceA, password))
	notReady("GET /v2/ with a credential", with)
	for _, r := range []response{without, with} {
		if code := errorCode(t, r); code != "UNAVAILABLE" {
			t.Errorf("GET /v2/ before the list: error code %q, want UNAVAILABLE", code)
		}
	}
	if lines := f.log.with(t, map[string]any{"event": "request", "status": float64(503), "reason": "not-ready"}); len(lines) != 2 {
		t.Errorf("the log holds %d lines request with status 503 and the reason not-ready, want 2: %s", len(lines), f.log)
	}
}

func TestAsksARegistryRequestWithoutACredentialForOne(t *testing.T) {
	f := startFront(t, nil)
	f.Deliver("fleet/broker", list(t, "", deviceA))

	r := f.get(t, "/v2/")

	if r.status != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", r.status)
	}
	if got := r.header.Get("WWW-Authenticate"); got != `Basic realm="fleetreg"` {
		t.Errorf("WWW-Authenticate %q, want Basic realm=\"fleetreg\"", got)
	}
	if code := errorCode(t, r); code != "UNAUTHORIZED" {
		t.Errorf("error code %q, want UNAUTHORIZED", code)
	}
}

func TestRefusesARegistryRequestWhoseCredentialDoesNotHold(t *testing.T) {
	type attempt struct {
		header http.Header
		// secret is what the log must not hold.
		secret string
	}
	changed := func(password string) string {
		raw, _ := base64.RawURLEncoding.DecodeString(password)
		raw[len(raw)-1] ^= 1
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	for _, tc := range []struct {
		name string
		// make issues what it needs at f and returns the request's header.
		make   func(t *testing.T, f *testFront, c *clock) attempt
		reason string
	}{
		{"the password of another DID", func(t *testing.T, f *testFront, _ *clock) attempt {
			other := f.issue(t, deviceB)
			return attempt{basic(deviceA, other.Password), other.Password}
		}, "bad-credential"},
		{"a password with one byte changed", func(t *testing.T, f *testFront, _ *clock) attempt {
			password := changed(f.issue(t, deviceA).Password)
			return attempt{basic(deviceA, password), password}
		}, "bad-credential"},
		{"a password with another expiry", func(t *testing.T, f *testFront, c *clock) attempt {
			issued := f.issue(t, deviceA)
			raw, _ := base64.RawURLEncoding.DecodeString(issued.Password)
			binary.BigEndian.PutUint64(raw, uint64(c.Now().Add(1000*time.Hour).Unix()))
			password := base64.RawURLEncoding.EncodeToString(raw)
			return attempt{basic(deviceA, password), password}
		}, "bad-credential"},
		{"the password x", func(*testing.T, *testFront, *clock) attempt { return attempt{basic(deviceA, "x"), ""} }, "bad-credential"},
		{"an empty password", func(*testing.T, *testFront, *clock) attempt { return attempt{basic(deviceA, ""), ""} }, "bad-credential"},
		{"a header without a colon", func(*testing.T, *testFront, *clock) attempt {
			return attempt{http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(deviceA))}}, ""}
		}, "bad-credential"},
		{"a Bearer header", func(t *testing.T, f *testFront, _ *clock) attempt {
			password := f.issue(t, deviceA).Password
			return attempt{http.Header{"Authorization": {"Bearer " + password}}, password}
		}, "bad-credential"},
		{"a credential that is 24 h and 1 s old", func(t *testing.T, f *testFront, c *clock) attempt {
			issued := f.issue(t, deviceA)
			c.advance(24*time.Hour + time.Second)
			return attempt{basic(deviceA, issued.Password), issued.Password}
		}, "expired"},
		{"a credential of a DID that left the list", func(t *testing.T, f *testFront, _ *clock) attempt {
			issued := f.issue(t, deviceB)
			f.Deliver("fleet/broker", list(t, "", deviceA))
			return attempt{basic(deviceB, issued.Password), issued.Password}
		}, "not-enrolled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := startFrontAt(t, nil)
			f.Deliver("fleet/broker", list(t, "", deviceA, deviceB))
			a := tc.make(t, f, c)

			r := f.request(t, http.MethodGet, "/v2/", a.header)

			if r.status != http.StatusUnauthorized || r.header.Get("WWW-Authenticate") != `Basic realm="fleetreg"` {
				t.Errorf("status %d with WWW-Authenticate %q, want 401 with the Basic challenge", r.status, r.header.Get("WWW-Authenticate"))
			}
			if code := errorCode(t, r); code != "UNAUTHORIZED" {
				t.Errorf("error code %q, want UNAUTHORIZED", code)
			}
			if lines := f.log.with(t, map[string]any{"event": "request", "kind": "ping", "status": float64(401), "reason": tc.reason}); len(lines) != 1 {
				t.Errorf("the log holds %d lines request with status 401 and the reason %s, want 1: %s", len(lines), tc.reason, f.log)
			}
			if a.secret != "" && strings.Contains(f.log.String(), a.secret) {
				t.Errorf("the log holds the password: %s", f.log)
			}
		})
	}

	t.Run("a credential that is 1 s short of 24 h old is accepted", func(t *testing.T) {
		f, c := startFrontAt(t, nil)
		f.Deliver("fleet/broker", list(t, "", deviceA))
		issued := f.issue(t, deviceA)
		c.advance(24*time.Hour - time.Second)
		if r := f.request(t, http.MethodGet, "/v2/", basic(deviceA, issued.Password)); r.status != http.StatusOK {
			t.Errorf("status %d, want 200", r.status)
		}
	})
}

func TestAcceptsACredentialInEveryFrontWithTheSameSigningKeyAndInNoOther(t *testing.T) {
	a := startFront(t, nil)
	a.Deliver("fleet/broker", list(t, "", deviceA))
	issued := a.issue(t, deviceA)

	// One that is started later, with the same key file.
	b := startFront(t, func(o *registry.Options) { o.SigningKeyFile = a.opts.SigningKeyFile })
	c := startFront(t, nil)
	for _, f := range []*testFront{b, c} {
		f.Deliver("fleet/broker", list(t, "", deviceA))
	}

	header := basic(issued.Username, issued.Password)
	atA, atB, atC := a.request(t, http.MethodGet, "/v2/", header), b.request(t, http.MethodGet, "/v2/", header), c.request(t, http.MethodGet, "/v2/", header)
	if atA.status != http.StatusOK || atB.status != atA.status || !bytes.Equal(atB.body, atA.body) {
		t.Errorf("the front with the same signing key answers %d %q, the one that issued the credential %d %q; want 200 from both", atB.status, atB.body, atA.status, atA.body)
	}
	if atC.status != http.StatusUnauthorized {
		t.Errorf("the front with another signing key answers %d, want 401", atC.status)
	}
	if lines := c.log.with(t, map[string]any{"event": "request", "reason": "bad-credential"}); len(lines) != 1 {
		t.Errorf("the front with another signing key logged %d refusals for a bad credential, want 1: %s", len(lines), c.log)
	}
}

func TestAdmitsADeviceCertificateUnderACAOfTheListBesideTheCAsOfItsFile(t *testing.T) {
	f, _ := startFrontAt(t, nil)
	second := newCA(t)
	cert := certFor(t, second, time.Now(), deviceA)
	post := func() response {
		t.Helper()
		return f.credentialRequest(t, http.MethodPost, "/credential", cert)
	}

	f.Deliver("fleet/broker", list(t, string(second.CertPEM()), deviceA))
	if r := post(); r.status != http.StatusOK {
		t.Errorf("a certificate under a CA the list names: status %d, body %s; want 200", r.status, r.body)
	}
	// The file's CA counts beside the list's.
	if r := f.credentialRequest(t, http.MethodPost, "/credential", certFor(t, f.ca, time.Now(), deviceA)); r.status != http.StatusOK {
		t.Errorf("a certificate under the CA of the file, with a list that names another: status %d, want 200", r.status)
	}

	f.Deliver("fleet/broker", list(t, "", deviceA))
	if r := post(); r.status != http.StatusUnauthorized || errorOf(t, r) != "untrusted" {
		t.Errorf("after a list without that CA: status %d with the error %q, want 401 with untrusted", r.status, errorOf(t, r))
	}
	if r := f.credentialRequest(t, http.MethodPost, "/credential", certFor(t, f.ca, time.Now(), deviceA)); r.status != http.StatusOK {
		t.Errorf("a certificate under the CA of the file, after a list without CAs: status %d, want 200", r.status)
	}
}

func TestRefusesADeviceThatLeftTheListAndCutsItsTransfers(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	own := addApp(up, "acme/app", "own")
	// A layer the upstream sends over two seconds.
	content := bytes.Repeat([]byte("slow"), 10_000)
	layer := up.AddBlob("acme/app", content)
	up.Respond("acme/app", layer, registrytest.Slowly(content, len(content)/40, 50*time.Millisecond))
	image := up.Host + "/acme/app@" + up.AddManifest("acme/app", registrytest.ManifestType, registrytest.Manifest(own.config, layer))
	f := frontOf(t, up)
	f.tell(t, map[string][]string{deviceA: {image}, deviceB: {image}})

	downloads := map[string]chan response{deviceA: make(chan response, 1), deviceB: make(chan response, 1)}
	for did, done := range downloads {
		go func() { done <- f.blob(t, did, up.Host+"/acme/app", layer, nil) }()
	}
	waitUntil(t, "both downloads reach the upstream", func() bool { return len(up.BlobRequests()) == 2 })
	time.Sleep(200 * time.Millisecond)

	left := time.Now()
	f.Deliver("fleet/broker", list(t, "", deviceB))

	select {
	case r := <-downloads[deviceA]:
		if r.status != http.StatusOK || r.readErr == nil || len(r.body) >= len(content) {
			t.Errorf("the download of the device that left the list ended with %d of %d bytes and %v, want fewer bytes and an error", len(r.body), len(content), r.readErr)
		}
		if took := time.Since(left); took > time.Second {
			t.Errorf("the download was cut %s after the list, want at once", took)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the download of the device that left the list is still running after 10 s")
	}
	r := f.request(t, http.MethodGet, "/v2/", f.as(deviceA))
	f.expectRefused(t, r, http.StatusUnauthorized, "UNAUTHORIZED", "not-enrolled")
	if lines := f.log.with(t, map[string]any{"event": "request", "kind": "blob", "did": deviceA, "reason": "not-enrolled"}); len(lines) != 1 {
		t.Errorf("the log holds %d lines of a blob request of the device with the reason not-enrolled, want 1: %s", len(lines), f.log)
	}

	// The device that is still listed is not disturbed.
	expectBlob(t, "the download of the device that is still listed", <-downloads[deviceB], layer)
}
