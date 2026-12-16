package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/bootstrap"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/kube"
	"github.com/rhadp/fleetctl/internal/kube/kubetest"
	"github.com/rhadp/fleetctl/internal/pki"
)

// The fake API's namespace and service account token.
const (
	testNamespace           = "fleet-test"
	testServiceAccountToken = "sa-token-of-the-job"
)

// testSecretsPath is where the fake API keeps the namespace's Secrets.
const testSecretsPath = "/api/v1/namespaces/" + testNamespace + "/secrets"

// secretsAPI is a Kubernetes API that stores the Secrets of one namespace.
// Its POSTs can be made to fail.
type secretsAPI struct {
	srv *httptest.Server

	mu      sync.Mutex
	secrets map[string]map[string]any
	// postStatus, when not 0, is what every POST is answered.
	postStatus int
	// hangPost makes every POST wait until the client gives up.
	hangPost bool
}

func newSecretsAPI(t *testing.T) *secretsAPI {
	t.Helper()
	api := &secretsAPI{secrets: map[string]map[string]any{}}
	api.srv = httptest.NewTLSServer(http.HandlerFunc(api.serve))
	t.Cleanup(api.srv.Close)
	return api
}

func (a *secretsAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer "+testServiceAccountToken {
		kubetest.WriteStatus(w, http.StatusUnauthorized, "Unauthorized", "Unauthorized")
		return
	}
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, testSecretsPath+"/"):
		name := strings.TrimPrefix(r.URL.Path, testSecretsPath+"/")
		secret, ok := a.secrets[name]
		if !ok {
			kubetest.WriteStatus(w, http.StatusNotFound, "NotFound", `secrets "`+name+`" not found`)
			return
		}
		kubetest.WriteJSON(w, http.StatusOK, secret)
	case r.Method == http.MethodPost && r.URL.Path == testSecretsPath:
		if a.hangPost {
			// The server sees the client go only once the body was read.
			_, _ = io.Copy(io.Discard, r.Body)
			a.mu.Unlock()
			<-r.Context().Done()
			a.mu.Lock()
			return
		}
		if a.postStatus != 0 {
			kubetest.WriteStatus(w, a.postStatus, "Forbidden", `secrets is forbidden: User "system:serviceaccount:`+testNamespace+`:fleetd-bootstrap" cannot create resource "secrets"`)
			return
		}
		var secret map[string]any
		if err := json.NewDecoder(r.Body).Decode(&secret); err != nil {
			kubetest.WriteStatus(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		name, _ := secret["metadata"].(map[string]any)["name"].(string)
		a.secrets[name] = secret
		kubetest.WriteJSON(w, http.StatusCreated, secret)
	default:
		kubetest.WriteStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method+" "+r.URL.Path)
	}
}

func (a *secretsAPI) setFailure(postStatus int, hang bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.postStatus, a.hangPost = postStatus, hang
}

func (a *secretsAPI) deleteSecret(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.secrets, name)
}

// adminToken is the token in the Secret fleetd-admin-token, "" without one.
func (a *secretsAPI) adminToken(t *testing.T) string {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	secret, ok := a.secrets[bootstrap.SecretName]
	if !ok {
		return ""
	}
	data, _ := secret["data"].(map[string]any)
	encoded, _ := data[bootstrap.SecretKey].(string)
	token, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(token) == 0 {
		t.Fatalf("Secret key %s = %q: not a base64 token (%v)", bootstrap.SecretKey, encoded, err)
	}
	return string(token)
}

// bootstrapJob is what a run of `fleetd bootstrap` finds in its pod: the
// volume, a fake Kubernetes API and the service account for it.
type bootstrapJob struct {
	volume string
	api    *secretsAPI
}

func (j *bootstrapJob) tokenFile() string { return filepath.Join(j.volume, "admin_token") }

// newBootstrapJob makes an empty volume and a fake API, sets ADMIN_EMAIL, and
// has `fleetd bootstrap` reach that API, each request bounded to timeout.
func newBootstrapJob(t *testing.T, timeout time.Duration) *bootstrapJob {
	t.Helper()
	api := newSecretsAPI(t)
	volume := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", volume)
	t.Setenv("FLEETD_DB", "")
	t.Setenv("ADMIN_EMAIL", "admin@example.invalid")
	pod := bootstrapKube
	t.Cleanup(func() { bootstrapKube = pod })
	bootstrapKube = kube.Config{
		ServiceAccountDir: kubetest.ServiceAccountDir(t, api.srv, testNamespace, testServiceAccountToken),
		Host:              strings.TrimPrefix(api.srv.URL, "https://"),
		Timeout:           timeout,
	}
	return &bootstrapJob{volume: volume, api: api}
}

