package main

import (
	"context"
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
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/testutil"
)

// fleetctlBin is the fleetctl binary TestMain builds once for every test.
var fleetctlBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "fleetctl-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create build directory:", err)
		os.Exit(1)
	}
	fleetctlBin, err = testutil.Build(dir, "fleetctl", testutil.FleetctlPackage, testutil.FleetctlLDFlags)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// runTimeout bounds one run of fleetctl; a run that waits for input or hangs
// is killed and fails the test.
const runTimeout = 60 * time.Second

// runFleetctl runs the built fleetctl with args, stdin closed and HOME set to a
// fresh temporary directory, and returns its stdout, stderr and exit code. The
// caller's environment reaches it without any FLEETCTL_ setting and without
// apikit's unprefixed ENDPOINT_URL and API_KEY; env is added last, so an entry
// of env (HOME included) wins.
func runFleetctl(t *testing.T, env []string, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	return testutil.Run(t, fleetctlBin, append(testutil.FleetctlEnv(t.TempDir()), env...), nil, runTimeout, args...)
}

// errorEnvelope is fleetctl's and the fleet service's error answer.
type errorEnvelope struct {
	Error *struct {
		Code      int    `json:"code"`
		Message   string `json:"message"`
		ErrorType string `json:"error_type"`
	} `json:"error"`
}

// testCA is a certificate authority made for one test.
type testCA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	pemFile string
}

// newTestCA makes a CA and writes its certificate as a PEM file.
func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fleetctl test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	pemFile := filepath.Join(t.TempDir(), "ca.crt")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(pemFile, data, 0o600); err != nil {
		t.Fatalf("write CA file: %v", err)
	}
	return &testCA{cert: cert, key: key, pemFile: pemFile}
}

// serverCert issues a certificate for 127.0.0.1 and localhost signed by ca.
func (ca *testCA) serverCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("create server certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startTLSServer starts handler over HTTPS under a certificate signed by ca,
// on a free loopback port, until the test ends.
func startTLSServer(t *testing.T, ca *testCA, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{ca.serverCert(t)}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// closedPortURL returns an https URL on a loopback port nothing listens on.
func closedPortURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()
	return "https://" + addr
}

// testAPIKey is the credential the fake fleet service accepts.
const testAPIKey = "fleetctl_key_secret"

// testCAPEM is what the fake fleet service answers on GET /api/v1/ca.
const testCAPEM = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"

// fakeService stands in for the fleet service: it answers the requests of
// fleetctl's commands, checks the bearer token and records what it received.
type fakeService struct {
	mu       sync.Mutex
	requests []*http.Request
	// refuse, when its status is set, is the error every request is answered with.
	refuseStatus int
	refuseType   string
}

func (f *fakeService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Clone(context.Background()))
	refuseStatus, refuseType := f.refuseStatus, f.refuseType
	f.mu.Unlock()

	if refuseStatus != 0 {
		writeError(w, refuseStatus, "refused by the test server", refuseType)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testAPIKey {
		writeError(w, http.StatusUnauthorized, "invalid credential", "unauthenticated")
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/ca":
		writeJSON(w, http.StatusOK, map[string]any{
			"certificates": []map[string]string{{"pem": testCAPEM, "not_after": "2036-12-11T00:00:00Z"}},
			"replacing":    false,
		})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/audit":
		if since := r.URL.Query().Get("since"); since != "" {
			if _, err := time.Parse(time.RFC3339, since); err != nil {
				writeError(w, http.StatusBadRequest, "since is not an RFC 3339 time", "invalid-request")
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/users":
		writeJSON(w, http.StatusCreated, map[string]any{"id": "u-1", "username": "agent", "provider": "local"})
	default:
		writeError(w, http.StatusNotFound, "not found", "not-found")
	}
}

// received returns the requests the fake service got so far.
func (f *fakeService) received() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.requests...)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message, errorType string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"code": status, "message": message, "error_type": errorType,
	}})
}

