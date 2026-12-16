package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/registry/registrytest"
	"github.com/rhadp/fleetctl/internal/testutil"
)

// The settings of fleetreg.
const (
	certSetting       = "FLEETREG_TLS_CERT_FILE"
	keySetting        = "FLEETREG_TLS_KEY_FILE"
	caSetting         = "FLEETREG_CA_FILE"
	signingKeySetting = "FLEETREG_SIGNING_KEY_FILE"
	upstreamSetting   = "FLEETREG_UPSTREAM_CREDENTIALS_FILE"
	brokerSetting     = "FLEETREG_BROKER_URL"
	clientCertSetting = "FLEETREG_BROKER_CLIENT_CERT_FILE"
	clientKeySetting  = "FLEETREG_BROKER_CLIENT_KEY_FILE"
	registrySetting   = "FLEETREG_REGISTRY_ADDR"
	credentialSetting = "FLEETREG_CREDENTIAL_ADDR"
	upstreamCASetting = "FLEETREG_UPSTREAM_CA_FILE"
)

var required = []string{certSetting, keySetting, caSetting, signingKeySetting, upstreamSetting, brokerSetting, clientCertSetting, clientKeySetting}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// settings are the settings of a fleetreg a test starts.
type settings struct {
	// ca is the CA of the broker, of the credential endpoint's certificate
	// and of every client certificate.
	ca                   *pki.KeyPair
	registry, credential string
	certFile, keyFile    string
	dir                  string
}

// writeServerCert issues a certificate for 127.0.0.1 under ca and writes it
// to certFile and keyFile.
func writeServerCert(t *testing.T, ca *pki.KeyPair, certFile, keyFile string) *pki.KeyPair {
	t.Helper()
	cert, err := pki.NewServerCert(ca, time.Now(), nil, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make the credential endpoint's certificate: %v", err)
	}
	if err := cert.Write(certFile, keyFile); err != nil {
		t.Fatalf("write the certificate: %v", err)
	}
	return cert
}

