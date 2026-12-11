package local

import (
	"bytes"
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
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fleetdBin and fleetctlBin are the binaries TestMain builds once for every
// test.
var fleetdBin, fleetctlBin string

// fleetctlLDFlags mirror the Makefile's FLEETCTL_LDFLAGS: FLEETCTL_* and
// ~/.fleetctl hold only in a binary linked with the token prefix fleetctl.
const fleetctlLDFlags = "-X github.com/txsvc/apikit/internal/cli.TokenPrefix=fleetctl" +
	" -X github.com/txsvc/apikit/internal/cli.Version=test" +
	" -X github.com/txsvc/apikit/internal/cli.Build=test"

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "fleetd-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create build directory:", err)
		os.Exit(1)
	}
	fleetdBin = filepath.Join(dir, "fleetd")
	fleetctlBin = filepath.Join(dir, "fleetctl")
	builds := [][]string{
		{"build", "-o", fleetdBin, "github.com/txsvc/fleetctl/cmd/fleetd"},
		{"build", "-ldflags", fleetctlLDFlags, "-o", fleetctlBin, "github.com/txsvc/fleetctl/cmd/fleetctl"},
	}
	for _, args := range builds {
		build := exec.Command(goTool(), args...)
		build.Stdout = os.Stderr
		build.Stderr = os.Stderr
		if err := build.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "go %s: %v\n", strings.Join(args, " "), err)
			os.RemoveAll(dir)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// goTool returns the go command of the toolchain running the tests.
func goTool() string {
	p := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return "go"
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
	ctx, cancel := context.WithTimeout(context.Background(), fleetdRunTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, fleetdBin, args...)
	cmd.Env = env
	cmd.Stdin = nil
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut

	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("fleetd %v did not return within %s; stderr: %s", args, fleetdRunTimeout, errOut.String())
	}
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run fleetd %v: %v", args, err)
		}
		return out.String(), errOut.String(), exitErr.ExitCode()
	}
	return out.String(), errOut.String(), 0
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