// refuse makes the fake service refuse every request with status and
// errorType; it may be called while the service serves.
func (f *fakeService) refuse(status int, errorType string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuseStatus, f.refuseType = status, errorType
}

// startFakeService starts a fake fleet service over HTTPS under a fresh test CA.
func startFakeService(t *testing.T) (*fakeService, *httptest.Server, *testCA) {
	t.Helper()
	ca := newTestCA(t)
	svc := &fakeService{}
	return svc, startTLSServer(t, ca, svc), ca
}

// connFlags are the flags that point fleetctl at srv with the test credential.
func connFlags(srv *httptest.Server, ca *testCA) []string {
	return []string{"--endpoint-url", srv.URL, "--api-key", testAPIKey, "--ca-file", ca.pemFile}
}

func TestRootHelpJSONListsApikitCommandsAndOwnWithoutOrgs(t *testing.T) {
	t.Parallel()
	stdout, stderr, exit := runFleetctl(t, nil, "--help", "--json")
	if exit != 0 {
		t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
	}
	var tree struct {
		Name     string `json:"name"`
		Commands []struct {
			Name string `json:"name"`
		} `json:"commands"`
	}
	testutil.DecodeOneJSON(t, stdout, &tree)
	if tree.Name != "fleetctl" {
		t.Errorf("name = %q, want fleetctl", tree.Name)
	}

	top := map[string]bool{}
	leaves := map[string]bool{}
	for _, c := range tree.Commands {
		leaves[c.Name] = true
		words := strings.Fields(c.Name)
		if len(words) >= 2 {
			top[words[1]] = true
		}
	}
	for _, want := range []string{"login", "user", "keys", "tokens", "admin", "version", "ca", "status", "audit", "device-type", "release", "fleet", "device", "enrollment", "approval", "feature", "entitlement"} {
		if !top[want] {
			t.Errorf("command %q missing; commands: %v", want, keys(top))
		}
	}
	if top["orgs"] {
		t.Errorf("command orgs is offered; commands: %v", keys(top))
	}
	for _, want := range []string{
		"fleetctl ca show", "fleetctl status", "fleetctl audit list",
		"fleetctl device-type create", "fleetctl device-type list", "fleetctl device-type show",
		"fleetctl device-type set", "fleetctl device-type delete",
		"fleetctl release create", "fleetctl release list", "fleetctl release show", "fleetctl release delete",
	} {
		if !leaves[want] {
			t.Errorf("command %q missing", want)
		}
	}
}