// run runs the command `fleetd bootstrap` once, as main does, and returns
// its exit code and what it wrote to stdout and stderr.
func (j *bootstrapJob) run(t *testing.T, args ...string) (exit int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	args = append([]string{"bootstrap", "--db", filepath.Join(j.volume, "fleetd.db")}, args...)
	exit = run(args, &out, &errOut)
	return exit, out.String(), errOut.String()
}

// assertFailed fails the test unless a run ended with exit code 1 and an
// error on stderr, after the command's name, that says every one of want.
func assertFailed(t *testing.T, exit int, stderr string, want ...string) {
	t.Helper()
	if exit != 1 {
		t.Errorf("exit code = %d, want 1; stderr: %s", exit, stderr)
	}
	if !strings.Contains(stderr, "fleetd bootstrap: ") {
		t.Errorf("stderr %q does not name the command", stderr)
	}
	for _, w := range want {
		if !strings.Contains(stderr, w) {
			t.Errorf("stderr %q does not say %q", stderr, w)
		}
	}
}

func TestBootstrapCommandExitsZeroOnceTheSecretHoldsTheAdminToken(t *testing.T) {
	j := newBootstrapJob(t, time.Second)

	exit, stdout, stderr := j.run(t)

	if exit != 0 {
		t.Fatalf("exit code = %d, want 0; stderr: %s", exit, stderr)
	}
	token := j.api.adminToken(t)
	if token == "" {
		t.Fatalf("no Secret %s at the API after exit 0", bootstrap.SecretName)
	}
	if strings.Contains(stdout+stderr, token) {
		t.Errorf("the output shows the admin token: %s%s", stdout, stderr)
	}
}

func TestBootstrapCommandExitsZeroWhenTheSecretExists(t *testing.T) {
	j := newBootstrapJob(t, time.Second)
	if exit, _, stderr := j.run(t); exit != 0 {
		t.Fatalf("first bootstrap: exit code = %d; stderr: %s", exit, stderr)
	}
	token := j.api.adminToken(t)

	for i := range 2 {
		exit, stdout, stderr := j.run(t)
		if exit != 0 {
			t.Errorf("bootstrap %d with the Secret present: exit code = %d, want 0; stderr: %s", i+1, exit, stderr)
		}
		if !strings.Contains(stderr, "nothing to do") {
			t.Errorf("bootstrap %d with the Secret present: stderr %q does not say that there was nothing to do", i+1, stderr)
		}
		if strings.Contains(stdout+stderr, token) {
			t.Errorf("the output shows the admin token: %s%s", stdout, stderr)
		}
	}
	if got := j.api.adminToken(t); got != token {
		t.Error("the Secret's token changed")
	}
}

func TestBootstrapCommandExitsOneAndSaysTheSecretIsMissingAfterTheFirstStart(t *testing.T) {
	j := newBootstrapJob(t, time.Second)
	if exit, _, stderr := j.run(t); exit != 0 {
		t.Fatalf("first bootstrap: exit code = %d; stderr: %s", exit, stderr)
	}
	j.api.deleteSecret(bootstrap.SecretName)

	exit, _, stderr := j.run(t)

	assertFailed(t, exit, stderr, "first start", bootstrap.SecretName, "missing")
	if j.api.adminToken(t) != "" {
		t.Error("a Secret was written")
	}
}

func TestBootstrapCommandExitsOneAndNamesAdminEmailWithoutOne(t *testing.T) {
	j := newBootstrapJob(t, time.Second)
	t.Setenv("ADMIN_EMAIL", "")

	exit, _, stderr := j.run(t)

	assertFailed(t, exit, stderr, "ADMIN_EMAIL")
	if j.api.adminToken(t) != "" {
		t.Error("a Secret was written")
	}
}

