package local

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/pki"
	"github.com/txsvc/fleetctl/internal/testutil"
)

// fleetdBin and fleetctlBin are the binaries TestMain builds once for every
// test.
//
// The tests of this package run one at a time: they start processes on ports
// freePort found free a moment before, which tests running side by side could
// take from each other.
var fleetdBin, fleetctlBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "fleetd-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create build directory:", err)
		os.Exit(1)
	}
	fleetdBin, err = testutil.Build(dir, "fleetd", testutil.FleetdPackage, "")
	if err == nil {
		fleetctlBin, err = testutil.Build(dir, "fleetctl", testutil.FleetctlPackage, testutil.FleetctlLDFlags)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// testAdminEmail is the admin's email the tests' first starts use.
const testAdminEmail = "admin@example.com"

// fleetdRunTimeout bounds one run of fleetd local up or down.
const fleetdRunTimeout = 90 * time.Second

// freePort returns a TCP port that nothing listens on at the moment.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// fleetdEnv is the test process's environment without the settings fleetd
// reads, with extra added last.
func fleetdEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "FLEETD_") || name == "ADMIN_EMAIL" || name == "XDG_CONFIG_HOME" {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

// runFleetd runs the built fleetd with args in env, stdin closed, and returns
// its stdout, stderr and exit code.
func runFleetd(t *testing.T, env []string, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	return testutil.Run(t, fleetdBin, env, nil, fleetdRunTimeout, args...)
}

// localUp runs `fleetd local up` on stateDir and the two ports, and stops
// whatever it started when the test ends.
func localUp(t *testing.T, env []string, stateDir string, plainPort, tlsPort int) (stdout, stderr string, exit int) {
	t.Helper()
	t.Cleanup(func() { stopLocal(t, stateDir) })
	return runFleetd(t, env, "local", "up",
		"--state-dir", stateDir,
		"--port", strconv.Itoa(plainPort),
		"--tls-port", strconv.Itoa(tlsPort))
}

// localDown runs `fleetd local down` on stateDir.
func localDown(t *testing.T, stateDir string) (stdout, stderr string, exit int) {
	t.Helper()
	return runFleetd(t, fleetdEnv(), "local", "down", "--state-dir", stateDir)
}

// stopLocal stops what fleetd local up started on stateDir, so no process
// outlives the test.
func stopLocal(t *testing.T, stateDir string) {
	t.Helper()
	if err := Down(Options{StateDir: stateDir}); err != nil {
		t.Errorf("stop the local fleet service: %v", err)
	}
}

// decodeEndpoint parses stdout as exactly one JSON object with exactly the
// keys endpoint_url, admin_token_file and ca_file.
func decodeEndpoint(t *testing.T, stdout string) Endpoint {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(stdout))
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		t.Fatalf("stdout is not a JSON object: %v\nstdout: %q", err, stdout)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout holds more than one JSON value: %q", stdout)
	}
	if len(raw) != 3 {
		t.Fatalf("stdout object has keys %v, want exactly endpoint_url, admin_token_file, ca_file", keys(raw))
	}
	var ep Endpoint
	for _, k := range []string{"endpoint_url", "admin_token_file", "ca_file"} {
		v, ok := raw[k].(string)
		if !ok {
			t.Fatalf("stdout object's %s = %#v, want a string", k, raw[k])
		}
		switch k {
		case "endpoint_url":
			ep.EndpointURL = v
		case "admin_token_file":
			ep.AdminTokenFile = v
		case "ca_file":
			ep.CAFile = v
		}
	}
	return ep
}

func keys(m map[string]any) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// httpsClient trusts only the CA certificate in caFile.
func httpsClient(t *testing.T, caFile string) *http.Client {
	t.Helper()
	pem, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatalf("read CA file: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatalf("CA file %s holds no certificate", caFile)
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
	}
}