func TestGroupHelpJSONListsTheGroupsCommands(t *testing.T) {
	t.Parallel()
	groups := map[string][]string{
		"device-type": {"create", "list", "show", "set", "delete"},
		"release":     {"create", "list", "show", "delete"},
		"fleet":       {"create", "list", "show", "set", "update", "delete"},
		"device":      {"list", "show", "label", "override set", "override clear", "update", "delete"},
		"enrollment":  {"token create", "token list", "token revoke", "list", "approve", "deny", "reopen"},
		"approval":    {"list", "approve", "deny"},
		"feature":     {"add", "remove"},
		"entitlement": {"grant", "revoke", "list"},
	}
	for group, commands := range groups {
		t.Run(group, func(t *testing.T) {
			t.Parallel()
			stdout, stderr, exit := runFleetctl(t, nil, group, "--help", "--json")
			if exit != 0 {
				t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var tree struct {
				Commands []struct {
					Name   string  `json:"name"`
					Method *string `json:"method"`
					Path   *string `json:"path"`
				} `json:"commands"`
			}
			testutil.DecodeOneJSON(t, stdout, &tree)
			described := map[string]bool{}
			for _, c := range tree.Commands {
				described[c.Name] = c.Method != nil && c.Path != nil
			}
			for _, c := range commands {
				name := "fleetctl " + group + " " + c
				if !described[name] {
					t.Errorf("command %q missing or without method and path", name)
				}
			}
		})
	}
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestHelpJSONDescribesOneCommandWithItsFlags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		args      []string
		name      string
		wantFlags []string
	}{
		{[]string{"audit", "list"}, "fleetctl audit list", []string{"--since", "--user", "--resource", "--limit", "--cursor"}},
		{[]string{"ca", "show"}, "fleetctl ca show", []string{"--endpoint-url", "--api-key", "--ca-file"}},
		{[]string{"device-type", "list"}, "fleetctl device-type list", []string{"--limit", "--cursor"}},
		{[]string{"device-type", "set"}, "fleetctl device-type set", []string{"--default-release"}},
		{[]string{"device-type", "delete"}, "fleetctl device-type delete", []string{"--confirm"}},
		{[]string{"release", "list"}, "fleetctl release list", []string{"--type", "--limit", "--cursor"}},
		{[]string{"release", "delete"}, "fleetctl release delete", []string{"--confirm"}},
		{[]string{"enrollment", "token", "create"}, "fleetctl enrollment token create", []string{"--count", "--ttl"}},
		{[]string{"enrollment", "list"}, "fleetctl enrollment list", []string{"--state", "--limit", "--cursor"}},
		{[]string{"enrollment", "approve"}, "fleetctl enrollment approve", []string{"--label"}},
		{[]string{"enrollment", "deny"}, "fleetctl enrollment deny", []string{"--reason"}},
		{[]string{"approval", "list"}, "fleetctl approval list", []string{"--did", "--limit", "--cursor"}},
		{[]string{"device", "update"}, "fleetctl device update", []string{"--now", "--force", "--ttl", "--wait"}},
		{[]string{"fleet", "update"}, "fleetctl fleet update", []string{"--now", "--force", "--ttl", "--wait"}},
		{[]string{"admin", "tokens", "create"}, "fleetctl admin tokens create", []string{"--name", "--permissions", "--expires"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.args, "--help", "--json")...)
			if exit != 0 {
				t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var entry struct {
				Name   string  `json:"name"`
				Method *string `json:"method"`
				Path   *string `json:"path"`
				Flags  []struct {
					Name string `json:"name"`
				} `json:"flags"`
			}
			testutil.DecodeOneJSON(t, stdout, &entry)
			if entry.Name != tt.name {
				t.Errorf("name = %q, want %q", entry.Name, tt.name)
			}
			if entry.Method == nil || entry.Path == nil {
				t.Errorf("method or path missing: %s", stdout)
			}
			named := map[string]bool{}
			for _, f := range entry.Flags {
				named[f.Name] = true
			}
			for _, f := range tt.wantFlags {
				if !named[f] {
					t.Errorf("flag %s not named; stdout: %s", f, stdout)
				}
			}
		})
	}
}

