package fleetd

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

	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
)

// The tests of this package run one at a time: apikit reads its
// configuration directory, where its first start writes the admin token, from
// XDG_CONFIG_HOME, which each test sets with t.Setenv.
func TestMain(m *testing.M) {
	// apikit logs every request as JSON on stderr; the tests read answers, not logs.
	logrus.SetOutput(io.Discard)
	m.Run()
}

// testServer is a fleet service started for one test on a database that went
// through apikit's first start.
type testServer struct {
	srv        *Server
	url        string
	adminToken string
	dbPath     string
	stop       func()
}

// newTestServer bootstraps a fresh database in a temporary directory, which is
// also apikit's configuration directory, and starts the fleet service on a free
// loopback port. Each setup runs on the server before it starts, to add test
// routes. The server is stopped when the test ends.
func newTestServer(t *testing.T, setup ...func(*Server)) *testServer {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	dbPath := filepath.Join(dir, "fleetd.db")

	token, err := Bootstrap(Options{DBPath: dbPath, AdminEmail: "admin@example.com"})
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	ts := startServer(t, dbPath, setup...)
	ts.adminToken = token
	return ts
}

// startServer starts the fleet service on the database at dbPath and a free
// loopback port, and waits until it listens. Each setup runs on the server
// before it starts. stop shuts it down and waits for Start to return; it runs
// at the end of the test too.
func startServer(t *testing.T, dbPath string, setup ...func(*Server)) *testServer {
	t.Helper()
	srv, err := New(Options{DBPath: dbPath, Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, fn := range setup {
		fn(srv)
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
			t.Fatal("server did not listen within 10s")
		}
		time.Sleep(10 * time.Millisecond)
	}

	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = srv.Shutdown(context.Background())
			if err := <-errc; err != nil {
				t.Errorf("Start: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return &testServer{srv: srv, url: "http://" + srv.Addr(), dbPath: dbPath, stop: stop}
}

// do sends one request with an optional bearer token and JSON body, and
// returns the status and the body.
func do(t *testing.T, method, url, token string, body any) (int, []byte) {
	t.Helper()
	status, _, raw := send(t, method, url, token, body)
	return status, raw
}

// send is do that also returns the answer's headers.
func send(t *testing.T, method, url, token string, body any) (int, http.Header, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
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
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, resp.Header, raw
}

// decode parses a JSON body into v.
func decode(t *testing.T, raw []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
}

// errorBody is the error envelope every refusal of the fleet service carries.
type errorBody struct {
	Error struct {
		Code      int    `json:"code"`
		Message   string `json:"message"`
		ErrorType string `json:"error_type"`
	} `json:"error"`
}

// createLocalUser creates a user without an identity provider, with the admin
// token, and returns its id.
func (ts *testServer) createLocalUser(t *testing.T, username string) string {
	t.Helper()
	status, raw := do(t, http.MethodPost, ts.url+"/api/v1/users", ts.adminToken, map[string]string{
		"username": username,
		"email":    username + "@example.com",
	})
	if status != http.StatusCreated {
		t.Fatalf("create user %s: status %d: %s", username, status, raw)
	}
	var user struct {
		ID       string `json:"id"`
		Provider string `json:"provider"`
	}
	decode(t, raw, &user)
	if user.Provider != "local" {
		t.Fatalf("create user %s: provider %q, want local", username, user.Provider)
	}
	return user.ID
}

// createToken asks for a personal access token for userID with the admin token
// and returns the answer as it came.
func (ts *testServer) createToken(t *testing.T, userID string, permissions ...string) (int, []byte) {
	t.Helper()
	return do(t, http.MethodPost, ts.url+"/api/v1/users/"+userID+"/tokens", ts.adminToken, map[string]any{
		"name":        "agent-" + strings.ReplaceAll(strings.Join(permissions, "-"), ":", "-"),
		"permissions": permissions,
	})
}

// mustCreateToken creates a personal access token for userID and returns its
// plaintext.
func (ts *testServer) mustCreateToken(t *testing.T, userID string, permissions ...string) string {
	t.Helper()
	status, raw := ts.createToken(t, userID, permissions...)
	if status != http.StatusCreated {
		t.Fatalf("create token %v: status %d: %s", permissions, status, raw)
	}
	var tok struct {
		Token string `json:"token"`
	}
	decode(t, raw, &tok)
	return tok.Token
}

// mustCreateAPIKey gives userID an API key, as apikit's login does, through
// the database handle, and returns its plaintext.
func (ts *testServer) mustCreateAPIKey(t *testing.T, userID string) string {
	t.Helper()
	key, _ := ts.mustCreateAPIKeyWithID(t, userID)
	return key
}

// mustCreateAPIKeyWithID is mustCreateAPIKey that also returns the key's id.
func (ts *testServer) mustCreateAPIKeyWithID(t *testing.T, userID string) (key, keyID string) {
	t.Helper()
	res, err := apikit.GenerateAPIKey(ts.srv.DB().SqlDB, userID, 0, ts.srv.Echo().Logger)
	if err != nil {
		t.Fatalf("create API key for %s: %v", userID, err)
	}
	return res.FullKey, res.KeyID
}

// userCount returns how many users the fleet service holds, as the admin sees
// it.
func (ts *testServer) userCount(t *testing.T) int {
	t.Helper()
	status, raw := do(t, http.MethodGet, ts.url+"/api/v1/users", ts.adminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list users: status %d: %s", status, raw)
	}
	var users []json.RawMessage
	decode(t, raw, &users)
	return len(users)
}

// tokenCount returns how many tokens userID holds, as the admin sees it.
func (ts *testServer) tokenCount(t *testing.T, userID string) int {
	t.Helper()
	status, raw := do(t, http.MethodGet, ts.url+"/api/v1/users/"+userID+"/tokens", ts.adminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list tokens: status %d: %s", status, raw)
	}
	var tokens []json.RawMessage
	decode(t, raw, &tokens)
	return len(tokens)
}
