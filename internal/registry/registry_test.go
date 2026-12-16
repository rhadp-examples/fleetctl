package registry_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/registry"
	"github.com/rhadp/fleetctl/internal/registry/registrytest"
)

// The DIDs of the tests' devices, each in a shard of its own.
const (
	deviceA = "abc00000000000000000000000000001"
	deviceB = "abd00000000000000000000000000002"
)

// patience is how long the tests wait for what happens in the background.
const patience = 5 * time.Second

// logLines is the front's log.
type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// lines returns the lines of the log, each one JSON object.
func (l *logLines) lines(t *testing.T) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(l.String()), "\n") {
		if line == "" {
			continue
		}
		var object map[string]any
		if err := json.Unmarshal([]byte(line), &object); err != nil {
			t.Fatalf("the log line %q is not one JSON object: %v", line, err)
		}
		lines = append(lines, object)
	}
	return lines
}

// with returns the lines that hold every field of want.
func (l *logLines) with(t *testing.T, want map[string]any) []map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range l.lines(t) {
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

// testFront is a front of a test, with what it was started with.
type testFront struct {
	*registry.Front
	opts registry.Options
	log  *logLines
	// ca is the CA of the front's CA file.
	ca *pki.KeyPair
	// signingKey is the content of its signing key file.
	signingKey []byte
}

// write writes content to a new file name of the test's directory dir.
func write(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// frontOptions are the options of a front under a new CA that listens on
// free ports of 127.0.0.1, connects to no broker and knows no upstream
// credential.
func frontOptions(t *testing.T) (registry.Options, *pki.KeyPair, []byte, *logLines) {
	t.Helper()
	now := time.Now()
	ca := newCA(t)
	server, err := pki.NewServerCert(ca, now, nil, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make the credential endpoint's certificate: %v", err)
	}
	dir := t.TempDir()
	opts := registry.Options{
		RegistryAddr: "127.0.0.1:0", CredentialAddr: "127.0.0.1:0",
		CertFile: filepath.Join(dir, "tls.crt"), KeyFile: filepath.Join(dir, "tls.key"),
		CAFile: filepath.Join(dir, "ca.crt"),
	}
	if err := server.Write(opts.CertFile, opts.KeyFile); err != nil {
		t.Fatalf("write the certificate: %v", err)
	}
	if err := ca.Write(opts.CAFile, filepath.Join(dir, "ca.key")); err != nil {
		t.Fatalf("write the CA: %v", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	opts.SigningKeyFile = write(t, dir, "signing.key", key)
	opts.UpstreamCredentialsFile = write(t, dir, "credentials.json", []byte(`{"registries":{}}`))
	log := &logLines{}
	opts.Log = log
	return opts, ca, key, log
}

// startFront starts a front with frontOptions as change left them, until the
// test ends.
func startFront(t *testing.T, change func(*registry.Options)) *testFront {
	t.Helper()
	opts, ca, key, log := frontOptions(t)
	if change != nil {
		change(&opts)
	}
	f, err := registry.Start(opts)
	if err != nil {
		t.Fatalf("start the front: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return &testFront{Front: f, opts: opts, log: log, ca: ca, signingKey: key}
}

// list is a payload of the list topic that names dids and the CA
// certificates of cas, PEM.
func list(t *testing.T, cas string, dids ...string) []byte {
	t.Helper()
	if dids == nil {
		dids = []string{}
	}
	payload, err := json.Marshal(map[string]any{"devices": dids, "cas": cas})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// shard is a payload of a shard that names the devices with their images.
func shard(t *testing.T, devices map[string][]string) []byte {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"devices": devices})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// response is an answer of the front.
type response struct {
	status int
	header http.Header
	body   []byte
	// readErr is why the body ended, nil when it was read to its end.
	readErr error
}

// request sends method to path of the registry endpoint with header.
func (f *testFront) request(t *testing.T, method, path string, header http.Header) response {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+f.RegistryAddr()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(resp.Body)
	return response{resp.StatusCode, resp.Header, body, readErr}
}

func (f *testFront) get(t *testing.T, path string) response {
	t.Helper()
	return f.request(t, http.MethodGet, path, nil)
}

func TestSaysOnHealthzWhetherItHasReadTheListOfEnrolledDevices(t *testing.T) {
	f := startFront(t, nil)
	if r := f.get(t, "/healthz"); r.status != http.StatusServiceUnavailable {
		t.Errorf("/healthz before the list: status %d, want 503", r.status)
	}
	f.Deliver("fleet/broker", list(t, "", deviceA))
	if r := f.get(t, "/healthz"); r.status != http.StatusOK {
		t.Errorf("/healthz after the list: status %d, want 200", r.status)
	}
}

func TestRefusesWhatIsNoPullWithoutAskingTheUpstream(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	own := addApp(up, "acme/app", "own")
	f := frontOf(t, up)
	f.tell(t, map[string][]string{deviceA: {own.image()}})
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v2/" + own.repo + "/blobs/uploads/"},
		{http.MethodPut, "/v2/" + own.repo + "/manifests/" + own.digest},
		{http.MethodPatch, "/v2/" + own.repo + "/blobs/" + own.layer1},
		{http.MethodDelete, "/v2/" + own.repo + "/blobs/" + own.layer1},
		{http.MethodDelete, "/v2/" + own.repo + "/manifests/" + own.digest},
		{http.MethodGet, "/v2/" + own.repo + "/tags/list"},
		{http.MethodGet, "/v2/_catalog"},
		{http.MethodGet, "/v2/" + own.repo + "/referrers/" + own.digest},
		{http.MethodPost, "/v2/"},
	} {
		r := f.request(t, tc.method, tc.path, f.as(deviceA))
		if r.status != http.StatusMethodNotAllowed || errorCode(t, r) != "UNSUPPORTED" {
			t.Errorf("%s %s: status %d with the code %q, want 405 with UNSUPPORTED", tc.method, tc.path, r.status, errorCode(t, r))
		}
		line := f.lastRequest(t)
		if line["kind"] != "other" || line["reason"] != "unsupported" || line["status"] != float64(405) || line["did"] != deviceA {
			t.Errorf("%s %s: the log line is %v, want kind other, reason unsupported, status 405 and the DID", tc.method, tc.path, line)
		}
		// Readiness and the credential come first.
		if r := f.request(t, tc.method, tc.path, nil); r.status != http.StatusUnauthorized {
			t.Errorf("%s %s without a credential: status %d, want 401", tc.method, tc.path, r.status)
		}
	}
	if asked := up.Requests(); len(asked) != 0 {
		t.Errorf("the upstream was asked %d times, want never: %+v", len(asked), asked)
	}
}

func TestAnswersBusyPastItsLimitOfRequestsInProgress(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	own := addApp(up, "acme/app", "own")
	content := bytes.Repeat([]byte("held"), 1000)
	layer := up.AddBlob("acme/app", content)
	release := make(chan struct{})
	up.Respond("acme/app", layer, registrytest.Until(release, content))
	image := up.Host + "/acme/app@" + up.AddManifest("acme/app", registrytest.ManifestType, registrytest.Manifest(own.config, layer))
	f := startFront(t, func(o *registry.Options) {
		withUpstreams(t, nil, up)(o)
		o.MaxRequests = 2
	})
	f.tell(t, map[string][]string{deviceA: {image}})

	held := make(chan response, 2)
	for range 2 {
		go func() { held <- f.blob(t, deviceA, up.Host+"/acme/app", layer, nil) }()
	}
	waitUntil(t, "two requests are in progress", func() bool { return len(up.BlobRequests()) == 2 })

	// The request past the limit is refused before anything else is looked
	// at: with a credential, and without one.
	for what, header := range map[string]http.Header{"with a credential": f.as(deviceA), "without a credential": nil} {
		r := f.request(t, http.MethodGet, "/v2/", header)
		f.expectRefused(t, r, http.StatusServiceUnavailable, "UNAVAILABLE", "busy")
		if got := r.header.Get("Retry-After"); got != "10" {
			t.Errorf("a third request %s: Retry-After %q, want 10", what, got)
		}
	}
	if r := f.get(t, "/healthz"); r.status != http.StatusOK {
		t.Errorf("/healthz while the limit is reached: status %d, want 200", r.status)
	}

	close(release)
	for range 2 {
		expectBlob(t, "a request that was in progress", <-held, layer)
	}
	// And there is room again.
	if r := f.request(t, http.MethodGet, "/v2/", f.as(deviceA)); r.status != http.StatusOK {
		t.Errorf("a request after the two ended: status %d, want 200", r.status)
	}
}

func TestKeepsEverySecretOutOfItsAnswersAndItsLog(t *testing.T) {
	const upstreamPassword = "upstream-password-58213"
	held := registrytest.Credential{Username: "front", Password: upstreamPassword}
	up := registrytest.Start(t, registrytest.Options{Bearer: &registrytest.Bearer{Service: "registry.test", Credential: &held}})
	// refusing takes another password than the one the front has for it.
	refusing := registrytest.Start(t, registrytest.Options{Basic: &registrytest.Credential{Username: "front", Password: "another"}})
	own, others, unreachable := addApp(up, "acme/app", "own"), addApp(up, "acme/app", "others"), addApp(refusing, "acme/app", "refused")
	f := startFront(t, withUpstreams(t, map[string]registrytest.Credential{up.Host: held, refusing.Host: held}, up, refusing))
	f.tell(t, map[string][]string{deviceA: {own.image(), unreachable.image()}})

	issuing := f.credentialRequest(t, http.MethodPost, "/credential", certFor(t, f.ca, time.Now(), deviceA))
	var issued credential
	if err := json.Unmarshal(issuing.body, &issued); err != nil || issuing.status != http.StatusOK {
		t.Fatalf("POST /credential: status %d, body %s (%v)", issuing.status, issuing.body, err)
	}
	header := basic(issued.Username, issued.Password)
	path := func(a app, kind, reference string) string { return "/v2/" + a.repo + "/" + kind + "/" + reference }
	answers := map[string]response{
		"a ping":                     f.request(t, http.MethodGet, "/v2/", header),
		"a served manifest":          f.request(t, http.MethodGet, path(own, "manifests", own.digest), header),
		"a served blob":              f.request(t, http.MethodGet, path(own, "blobs", own.layer1), header),
		"a refused manifest":         f.request(t, http.MethodGet, path(own, "manifests", others.digest), header),
		"an upstream that refuses":   f.request(t, http.MethodGet, path(unreachable, "manifests", unreachable.digest), header),
		"a request without a header": f.request(t, http.MethodGet, path(own, "manifests", own.digest), nil),
		"a bad password":             f.request(t, http.MethodGet, "/v2/", basic(deviceA, issued.Password+"x")),
		"a refused credential":       f.credentialRequest(t, http.MethodPost, "/credential", certFor(t, f.ca, time.Now(), deviceB)),
	}
	for what, status := range map[string]int{"a ping": 200, "a served manifest": 200, "a served blob": 200, "a refused manifest": 403,
		"an upstream that refuses": 502, "a request without a header": 401, "a bad password": 401, "a refused credential": 401} {
		if answers[what].status != status {
			t.Fatalf("%s: status %d, want %d; body %s", what, answers[what].status, status, answers[what].body)
		}
	}

	secrets := map[string]string{
		"the upstream password":              upstreamPassword,
		"the upstream credential as Basic":   base64.StdEncoding.EncodeToString([]byte("front:" + upstreamPassword)),
		"an upstream token":                  "test-token-",
		"the signing key":                    string(f.signingKey),
		"the signing key in base64":          base64.StdEncoding.EncodeToString(f.signingKey),
		"the signing key in URL base64":      base64.RawURLEncoding.EncodeToString(f.signingKey),
		"the signing key in hexadecimal":     hex.EncodeToString(f.signingKey),
		"the pull credential's password":     issued.Password,
		"the pull credential as Basic":       strings.TrimPrefix(header.Get("Authorization"), "Basic "),
		"the pull credential's signature":    issued.Password[11:],
		"the password that was not accepted": issued.Password + "x",
	}
	for name, secret := range secrets {
		for what, r := range answers {
			var whole bytes.Buffer
			_ = r.header.Write(&whole)
			whole.Write(r.body)
			if strings.Contains(whole.String(), secret) {
				t.Errorf("the answer to %s holds %s", what, name)
			}
		}
		if strings.Contains(f.log.String(), secret) {
			t.Errorf("the log holds %s: %s", name, f.log)
		}
	}
	// The password is in the answer that issues it, and nowhere else.
	if !bytes.Contains(issuing.body, []byte(issued.Password)) {
		t.Errorf("the issuing answer does not hold the password")
	}
}