func TestSettingsComeFromFlagsEnvironmentOrConfigFile(t *testing.T) {
	t.Parallel()
	svc, srv, ca := startFakeService(t)

	configHome := func(t *testing.T, endpoint, apiKey, caFile string) string {
		home := t.TempDir()
		dir := filepath.Join(home, ".fleetctl")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := fmt.Sprintf("endpoint_url = %q\nuser_id = \"\"\napi_key = %q\nca_file = %q\n", endpoint, apiKey, caFile)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		return home
	}

	tests := []struct {
		name string
		env  func(t *testing.T) []string
		args []string
	}{
		{
			name: "flags",
			env:  func(t *testing.T) []string { return nil },
			args: connFlags(srv, ca),
		},
		{
			name: "environment",
			env: func(t *testing.T) []string {
				return []string{
					"FLEETCTL_ENDPOINT_URL=" + srv.URL,
					"FLEETCTL_API_KEY=" + testAPIKey,
					"FLEETCTL_CA_FILE=" + ca.pemFile,
				}
			},
		},
		{
			name: "config file",
			env: func(t *testing.T) []string {
				return []string{"HOME=" + configHome(t, srv.URL, testAPIKey, ca.pemFile)}
			},
		},
		{
			name: "flags win over environment",
			env: func(t *testing.T) []string {
				other := newTestCA(t)
				return []string{
					"FLEETCTL_ENDPOINT_URL=" + closedPortURL(t),
					"FLEETCTL_API_KEY=wrong",
					"FLEETCTL_CA_FILE=" + other.pemFile,
				}
			},
			args: connFlags(srv, ca),
		},
		{
			name: "environment wins over config file",
			env: func(t *testing.T) []string {
				other := newTestCA(t)
				return []string{
					"HOME=" + configHome(t, closedPortURL(t), "wrong", other.pemFile),
					"FLEETCTL_ENDPOINT_URL=" + srv.URL,
					"FLEETCTL_API_KEY=" + testAPIKey,
					"FLEETCTL_CA_FILE=" + ca.pemFile,
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := len(svc.received())
			stdout, stderr, exit := runFleetctl(t, tt.env(t), append([]string{"ca", "show"}, tt.args...)...)
			if exit != 0 {
				t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var got struct {
				Certificates []struct {
					PEM string `json:"pem"`
				} `json:"certificates"`
			}
			testutil.DecodeOneJSON(t, stdout, &got)
			if len(got.Certificates) != 1 || got.Certificates[0].PEM != testCAPEM {
				t.Errorf("stdout = %s, want the fleet service's CA certificate", stdout)
			}
			reqs := svc.received()[before:]
			if len(reqs) != 1 {
				t.Fatalf("fleet service got %d requests, want 1", len(reqs))
			}
			if auth := reqs[0].Header.Get("Authorization"); auth != "Bearer "+testAPIKey {
				t.Errorf("Authorization = %q, want the test credential", auth)
			}
		})
	}
}

func TestStdoutIsOneJSONValueAndStdinIsNeverRead(t *testing.T) {
	t.Parallel()
	_, srv, ca := startFakeService(t)
	wrongKey := []string{"--endpoint-url", srv.URL, "--api-key", "wrong", "--ca-file", ca.pemFile}

	tests := []struct {
		name     string
		args     []string
		wantExit int
	}{
		{"ca show ok", append([]string{"ca", "show"}, connFlags(srv, ca)...), 0},
		{"audit list ok", append([]string{"audit", "list"}, connFlags(srv, ca)...), 0},
		{"ca show refused with 401", append([]string{"ca", "show"}, wrongKey...), 1},
		{"audit list with an unparsable since", append([]string{"audit", "list", "--since", "yesterday"}, connFlags(srv, ca)...), 1},
		{"admin users create ok", append([]string{"admin", "users", "create", "--username", "agent", "--email", "agent@example.com"}, connFlags(srv, ca)...), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// stdin is a terminal-like input that never ends: a command that
			// read from it would block until the run is killed.
			stdin, keepOpen, err := os.Pipe()
			if err != nil {
				t.Fatalf("pipe: %v", err)
			}
			defer stdin.Close()
			defer keepOpen.Close()

			env := testutil.FleetctlEnv(t.TempDir())
			stdout, stderr, exit := testutil.Run(t, fleetctlBin, env, stdin, promptTimeout, tt.args...)
			if exit != tt.wantExit {
				t.Errorf("exit = %d, want %d; stdout: %s stderr: %s", exit, tt.wantExit, stdout, stderr)
			}
			var v any
			testutil.DecodeOneJSON(t, stdout, &v)
		})
	}
}

func TestStdoutIsOneJSONValueAndStdinIsNeverReadWhenTheHandshakeIsSlow(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	srv := httptest.NewUnstartedServer(&fakeService{})
	srv.Listener = &slowHandshakeListener{Listener: srv.Listener, delay: 12 * time.Second}
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{ca.serverCert(t)}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// stdin never ends: a command that read from it would block until the
	// run is killed.
	stdin, keepOpen, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer stdin.Close()
	defer keepOpen.Close()

	env := testutil.FleetctlEnv(t.TempDir())
	args := append([]string{"ca", "show"}, connFlags(srv, ca)...)
	stdout, stderr, exit := testutil.Run(t, fleetctlBin, env, stdin, promptTimeout, args...)
	if exit != 0 {
		t.Errorf("exit = %d, want 0 once the handshake ends; stdout: %s stderr: %s", exit, stdout, stderr)
	}
	var v map[string]any
	testutil.DecodeOneJSON(t, stdout, &v)
	if _, ok := v["certificates"]; !ok {
		t.Errorf("stdout = %s, want the fleet service's CA answer", stdout)
	}
}

// promptTimeout bounds a run whose stdin stays open: long enough for any
// command against a local test server, short of a test that hangs.
const promptTimeout = 20 * time.Second

func TestServerRefusalIsPrintedAndExitsOne(t *testing.T) {
	t.Parallel()
	refusals := []struct {
		status    int
		errorType string
	}{
		{http.StatusUnauthorized, "unauthenticated"},
		{http.StatusForbidden, "forbidden"},
		{http.StatusServiceUnavailable, "unavailable"},
	}
	commands := [][]string{{"audit", "list"}, {"ca", "show"}}

	for _, r := range refusals {
		for _, command := range commands {
			t.Run(fmt.Sprintf("%s %d", strings.Join(command, " "), r.status), func(t *testing.T) {
				svc, srv, ca := startFakeService(t)
				svc.refuse(r.status, r.errorType)

				stdout, stderr, exit := runFleetctl(t, nil, append(command, connFlags(srv, ca)...)...)
				if exit != 1 {
					t.Errorf("exit = %d, want 1; stderr: %s", exit, stderr)
				}
				var env errorEnvelope
				testutil.DecodeOneJSON(t, stdout, &env)
				if env.Error == nil {
					t.Fatalf("stdout is not an error envelope: %s", stdout)
				}
				if env.Error.Code != r.status || env.Error.ErrorType != r.errorType {
					t.Errorf("error = {code %d, error_type %q}, want {code %d, error_type %q}",
						env.Error.Code, env.Error.ErrorType, r.status, r.errorType)
				}
				if env.Error.Message != "refused by the test server" {
					t.Errorf("message = %q, want the server's", env.Error.Message)
				}
			})
		}
	}
}

func TestServerRefusalIsPrintedAndExitsOneWhenTheHandshakeIsSlow(t *testing.T) {
	t.Parallel()
	for _, command := range [][]string{{"ca", "show"}, {"audit", "list"}} {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			t.Parallel()
			ca := newTestCA(t)
			svc := &fakeService{}
			svc.refuse(http.StatusUnauthorized, "unauthenticated")
			srv := httptest.NewUnstartedServer(svc)
			srv.Listener = &slowHandshakeListener{Listener: srv.Listener, delay: 12 * time.Second}
			srv.TLS = &tls.Config{Certificates: []tls.Certificate{ca.serverCert(t)}}
			srv.StartTLS()
			t.Cleanup(srv.Close)

			stdout, stderr, exit := runFleetctl(t, nil, append(command, connFlags(srv, ca)...)...)
			if exit != 1 {
				t.Errorf("exit = %d, want 1 once the handshake ends; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.Code != http.StatusUnauthorized || env.Error.ErrorType != "unauthenticated" {
				t.Errorf("error = {code %d, error_type %q}, want {code 401, error_type \"unauthenticated\"}; message: %s",
					env.Error.Code, env.Error.ErrorType, env.Error.Message)
			}
			if env.Error.Message != "refused by the test server" {
				t.Errorf("message = %q, want the server's", env.Error.Message)
			}
		})
	}
}