// useSettings sets every setting of fleetreg in the environment so that it
// can be started beside the broker b: files under a directory of the test,
// and two ports of its own.
func useSettings(t *testing.T, b *fleetdtest.Broker) settings {
	t.Helper()
	dir := t.TempDir()
	s := settings{
		ca: b.CA, dir: dir, registry: testutil.ClaimPort(t), credential: testutil.ClaimPort(t),
		certFile: filepath.Join(dir, "tls.crt"), keyFile: filepath.Join(dir, "tls.key"),
	}
	writeServerCert(t, b.CA, s.certFile, s.keyFile)
	clientCert, clientKey := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	if err := b.ClientCert(t, broker.FleetRegistry).Write(clientCert, clientKey); err != nil {
		t.Fatalf("write the broker client certificate: %v", err)
	}
	signingKey, upstream := filepath.Join(dir, "signing.key"), filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(signingKey, bytes.Repeat([]byte("k"), 32), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upstream, []byte(`{"registries":{"ghcr.io":{"username":"u","password":"p"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		certSetting: s.certFile, keySetting: s.keyFile, caSetting: b.CAFile,
		signingKeySetting: signingKey, upstreamSetting: upstream,
		brokerSetting: b.URL, clientCertSetting: clientCert, clientKeySetting: clientKey,
		registrySetting: s.registry, credentialSetting: s.credential, upstreamCASetting: "",
	} {
		t.Setenv(name, value)
	}
	return s
}

// commandRun is a run of fleetreg in a goroutine of the test.
type commandRun struct {
	stdout, stderr *lockedBuffer
	exit           chan int
}

func startCommand(args ...string) *commandRun {
	r := &commandRun{stdout: &lockedBuffer{}, stderr: &lockedBuffer{}, exit: make(chan int, 1)}
	go func() { r.exit <- run(args, r.stdout, r.stderr) }()
	return r
}

// wait returns the run's exit code, and fails the test when the command has
// not ended after limit.
func (r *commandRun) wait(t *testing.T, limit time.Duration) int {
	t.Helper()
	select {
	case exit := <-r.exit:
		return exit
	case <-time.After(limit):
		t.Fatalf("fleetreg is still running after %s; stderr: %s", limit, r.stderr)
		return -1
	}
}

// started waits until the command logged that it started, and returns that
// line.
func (r *commandRun) started(t *testing.T) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, line := range strings.Split(r.stderr.String(), "\n") {
			var object map[string]any
			if json.Unmarshal([]byte(line), &object) == nil && object["event"] == "started" {
				return object
			}
		}
		select {
		case exit := <-r.exit:
			t.Fatalf("fleetreg ended with exit code %d; stderr: %s", exit, r.stderr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("fleetreg did not log that it started; stderr: %s", r.stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func listensOn(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// statusOf is the status the registry endpoint at addr answers GET path
// with.
func statusOf(t *testing.T, addr, path string) int {
	t.Helper()
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// shownAt is the certificate the credential endpoint at addr shows a client
// that trusts ca.
func shownAt(t *testing.T, addr string, ca *pki.KeyPair) *x509.Certificate {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"})
	if err != nil {
		t.Fatalf("TLS handshake with the credential endpoint under its CA: %v", err)
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0]
}

func TestServesBothEndpointsReadsTheListFromTheBrokerAndShowsTheCertificateOfItsFiles(t *testing.T) {
	b := fleetdtest.StartBroker(t)
	s := useSettings(t, b)
	first, err := pki.Load(s.certFile, s.keyFile)
	if err != nil {
		t.Fatal(err)
	}

	r := startCommand()
	line := r.started(t)
	if line["version"] != "dev" || line["registry_address"] != s.registry || line["credential_address"] != s.credential {
		t.Errorf("the line %v does not name the version dev and the addresses %s and %s", line, s.registry, s.credential)
	}
	if got := statusOf(t, s.registry, "/v2/"); got != http.StatusServiceUnavailable {
		t.Errorf("GET /v2/ before the list: status %d, want 503", got)
	}

	fleet := b.Connect(t, broker.FleetService)
	fleet.Publish(t, &paho.Publish{Topic: broker.ListTopic, QoS: 1, Retain: true, Payload: []byte(`{"devices":[]}`)})
	deadline := time.Now().Add(10 * time.Second)
	for statusOf(t, s.registry, "/v2/") != http.StatusUnauthorized {
		if time.Now().After(deadline) {
			t.Fatalf("GET /v2/ after the list: status %d, want 401; stderr: %s", statusOf(t, s.registry, "/v2/"), r.stderr)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if shown := shownAt(t, s.credential, s.ca); !shown.Equal(first.Cert) {
		t.Errorf("the credential endpoint shows another certificate than the one of its files")
	}
	// A certificate that is issued anew is shown without a restart.
	next := writeServerCert(t, s.ca, s.certFile, s.keyFile)
	if shown := shownAt(t, s.credential, s.ca); !shown.Equal(next.Cert) {
		t.Errorf("the credential endpoint does not show the certificate its files hold now")
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	if exit := r.wait(t, 10*time.Second); exit != 0 {
		t.Errorf("exit code after SIGTERM = %d, want 0; stderr: %s", exit, r.stderr)
	}
	if listensOn(s.registry) || listensOn(s.credential) {
		t.Errorf("something still listens on %s or %s", s.registry, s.credential)
	}
}

func TestRefusesToStartOnSettingsItCannotUse(t *testing.T) {
	file := func(content string) func(t *testing.T, s settings) string {
		return func(t *testing.T, s settings) string {
			name := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			return name
		}
	}
	missing := func(t *testing.T, _ settings) string { return filepath.Join(t.TempDir(), "no-such-file") }
	for _, tc := range []struct {
		name, setting string
		value         func(t *testing.T, s settings) string
	}{
		{"a certificate it cannot read", certSetting, missing},
		{"the key of another certificate", keySetting, func(t *testing.T, s settings) string {
			dir := t.TempDir()
			writeServerCert(t, s.ca, filepath.Join(dir, "other.crt"), filepath.Join(dir, "other.key"))
			return filepath.Join(dir, "other.key")
		}},
		{"a CA file it cannot read", caSetting, missing},
		{"no signing key file", signingKeySetting, missing},
		{"a signing key of 31 bytes", signingKeySetting, file(strings.Repeat("k", 31))},
		{"upstream credentials that are no JSON", upstreamSetting, file(`{`)},
		{"an upstream credential without a password", upstreamSetting, file(`{"registries":{"ghcr.io":{"username":"u"}}}`)},
		{"upstream credentials without registries", upstreamSetting, file(`{}`)},
		{"a broker URL that is not tls", brokerSetting, func(*testing.T, settings) string { return "http://x" }},
		{"a broker client certificate it cannot read", clientCertSetting, missing},
		{"an upstream CA file it cannot read", upstreamCASetting, missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := useSettings(t, fleetdtest.NewBroker(t))
			t.Setenv(tc.setting, tc.value(t, s))
			var stdout, stderr bytes.Buffer

			code := run(nil, &stdout, &stderr)

			if code != 1 {
				t.Errorf("exit code %d, want 1; stderr: %s", code, &stderr)
			}
			got := stderr.String()
			if !strings.HasPrefix(got, "fleetreg: ") || strings.Count(got, "\n") != 1 || !strings.Contains(got, tc.setting) {
				t.Errorf("stderr %q is not one line that starts with fleetreg: and names %s", got, tc.setting)
			}
			if listensOn(s.registry) || listensOn(s.credential) {
				t.Errorf("something listens on %s or %s", s.registry, s.credential)
			}
		})
	}
}

func TestExitsTwoOnAFlagAnArgumentOrAnUnsetSettingAndPrintsItsUsageForHelp(t *testing.T) {
	type misuse struct {
		name  string
		args  []string
		unset string
		want  string
	}
	cases := []misuse{
		{name: "an unknown flag", args: []string{"--nope"}, want: "--nope"},
		{name: "an argument", args: []string{"serve"}, want: "serve"},
	}
	for _, name := range required {
		cases = append(cases, misuse{name: name + " unset", unset: name, want: name + " is not set"})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := useSettings(t, fleetdtest.NewBroker(t))
			if tc.unset != "" {
				t.Setenv(tc.unset, "")
			}
			var stdout, stderr bytes.Buffer
			if code := run(tc.args, &stdout, &stderr); code != 2 {
				t.Errorf("exit code %d, want 2; stderr: %s", code, &stderr)
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("stderr %q does not say %q", &stderr, tc.want)
			}
			if listensOn(s.registry) || listensOn(s.credential) {
				t.Errorf("something listens on %s or %s", s.registry, s.credential)
			}
		})
	}
	for _, flag := range []string{"-h", "--help"} {
		t.Run(flag, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run([]string{flag}, &stdout, &stderr); code != 0 {
				t.Errorf("exit code %d, want 0; stderr: %s", code, &stderr)
			}
			for _, name := range append([]string{registrySetting, credentialSetting, upstreamCASetting}, required...) {
				if !strings.Contains(stdout.String(), name) {
					t.Errorf("the usage on stdout does not name %s: %s", name, &stdout)
				}
			}
		})
	}
}

func TestExitsZeroInsideTenSecondsOfSIGTERMAndCutsABlobTransferInProgress(t *testing.T) {
	const did = "abc00000000000000000000000000001"
	b := fleetdtest.StartBroker(t)
	s := useSettings(t, b)
	up := registrytest.Start(t, registrytest.Options{})
	caFile := filepath.Join(s.dir, "upstream-ca.crt")
	if err := os.WriteFile(caFile, up.CAPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(upstreamCASetting, caFile)
	// A layer the upstream sends over a minute.
	content := bytes.Repeat([]byte("slow"), 10_000)
	layer := up.AddBlob("acme/app", content)
	up.Respond("acme/app", layer, registrytest.Slowly(content, len(content)/600, 100*time.Millisecond))
	image := up.Host + "/acme/app@" + up.AddManifest("acme/app", registrytest.ManifestType,
		registrytest.Manifest(up.AddBlob("acme/app", []byte("config")), layer))

	fleet := b.Connect(t, broker.FleetService)
	fleet.Publish(t, &paho.Publish{Topic: broker.ListTopic, QoS: 1, Retain: true, Payload: []byte(`{"devices":["` + did + `"]}`)})
	fleet.Publish(t, &paho.Publish{Topic: broker.ImagesTopicPrefix + did[:3], QoS: 1, Retain: true,
		Payload: []byte(`{"devices":{"` + did + `":["` + image + `"]}}`)})

	r := startCommand()
	r.started(t)

	// The device's pull credential, for its certificate.
	device := b.ClientCert(t, did)
	roots := x509.NewCertPool()
	roots.AddCert(s.ca.Cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1",
		Certificates: []tls.Certificate{{Certificate: [][]byte{device.Cert.Raw}, PrivateKey: device.Key}}}}
	defer transport.CloseIdleConnections()
	var issued struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Post("https://"+s.credential+"/credential", "", nil)
		if err != nil {
			t.Fatalf("POST /credential: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			if err := json.Unmarshal(body, &issued); err != nil {
				t.Fatalf("the credential %s is no JSON: %v", body, err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("POST /credential: status %d, body %s; stderr: %s", resp.StatusCode, body, r.stderr)
		}
		time.Sleep(20 * time.Millisecond)
	}

	req, err := http.NewRequest(http.MethodGet, "http://"+s.registry+"/v2/"+up.Host+"/acme/app/blobs/"+layer, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(issued.Username, issued.Password)
	// The device's images arrive a moment after the list.
	var resp *http.Response
	for {
		if resp, err = http.DefaultClient.Do(req); err != nil {
			t.Fatalf("GET of the blob: %v", err)
		}
		if resp.StatusCode == http.StatusOK {
			break
		}
		resp.Body.Close()
		if time.Now().After(deadline) {
			t.Fatalf("GET of the blob: status %d; stderr: %s", resp.StatusCode, r.stderr)
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer resp.Body.Close()
	first := make([]byte, 16)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("read the blob's first bytes: %v", err)
	}

	stopped := time.Now()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	if exit := r.wait(t, 10*time.Second); exit != 0 {
		t.Errorf("exit code after SIGTERM = %d, want 0; stderr: %s", exit, r.stderr)
	}
	rest, err := io.ReadAll(resp.Body)
	if err == nil || len(first)+len(rest) >= len(content) {
		t.Errorf("the download ended with %d of %d bytes and %v, want fewer bytes and an error", len(first)+len(rest), len(content), err)
	}
	if took := time.Since(stopped); took > 10*time.Second {
		t.Errorf("the command and the download ended %s after SIGTERM, want inside 10 s", took)
	}
	if listensOn(s.registry) || listensOn(s.credential) {
		t.Errorf("something still listens on %s or %s", s.registry, s.credential)
	}
}