func TestBootstrapCommandExitsOneWhenTheSecretCannotBeStoredAndZeroOnTheNextRun(t *testing.T) {
	for _, tc := range []struct {
		name       string
		postStatus int
		hang       bool
		want       string
	}{
		{name: "the API answers 403", postStatus: http.StatusForbidden, want: "403"},
		{name: "the API does not answer", hang: true, want: "did not answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newBootstrapJob(t, 200*time.Millisecond)
			j.api.setFailure(tc.postStatus, tc.hang)

			exit, stdout, stderr := j.run(t)

			assertFailed(t, exit, stderr, tc.want, bootstrap.SecretName)
			raw, err := os.ReadFile(j.tokenFile())
			if err != nil || len(bytes.TrimSpace(raw)) == 0 {
				t.Fatalf("the token file after the failure: %v (%d bytes)", err, len(raw))
			}
			kept := strings.TrimSpace(string(raw))
			if strings.Contains(stdout+stderr, kept) {
				t.Errorf("the output shows the admin token: %s%s", stdout, stderr)
			}

			j.api.setFailure(0, false)
			exit, stdout, stderr = j.run(t)
			if exit != 0 {
				t.Fatalf("bootstrap with the API working: exit code = %d, want 0; stderr: %s", exit, stderr)
			}
			if got := j.api.adminToken(t); got != kept {
				t.Error("the Secret does not hold the token the first run made")
			}
			if strings.Contains(stdout+stderr, kept) {
				t.Errorf("the output shows the admin token: %s%s", stdout, stderr)
			}
			if _, err := os.Stat(j.tokenFile()); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the token file %s is still there: %v", j.tokenFile(), err)
			}
		})
	}
}

func TestBootstrapCommandExitsTwoOnAMisusedFlag(t *testing.T) {
	j := newBootstrapJob(t, time.Second)

	for _, args := range [][]string{{"--no-such-flag"}, {"stray"}} {
		exit, _, stderr := j.run(t, args...)
		if exit != 2 {
			t.Errorf("fleetd bootstrap %v: exit code = %d, want 2; stderr: %s", args, exit, stderr)
		}
		if stderr == "" {
			t.Errorf("fleetd bootstrap %v: nothing on stderr", args)
		}
	}
	if j.api.adminToken(t) != "" {
		t.Error("a Secret was written")
	}
}

// The settings `fleetd broker` reads.
const (
	brokerAddrSetting = "FLEETD_BROKER_ADDR"
	brokerCertSetting = "FLEETD_BROKER_CERT_FILE"
	brokerKeySetting  = "FLEETD_BROKER_KEY_FILE"
	brokerCASetting   = "FLEETD_CA_CERT_FILE"
)