func TestAuditListSendsOnlyTheFiltersGiven(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want url.Values
	}{
		{"no filter", nil, url.Values{}},
		{"user and limit", []string{"--user", "u-1", "--limit", "5"}, url.Values{"user": {"u-1"}, "limit": {"5"}}},
		{"every filter", []string{
			"--since", "2026-12-01T00:00:00Z", "--user", "u-1", "--resource", "users/u-1",
			"--limit", "10", "--cursor", "abc",
		}, url.Values{
			"since": {"2026-12-01T00:00:00Z"}, "user": {"u-1"}, "resource": {"users/u-1"},
			"limit": {"10"}, "cursor": {"abc"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, srv, ca := startFakeService(t)
			args := append(append([]string{"audit", "list"}, tt.args...), connFlags(srv, ca)...)
			stdout, stderr, exit := runFleetctl(t, nil, args...)
			if exit != 0 {
				t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			reqs := svc.received()
			if len(reqs) != 1 {
				t.Fatalf("fleet service got %d requests, want 1", len(reqs))
			}
			if got := reqs[0].URL.Query(); got.Encode() != tt.want.Encode() {
				t.Errorf("query = %q, want %q", got.Encode(), tt.want.Encode())
			}
		})
	}
}

func TestClientMistakeIsAUsageErrorAndCallsNoService(t *testing.T) {
	t.Parallel()
	svc, srv, ca := startFakeService(t)

	tests := []struct {
		name string
		args []string
	}{
		{"flag value of the wrong kind", append([]string{"audit", "list", "--limit", "abc"}, connFlags(srv, ca)...)},
		{"no credential anywhere", []string{"ca", "show"}},
		{"unknown flag", append([]string{"audit", "list", "--nosuchflag"}, connFlags(srv, ca)...)},
		{"unexpected argument", append([]string{"ca", "show", "extra"}, connFlags(srv, ca)...)},
		{"an argument of status, which takes none", append([]string{"status", "now"}, connFlags(srv, ca)...)},
		{"unknown command", append([]string{"nosuchcommand"}, connFlags(srv, ca)...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, exit := runFleetctl(t, nil, tt.args...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.ErrorType != "usage" || env.Error.Code != 2 {
				t.Errorf("error = {code %d, error_type %q}, want {code 2, error_type \"usage\"}",
					env.Error.Code, env.Error.ErrorType)
			}
			if env.Error.Message == "" {
				t.Errorf("message is empty: %s", stdout)
			}
		})
	}
	if n := len(svc.received()); n != 0 {
		t.Errorf("fleet service got %d requests, want 0", n)
	}
}

func TestClosedPortIsUnreachableAndExitsTwo(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	for _, command := range [][]string{{"ca", "show"}, {"audit", "list"}} {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			endpoint := closedPortURL(t)
			args := append(command, "--endpoint-url", endpoint, "--api-key", testAPIKey, "--ca-file", ca.pemFile)

			start := time.Now()
			stdout, stderr, exit := runFleetctl(t, nil, args...)
			if elapsed := time.Since(start); elapsed >= 30*time.Second {
				t.Errorf("returned after %s, want under 30s", elapsed)
			}
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.ErrorType != "unreachable" {
				t.Errorf("error_type = %q, want unreachable", env.Error.ErrorType)
			}
			if !strings.Contains(env.Error.Message, endpoint) {
				t.Errorf("message %q does not name the endpoint %s", env.Error.Message, endpoint)
			}
		})
	}
}

