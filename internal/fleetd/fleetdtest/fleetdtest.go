// Package fleetdtest runs the real fleet service for the tests of packages
// whose routes it serves, and sends it requests as an operator would. Only
// tests import it.
//
// A test that starts the fleet service sets XDG_CONFIG_HOME, where apikit's
// first start writes the admin token, so it cannot run in parallel.
package fleetdtest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/enrollment"
	"github.com/txsvc/fleetctl/internal/fleetd"
	"github.com/txsvc/fleetctl/internal/pki"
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

	stop func(testing.TB)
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
	t.Setenv("XDG_CONFIG_HOME", dir)
	dbPath := filepath.Join(dir, "fleetd.db")

	token := cfg.AdminToken
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		token, err = fleetd.Bootstrap(fleetd.Options{DBPath: dbPath, AdminEmail: "admin@example.invalid"})
		if err != nil {
			t.Fatalf("first start: %v", err)
		}
	}
	srv, err := fleetd.New(fleetd.Options{
		DBPath: dbPath, Addr: "127.0.0.1:0", Now: cfg.Now, Signer: cfg.Signer, SignTimeout: cfg.SignTimeout,
		Extensions: cfg.Extensions, Commands: cfg.Commands,
	})
	if err != nil {
		t.Fatalf("fleetd.New: %v", err)
	}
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
	return &Service{Server: srv, URL: "http://" + srv.Addr(), AdminToken: token, Dir: dir, stop: stop}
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
// is Pending. When FLEETD_CA_CERT_FILE names no CA, it first gives the fleet
// service a CA of its own, in files of a temporary directory, for the rest of
// the test, so that an approval of the request with
// POST /api/v1/enrollments/<did>/approve adds the device.
func (s *Service) RequestEnrollmentWith(t testing.TB, token, did, deviceType string) {
	t.Helper()
	if os.Getenv(enrollment.CACertFileEnv) == "" {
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