// brokerSettings makes a CA and a server certificate for 127.0.0.1, sets the
// settings of `fleetd broker` to them and to a free port on 127.0.0.1, and
// returns the CA and the address.
func brokerSettings(t *testing.T) (ca *pki.KeyPair, addr string) {
	t.Helper()
	ca, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	server, err := pki.NewServerCert(ca, time.Now(), nil, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("NewServerCert: %v", err)
	}
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.crt")
	if err := ca.Write(caFile, filepath.Join(dir, "ca.key")); err != nil {
		t.Fatalf("write the CA: %v", err)
	}
	certFile, keyFile := filepath.Join(dir, "broker.crt"), filepath.Join(dir, "broker.key")
	if err := server.Write(certFile, keyFile); err != nil {
		t.Fatalf("write the server certificate: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	addr = ln.Addr().String()
	ln.Close()

	t.Setenv(brokerAddrSetting, addr)
	t.Setenv(brokerCertSetting, certFile)
	t.Setenv(brokerKeySetting, keyFile)
	t.Setenv(brokerCASetting, caFile)
	return ca, addr
}

// lockedBuffer is a buffer a command writes to while the test reads it.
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

// commandRun is a run of a fleetd subcommand that serves until it is
// stopped, such as `fleetd broker`, in a goroutine of the test.
type commandRun struct {
	command string
	stderr  *lockedBuffer
	exit    chan int
}

// startCommand runs `fleetd <command>` with args.
func startCommand(command string, args ...string) *commandRun {
	r := &commandRun{command: command, stderr: &lockedBuffer{}, exit: make(chan int, 1)}
	go func() { r.exit <- run(append([]string{command}, args...), io.Discard, r.stderr) }()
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
		t.Fatalf("fleetd %s is still running after %s; stderr: %s", r.command, limit, r.stderr)
		return -1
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

func TestBrokerCommandRefusesToStartOnSettingsItCannotUse(t *testing.T) {
	empty := func(env string) func(t *testing.T, addr string) string {
		return func(t *testing.T, _ string) string {
			file := filepath.Join(t.TempDir(), "empty")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(env, file)
			return env
		}
	}
	unset := func(env string) func(t *testing.T, addr string) string {
		return func(t *testing.T, _ string) string {
			t.Setenv(env, "")
			return env
		}
	}
	for _, tc := range []struct {
		name string
		// change makes one setting unusable and returns what stderr must name.
		change   func(t *testing.T, addr string) string
		wantExit int
		// taken says that the test itself listens on the address.
		taken bool
	}{
		{name: "without the certificate file", change: unset(brokerCertSetting), wantExit: 2},
		{name: "without the key file", change: unset(brokerKeySetting), wantExit: 2},
		{name: "without the CA file", change: unset(brokerCASetting), wantExit: 2},
		{name: "an empty certificate file", change: empty(brokerCertSetting), wantExit: 1},
		{name: "an empty key file", change: empty(brokerKeySetting), wantExit: 1},
		{name: "an empty CA file", change: empty(brokerCASetting), wantExit: 1},
		{
			name: "a CA file that is not there",
			change: func(t *testing.T, _ string) string {
				t.Setenv(brokerCASetting, filepath.Join(t.TempDir(), "no-such-file"))
				return brokerCASetting
			},
			wantExit: 1,
		},
		{
			name: "a key that belongs to another certificate",
			change: func(t *testing.T, _ string) string {
				t.Setenv(brokerKeySetting, filepath.Join(filepath.Dir(os.Getenv(brokerCASetting)), "ca.key"))
				return brokerKeySetting
			},
			wantExit: 1,
		},
		{
			name: "a port that is taken",
			change: func(t *testing.T, addr string) string {
				ln, err := net.Listen("tcp", addr)
				if err != nil {
					t.Fatalf("take the port: %v", err)
				}
				t.Cleanup(func() { ln.Close() })
				return addr
			},
			wantExit: 1,
			taken:    true,
		},
		{
			name: "an address that is none",
			change: func(t *testing.T, _ string) string {
				t.Setenv(brokerAddrSetting, "no address")
				return "no address"
			},
			wantExit: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, addr := brokerSettings(t)
			want := tc.change(t, addr)

			r := startCommand("broker")
			exit := r.wait(t, 10*time.Second)
			stderr := r.stderr.String()

			if exit != tc.wantExit {
				t.Errorf("exit code = %d, want %d; stderr: %s", exit, tc.wantExit, stderr)
			}
			if !strings.HasPrefix(stderr, "fleetd broker: ") || !strings.Contains(stderr, want) {
				t.Errorf("stderr %q does not name the command and %s", stderr, want)
			}
			if strings.Count(stderr, "\n") != 1 || !strings.HasSuffix(stderr, "\n") {
				t.Errorf("stderr %q is not one line", stderr)
			}
			if !tc.taken && listensOn(addr) {
				t.Errorf("something listens on %s", addr)
			}
		})
	}
}

func TestBrokerCommandExitsTwoOnAMisusedFlag(t *testing.T) {
	_, addr := brokerSettings(t)

	for _, args := range [][]string{{"--no-such-flag"}, {"stray"}} {
		r := startCommand("broker", args...)
		if exit := r.wait(t, 10*time.Second); exit != 2 {
			t.Errorf("fleetd broker %v: exit code = %d, want 2; stderr: %s", args, exit, r.stderr)
		}
		if !strings.Contains(r.stderr.String(), strings.TrimLeft(args[0], "-")) {
			t.Errorf("fleetd broker %v: stderr %q does not name the argument", args, r.stderr)
		}
		if listensOn(addr) {
			t.Errorf("fleetd broker %v: something listens on %s", args, addr)
		}
	}
}

func TestBrokerCommandServesWithItsCertificateUntilSIGTERMAndExitsZero(t *testing.T) {
	ca, addr := brokerSettings(t)

	r := startCommand("broker")
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(r.stderr.String(), `"event":"listening"`) {
		select {
		case exit := <-r.exit:
			t.Fatalf("fleetd broker ended with exit code %d; stderr: %s", exit, r.stderr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("fleetd broker did not log that it listens; stderr: %s", r.stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(r.stderr.String(), addr) {
		t.Errorf("stderr %q does not name the address %s", r.stderr, addr)
	}

	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"})
	if err != nil {
		t.Errorf("TLS handshake with the broker under its CA: %v", err)
	} else {
		conn.Close()
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	if exit := r.wait(t, 10*time.Second); exit != 0 {
		t.Errorf("exit code after SIGTERM = %d, want 0; stderr: %s", exit, r.stderr)
	}
	if listensOn(addr) {
		t.Errorf("something still listens on %s", addr)
	}
	for _, line := range strings.Split(strings.TrimSpace(r.stderr.String()), "\n") {
		var object map[string]any
		if err := json.Unmarshal([]byte(line), &object); err != nil {
			t.Errorf("stderr line %q is not one JSON object: %v", line, err)
		}
	}
}

// The settings of the fleet service's connection to the broker.
const (
	brokerURLSetting        = "FLEETD_BROKER_URL"
	brokerClientCertSetting = "FLEETD_BROKER_CLIENT_CERT_FILE"
	brokerClientKeySetting  = "FLEETD_BROKER_CLIENT_KEY_FILE"
)

func TestServeRefusesToStartWithABrokerAndAClientCertificateItCannotRead(t *testing.T) {
	unset := func(*testing.T) string { return "" }
	empty := func(t *testing.T) string {
		file := filepath.Join(t.TempDir(), "empty")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	missing := func(t *testing.T) string { return filepath.Join(t.TempDir(), "no-such-file") }

	for _, tc := range []struct {
		name    string
		setting string
		// value is what the setting names in place of the file it needs.
		value func(*testing.T) string
	}{
		{"without the certificate file", brokerClientCertSetting, unset},
		{"an empty certificate file", brokerClientCertSetting, empty},
		{"a certificate file that is not there", brokerClientCertSetting, missing},
		{"without the key file", brokerClientKeySetting, unset},
		{"an empty key file", brokerClientKeySetting, empty},
		{"a key file that is not there", brokerClientKeySetting, missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A database after its first start, a CA and a client certificate
			// under it: with them the fleet service would serve, whether the
			// broker is there or not.
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			t.Setenv("FLEETD_DB", "")
			t.Setenv("FLEETD_ADDR", "")
			db := filepath.Join(dir, "fleetd.db")
			if _, err := fleetd.Bootstrap(fleetd.Options{DBPath: db, AdminEmail: "admin@example.invalid"}); err != nil {
				t.Fatalf("first start: %v", err)
			}
			ca, brokerAddr := brokerSettings(t)
			client, err := pki.NewClientCert(ca, time.Now(), "fleet-service")
			if err != nil {
				t.Fatalf("NewClientCert: %v", err)
			}
			certFile, keyFile := filepath.Join(dir, "fleet-service.crt"), filepath.Join(dir, "fleet-service.key")
			if err := client.Write(certFile, keyFile); err != nil {
				t.Fatalf("write the client certificate: %v", err)
			}
			t.Setenv(brokerURLSetting, "tls://"+brokerAddr)
			t.Setenv(brokerClientCertSetting, certFile)
			t.Setenv(brokerClientKeySetting, keyFile)
			t.Setenv(tc.setting, tc.value(t))

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("find a free port: %v", err)
			}
			addr := ln.Addr().String()
			ln.Close()

			r := startCommand("serve", "--addr", addr, "--db", db)
			var exit int
			select {
			case exit = <-r.exit:
			case <-time.After(5 * time.Second):
				t.Fatalf("fleetd serve is still running after 5s; listening on %s: %v; stderr: %s", addr, listensOn(addr), r.stderr)
			}
			stderr := r.stderr.String()
			if exit != 1 {
				t.Errorf("exit code = %d, want 1; stderr: %s", exit, stderr)
			}
			if !strings.HasPrefix(stderr, "fleetd serve: ") || !strings.Contains(stderr, tc.setting) {
				t.Errorf("stderr %q does not name the command and %s", stderr, tc.setting)
			}
			if strings.Count(stderr, "\n") != 1 || !strings.HasSuffix(stderr, "\n") {
				t.Errorf("stderr %q is not one line", stderr)
			}
			if listensOn(addr) {
				t.Errorf("something listens on %s", addr)
			}
		})
	}
}

func TestServeRefusesToStartWithAnOverlapLengthThatIsNoDuration(t *testing.T) {
	const setting = "FLEETD_CA_OVERLAP"
	for _, value := range []string{"30 days", "720", "-1h", "0s"} {
		t.Run(value, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			t.Setenv("FLEETD_DB", "")
			t.Setenv("FLEETD_ADDR", "")
			db := filepath.Join(dir, "fleetd.db")
			if _, err := fleetd.Bootstrap(fleetd.Options{DBPath: db, AdminEmail: "admin@example.invalid"}); err != nil {
				t.Fatalf("first start: %v", err)
			}
			t.Setenv(setting, value)

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("find a free port: %v", err)
			}
			addr := ln.Addr().String()
			ln.Close()

			r := startCommand("serve", "--addr", addr, "--db", db)
			var exit int
			select {
			case exit = <-r.exit:
			case <-time.After(5 * time.Second):
				t.Fatalf("fleetd serve is still running after 5s; listening on %s: %v; stderr: %s", addr, listensOn(addr), r.stderr)
			}
			stderr := r.stderr.String()
			if exit != 1 {
				t.Errorf("exit code = %d, want 1; stderr: %s", exit, stderr)
			}
			if !strings.HasPrefix(stderr, "fleetd serve: ") || !strings.Contains(stderr, setting) {
				t.Errorf("stderr %q does not name the command and %s", stderr, setting)
			}
			if strings.Count(stderr, "\n") != 1 || !strings.HasSuffix(stderr, "\n") {
				t.Errorf("stderr %q is not one line", stderr)
			}
			if listensOn(addr) {
				t.Errorf("something listens on %s", addr)
			}
		})
	}
}

func TestServeRefusesToStartWithRegistrySettingsItCannotUse(t *testing.T) {
	const public, credential = "FLEETD_REGISTRY_PUBLIC_URL", "FLEETD_REGISTRY_CREDENTIAL_URL"
	for _, tc := range []struct {
		name               string
		public, credential string
		// names is the variable at fault.
		names string
	}{
		{"the registry endpoint alone", "https://reg.example.com", "", credential},
		{"the credential endpoint alone", "", "https://cred.example.com", public},
		{"a registry endpoint without TLS", "http://reg.example.com", "https://cred.example.com", public},
		{"a registry endpoint with a path", "https://reg.example.com/path", "https://cred.example.com", public},
		{"a registry endpoint with a colon and no port", "https://reg.example.com:", "https://cred.example.com", public},
		{"a credential endpoint with a colon and no port", "https://reg.example.com", "https://cred.example.com:", credential},
		{"a credential endpoint that is no URL", "https://reg.example.com", "cred.example.com", credential},
		{"a credential endpoint with a user", "https://reg.example.com", "https://u@cred.example.com", credential},
		{"a credential endpoint with a query", "https://reg.example.com", "https://cred.example.com?x=1", credential},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			t.Setenv("FLEETD_DB", "")
			t.Setenv("FLEETD_ADDR", "")
			db := filepath.Join(dir, "fleetd.db")
			if _, err := fleetd.Bootstrap(fleetd.Options{DBPath: db, AdminEmail: "admin@example.invalid"}); err != nil {
				t.Fatalf("first start: %v", err)
			}
			t.Setenv(public, tc.public)
			t.Setenv(credential, tc.credential)

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("find a free port: %v", err)
			}
			addr := ln.Addr().String()
			ln.Close()

			r := startCommand("serve", "--addr", addr, "--db", db)
			var exit int
			select {
			case exit = <-r.exit:
			case <-time.After(5 * time.Second):
				t.Fatalf("fleetd serve is still running after 5s; listening on %s: %v; stderr: %s", addr, listensOn(addr), r.stderr)
			}
			stderr := r.stderr.String()
			if exit != 1 {
				t.Errorf("exit code = %d, want 1; stderr: %s", exit, stderr)
			}
			if !strings.HasPrefix(stderr, "fleetd serve: ") || !strings.Contains(stderr, tc.names) {
				t.Errorf("stderr %q does not name the command and %s", stderr, tc.names)
			}
			if strings.Count(stderr, "\n") != 1 || !strings.HasSuffix(stderr, "\n") {
				t.Errorf("stderr %q is not one line", stderr)
			}
			if listensOn(addr) {
				t.Errorf("something listens on %s", addr)
			}
		})
	}
}