// slowHandshakeListener hands out connections that read nothing for delay
// after they are accepted, so that the server's side of the TLS handshake
// starts only once delay has passed.
type slowHandshakeListener struct {
	net.Listener
	delay time.Duration
}

func (l *slowHandshakeListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &slowFirstReadConn{Conn: c, delay: l.delay}, nil
}

// slowFirstReadConn sleeps for delay before its first read.
type slowFirstReadConn struct {
	net.Conn
	delay time.Duration
	once  sync.Once
}

func (c *slowFirstReadConn) Read(p []byte) (int, error) {
	c.once.Do(func() { time.Sleep(c.delay) })
	return c.Conn.Read(p)
}

func TestTLSHandshakeSlowerThanTenSecondsIsWaitedForWithinTheRequestsBound(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	srv := httptest.NewUnstartedServer(&fakeService{})
	srv.Listener = &slowHandshakeListener{Listener: srv.Listener, delay: 12 * time.Second}
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{ca.serverCert(t)}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	start := time.Now()
	stdout, stderr, exit := runFleetctl(t, nil, append([]string{"ca", "show"}, connFlags(srv, ca)...)...)
	elapsed := time.Since(start)
	if exit != 0 {
		t.Fatalf("exit = %d after %s, want 0 once the handshake ends; stdout: %s stderr: %s", exit, elapsed, stdout, stderr)
	}
	if elapsed >= 30*time.Second {
		t.Errorf("returned after %s, want under the request's 30 s", elapsed)
	}
	if !strings.Contains(stdout, `"certificates"`) {
		t.Errorf("stdout = %s, want the fleet service's CA answer", stdout)
	}
}