// get sends GET url with an optional bearer token and returns the status.
func get(t *testing.T, client *http.Client, url, token string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// listens says whether something accepts TCP connections at addr.
func listens(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func loopback(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

func TestUpFirstRunPrintsEndpointAndServesThroughTheProxy(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	plain, tlsPort := freePort(t), freePort(t)

	start := time.Now()
	stdout, stderr, exit := localUp(t, fleetdEnv("ADMIN_EMAIL="+testAdminEmail), stateDir, plain, tlsPort)
	elapsed := time.Since(start)
	if exit != 0 {
		t.Fatalf("fleetd local up exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if elapsed > 30*time.Second {
		t.Errorf("fleetd local up took %s, want at most 30 s", elapsed)
	}

	ep := decodeEndpoint(t, stdout)
	if want := "https://localhost:" + strconv.Itoa(tlsPort); ep.EndpointURL != want {
		t.Errorf("endpoint_url = %q, want %q", ep.EndpointURL, want)
	}
	for name, path := range map[string]string{"admin_token_file": ep.AdminTokenFile, "ca_file": ep.CAFile} {
		if !filepath.IsAbs(path) {
			t.Errorf("%s = %q, want an absolute path", name, path)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s %q: %v", name, path, err)
		}
	}
	info, err := os.Stat(ep.AdminTokenFile)
	if err != nil {
		t.Fatalf("stat admin token file: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("admin token file mode = %o, want 600", mode)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "admin_token")); !os.IsNotExist(err) {
		t.Errorf("apikit's admin_token file is still in the state directory: %v", err)
	}

	client := httpsClient(t, ep.CAFile)
	if code := get(t, client, ep.EndpointURL+"/readyz", ""); code != http.StatusOK {
		t.Errorf("GET /readyz through the proxy = %d, want 200", code)
	}
	token, err := os.ReadFile(ep.AdminTokenFile)
	if err != nil {
		t.Fatalf("read admin token: %v", err)
	}
	if code := get(t, client, ep.EndpointURL+"/api/v1/users", strings.TrimSpace(string(token))); code != http.StatusOK {
		t.Errorf("GET /api/v1/users with the admin token = %d, want 200", code)
	}
}

func TestUpSecondRunReusesTheFirstStart(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	plain, tlsPort := freePort(t), freePort(t)

	first, stderr, exit := localUp(t, fleetdEnv("ADMIN_EMAIL="+testAdminEmail), stateDir, plain, tlsPort)
	if exit != 0 {
		t.Fatalf("first fleetd local up exit = %d; stderr: %s", exit, stderr)
	}
	ep := decodeEndpoint(t, first)
	caBefore, err := os.ReadFile(ep.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	tokenBefore, err := os.ReadFile(ep.AdminTokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, stderr, exit := localDown(t, stateDir); exit != 0 {
		t.Fatalf("fleetd local down exit = %d; stderr: %s", exit, stderr)
	}

	// The second run needs no admin email.
	second, stderr, exit := localUp(t, fleetdEnv(), stateDir, plain, tlsPort)
	if exit != 0 {
		t.Fatalf("second fleetd local up exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if again := decodeEndpoint(t, second); again != ep {
		t.Errorf("second run printed %+v, want the first run's %+v", again, ep)
	}
	caAfter, err := os.ReadFile(ep.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	tokenAfter, err := os.ReadFile(ep.AdminTokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(caBefore, caAfter) {
		t.Errorf("CA certificate changed on the second run")
	}
	if !bytes.Equal(tokenBefore, tokenAfter) {
		t.Errorf("admin token changed on the second run")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "admin_token")); !os.IsNotExist(err) {
		t.Errorf("a second admin token file exists: %v", err)
	}
	client := httpsClient(t, ep.CAFile)
	if code := get(t, client, ep.EndpointURL+"/api/v1/users", strings.TrimSpace(string(tokenAfter))); code != http.StatusOK {
		t.Errorf("GET /api/v1/users with the first run's admin token = %d, want 200", code)
	}
}

// qemuHost is the address under which a device in QEMU reaches the machine
// that runs it.
var qemuHost = net.ParseIP("10.0.2.2")

// loadCert reads the one certificate of a PEM file.
func loadCert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read certificate: %v", err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		t.Fatalf("%s holds no PEM block", path)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return cert
}

// checkNamesQEMUHost asserts that the server certificate in stateDir names
// the address QEMU devices call and is valid for it under the CA there.
func checkNamesQEMUHost(t *testing.T, stateDir string) {
	t.Helper()
	server := loadCert(t, filepath.Join(stateDir, ServerCertFile))
	if !slices.ContainsFunc(server.IPAddresses, qemuHost.Equal) {
		t.Errorf("server certificate IPs = %v, want %v among them", server.IPAddresses, qemuHost)
	}
	roots := x509.NewCertPool()
	roots.AddCert(loadCert(t, filepath.Join(stateDir, CACertFile)))
	if _, err := server.Verify(x509.VerifyOptions{Roots: roots, DNSName: qemuHost.String()}); err != nil {
		t.Errorf("the server certificate does not verify under ca.crt for %v: %v", qemuHost, err)
	}
}

func TestUpIssuesTheServerCertificateForTheAddressQEMUDevicesCall(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	plain, tlsPort := freePort(t), freePort(t)

	if _, stderr, exit := localUp(t, fleetdEnv("ADMIN_EMAIL="+testAdminEmail), stateDir, plain, tlsPort); exit != 0 {
		t.Fatalf("fleetd local up exit = %d, want 0; stderr: %s", exit, stderr)
	}
	checkNamesQEMUHost(t, stateDir)

	// It still names what it named before: the machine's own name and
	// loopback address.
	server := loadCert(t, filepath.Join(stateDir, ServerCertFile))
	if !slices.Contains(server.DNSNames, "localhost") {
		t.Errorf("server certificate names = %v, want localhost among them", server.DNSNames)
	}
	if own := net.ParseIP("127.0.0.1"); !slices.ContainsFunc(server.IPAddresses, own.Equal) {
		t.Errorf("server certificate IPs = %v, want %v among them", server.IPAddresses, own)
	}
}

func TestUpReissuesAServerCertificateThatDoesNotNameTheAddressQEMUDevicesCall(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	plain, tlsPort := freePort(t), freePort(t)

	// A state directory as an earlier fleetd left it: its CA, and a server
	// certificate for everything the machine has, which 10.0.2.2 is not.
	now := time.Now()
	ca, err := pki.NewCA(now)
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	caFile, serverFile := filepath.Join(stateDir, CACertFile), filepath.Join(stateDir, ServerCertFile)
	if err := ca.Write(caFile, filepath.Join(stateDir, CAKeyFile)); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	names, ips := pki.MachineAddresses()
	if slices.ContainsFunc(ips, qemuHost.Equal) {
		t.Skipf("the machine itself has the address %v", qemuHost)
	}
	old, err := pki.NewServerCert(ca, now, names, ips)
	if err != nil {
		t.Fatalf("NewServerCert: %v", err)
	}
	if err := old.Write(serverFile, filepath.Join(stateDir, ServerKeyFile)); err != nil {
		t.Fatalf("write server certificate: %v", err)
	}
	caBefore, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}

	stdout, stderr, exit := localUp(t, fleetdEnv("ADMIN_EMAIL="+testAdminEmail), stateDir, plain, tlsPort)
	if exit != 0 {
		t.Fatalf("fleetd local up exit = %d, want 0; stderr: %s", exit, stderr)
	}

	caAfter, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(caBefore, caAfter) {
		t.Errorf("the CA certificate changed")
	}
	if server := loadCert(t, serverFile); server.SerialNumber.Cmp(old.Cert.SerialNumber) == 0 {
		t.Errorf("server.crt is the certificate that was there, which does not name %v", qemuHost)
	}
	checkNamesQEMUHost(t, stateDir)
	// The proxy serves the new certificate.
	ep := decodeEndpoint(t, stdout)
	if code := get(t, httpsClient(t, ep.CAFile), ep.EndpointURL+"/readyz", ""); code != http.StatusOK {
		t.Errorf("GET /readyz through the proxy = %d, want 200", code)
	}
}

func TestUpFirstRunWithoutAdminEmailStartsNothing(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	plain, tlsPort := freePort(t), freePort(t)

	_, stderr, exit := localUp(t, fleetdEnv(), stateDir, plain, tlsPort)
	if exit == 0 {
		t.Fatalf("fleetd local up without ADMIN_EMAIL exit = 0, want non-zero")
	}
	if !strings.Contains(stderr, "ADMIN_EMAIL") {
		t.Errorf("stderr does not name ADMIN_EMAIL: %s", stderr)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "admin-token")); !os.IsNotExist(err) {
		t.Errorf("admin-token exists after a refused first run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "admin_token")); !os.IsNotExist(err) {
		t.Errorf("admin_token exists after a refused first run: %v", err)
	}
	for _, port := range []int{plain, tlsPort} {
		if listens(loopback(port)) {
			t.Errorf("something listens on port %d after a refused first run", port)
		}
	}
}

func TestUpRefusesWhenTheProxyPortIsTaken(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	plain := freePort(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	tlsPort := taken.Addr().(*net.TCPAddr).Port

	_, stderr, exit := localUp(t, fleetdEnv("ADMIN_EMAIL="+testAdminEmail), stateDir, plain, tlsPort)
	if exit == 0 {
		t.Fatalf("fleetd local up with the proxy port taken exit = 0, want non-zero")
	}
	if !strings.Contains(stderr, strconv.Itoa(tlsPort)) {
		t.Errorf("stderr does not name port %d: %s", tlsPort, stderr)
	}
	if listens(loopback(plain)) {
		t.Errorf("fleetd serve listens on port %d after a refused start", plain)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "admin-token")); !os.IsNotExist(err) {
		t.Errorf("admin-token exists after a refused start: %v", err)
	}
}

func TestDownStopsBothAndKeepsTheStateDirectory(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	plain, tlsPort := freePort(t), freePort(t)

	if _, stderr, exit := localUp(t, fleetdEnv("ADMIN_EMAIL="+testAdminEmail), stateDir, plain, tlsPort); exit != 0 {
		t.Fatalf("fleetd local up exit = %d; stderr: %s", exit, stderr)
	}
	if _, stderr, exit := localDown(t, stateDir); exit != 0 {
		t.Fatalf("fleetd local down exit = %d, want 0; stderr: %s", exit, stderr)
	}
	for _, port := range []int{plain, tlsPort} {
		if listens(loopback(port)) {
			t.Errorf("something listens on port %d after fleetd local down", port)
		}
	}
	for _, name := range []string{"fleetd.db", "ca.crt", "admin-token"} {
		if _, err := os.Stat(filepath.Join(stateDir, name)); err != nil {
			t.Errorf("%s is gone from the state directory after down: %v", name, err)
		}
	}
	if _, stderr, exit := localDown(t, stateDir); exit != 0 {
		t.Errorf("fleetd local down with nothing running exit = %d, want 0; stderr: %s", exit, stderr)
	}
}

func TestDownWithNothingEverStartedSucceeds(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if _, stderr, exit := localDown(t, stateDir); exit != 0 {
		t.Fatalf("fleetd local down on an empty state directory exit = %d, want 0; stderr: %s", exit, stderr)
	}
}

func TestUpServesPlainHTTPOnLoopbackOnly(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	plain, tlsPort := freePort(t), freePort(t)

	if _, stderr, exit := localUp(t, fleetdEnv("ADMIN_EMAIL="+testAdminEmail), stateDir, plain, tlsPort); exit != 0 {
		t.Fatalf("fleetd local up exit = %d; stderr: %s", exit, stderr)
	}
	if !listens(loopback(plain)) {
		t.Fatalf("nothing listens on 127.0.0.1:%d after fleetd local up", plain)
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("InterfaceAddrs: %v", err)
	}
	checked := 0
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.IsLoopback() || n.IP.IsLinkLocalUnicast() || n.IP.IsLinkLocalMulticast() {
			continue
		}
		checked++
		addr := net.JoinHostPort(n.IP.String(), strconv.Itoa(plain))
		if listens(addr) {
			t.Errorf("plain HTTP port accepts connections on %s, a non-loopback address", addr)
		}
	}
	if checked == 0 {
		t.Skip("the machine has no non-loopback address")
	}
}

// call sends one request with an optional bearer token and JSON body through
// client, and returns the status and the body.
func call(t *testing.T, client *http.Client, method, url, token string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, raw
}

func TestUpGivesTheFleetServiceTheCAKeyToSignDeviceCertificates(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	plain, tlsPort := freePort(t), freePort(t)

	stdout, stderr, exit := localUp(t, fleetdEnv("ADMIN_EMAIL="+testAdminEmail), stateDir, plain, tlsPort)
	if exit != 0 {
		t.Fatalf("fleetd local up exit = %d; stderr: %s", exit, stderr)
	}
	ep := decodeEndpoint(t, stdout)
	client := httpsClient(t, ep.CAFile)
	raw, err := os.ReadFile(ep.AdminTokenFile)
	if err != nil {
		t.Fatalf("read admin token: %v", err)
	}
	admin := strings.TrimSpace(string(raw))

	if status, body := call(t, client, http.MethodPost, ep.EndpointURL+"/api/v1/device-types", admin, map[string]any{
		"name": "demo-a", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
	}); status != http.StatusCreated {
		t.Fatalf("create device type: status %d: %s", status, body)
	}
	status, body := call(t, client, http.MethodPost, ep.EndpointURL+"/api/v1/enrollment-tokens", admin, map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("create enrollment token: status %d: %s", status, body)
	}
	var tokens struct {
		Items []struct {
			Token string `json:"token"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &tokens); err != nil || len(tokens.Items) != 1 {
		t.Fatalf("enrollment tokens %s: %v", body, err)
	}

	did := strings.Repeat("ab", 16)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: did}}, key)
	if err != nil {
		t.Fatal(err)
	}
	if status, body := call(t, client, http.MethodPost, ep.EndpointURL+"/enroll/requests", "", map[string]any{
		"token": tokens.Items[0].Token, "did": did, "device_type": "demo-a", "architecture": "aarch64",
		"csr": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})),
	}); status != http.StatusAccepted {
		t.Fatalf("enrollment request: status %d: %s", status, body)
	}

	status, body = call(t, client, http.MethodPost, ep.EndpointURL+"/api/v1/enrollments/"+did+"/approve", admin, nil)
	if status != http.StatusOK {
		t.Fatalf("approve: status %d, want 200 with the CA key of the state directory: %s", status, body)
	}
}
