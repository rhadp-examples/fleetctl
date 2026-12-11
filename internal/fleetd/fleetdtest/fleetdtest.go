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
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/fleetd"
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
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	dbPath := filepath.Join(dir, "fleetd.db")

	token, err := fleetd.Bootstrap(fleetd.Options{DBPath: dbPath, AdminEmail: "admin@example.invalid"})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	srv, err := fleetd.New(fleetd.Options{DBPath: dbPath, Addr: "127.0.0.1:0"})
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
	t.Cleanup(func() {
		once.Do(func() {
			_ = srv.Shutdown(context.Background())
			if err := <-errc; err != nil {
				t.Errorf("Start: %v", err)
			}
		})
	})
	return &Service{Server: srv, URL: "http://" + srv.Addr(), AdminToken: token}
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