func TestServerUnderAnotherCAGetsNoRequestAndNoCredential(t *testing.T) {
	t.Parallel()
	for _, command := range [][]string{{"ca", "show"}, {"audit", "list"}} {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			svc, srv, _ := startFakeService(t)
			otherCA := newTestCA(t)
			args := append(command, "--endpoint-url", srv.URL, "--api-key", testAPIKey, "--ca-file", otherCA.pemFile)

			stdout, stderr, exit := runFleetctl(t, nil, args...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.ErrorType != "untrusted-certificate" {
				t.Errorf("error_type = %q, want untrusted-certificate", env.Error.ErrorType)
			}
			for _, r := range svc.received() {
				if auth := r.Header.Get("Authorization"); auth != "" {
					t.Errorf("server got a request carrying Authorization %q", auth)
				}
			}
		})
	}
}

func TestServerUnderAnotherCAWithASlowHandshakeIsStillAnUntrustedCertificate(t *testing.T) {
	t.Parallel()
	for _, command := range [][]string{{"ca", "show"}, {"audit", "list"}} {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewUnstartedServer(&fakeService{})
			srv.Listener = &slowHandshakeListener{Listener: srv.Listener, delay: 12 * time.Second}
			srv.TLS = &tls.Config{Certificates: []tls.Certificate{newTestCA(t).serverCert(t)}}
			srv.StartTLS()
			t.Cleanup(srv.Close)
			otherCA := newTestCA(t)
			args := append(command, "--endpoint-url", srv.URL, "--api-key", testAPIKey, "--ca-file", otherCA.pemFile)

			stdout, stderr, exit := runFleetctl(t, nil, args...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.ErrorType != "untrusted-certificate" {
				t.Errorf("error_type = %q, want untrusted-certificate; message: %s", env.Error.ErrorType, env.Error.Message)
			}
		})
	}
}

func TestAnswerThatIsNotAnEnvelopeOrNotJSONIsTheServicesFault(t *testing.T) {
	t.Parallel()
	answers := []struct {
		name     string
		status   int
		body     string
		wantCode int
	}{
		{"error without an envelope", http.StatusBadGateway, "", http.StatusBadGateway},
		{"error with a body that is not JSON", http.StatusInternalServerError, "<html>oops</html>", http.StatusInternalServerError},
		{"success that is not JSON", http.StatusOK, "<html>hello</html>", http.StatusOK},
	}
	for _, a := range answers {
		t.Run(a.name, func(t *testing.T) {
			ca := newTestCA(t)
			srv := startTLSServer(t, ca, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(a.status)
				_, _ = io.WriteString(w, a.body)
			}))
			stdout, stderr, exit := runFleetctl(t, nil, append([]string{"ca", "show"}, connFlags(srv, ca)...)...)
			if exit != 1 {
				t.Errorf("exit = %d, want 1; stderr: %s", exit, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil || env.Error.Code != a.wantCode || env.Error.ErrorType != "internal" {
				t.Errorf("stdout = %s, want an envelope with code %d and error_type internal", stdout, a.wantCode)
			}
		})
	}
}
