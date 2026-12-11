package fleetd

import (
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/txsvc/apikit"
)

func TestServeAnswersProbesAndAPIOverPlainHTTP(t *testing.T) {
	ts := newTestServer(t)

	status, raw := do(t, http.MethodGet, ts.url+"/healthz", "", nil)
	if status != http.StatusOK {
		t.Errorf("GET /healthz: status %d, want 200: %s", status, raw)
	}

	status, raw = do(t, http.MethodGet, ts.url+"/version", "", nil)
	if status != http.StatusOK {
		t.Errorf("GET /version: status %d, want 200: %s", status, raw)
	}
	var version struct {
		MountPoint string `json:"mount_point"`
	}
	decode(t, raw, &version)
	if version.MountPoint != "/api/v1" {
		t.Errorf("GET /version: mount_point %q, want /api/v1", version.MountPoint)
	}

	// The admin token belongs to no user, so its own profile may be missing;
	// either way the API under /api/v1 answers.
	status, raw = do(t, http.MethodGet, ts.url+"/api/v1/user", ts.adminToken, nil)
	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		var e errorBody
		decode(t, raw, &e)
		if e.Error.Code != http.StatusNotFound || e.Error.Message == "" {
			t.Errorf("GET /api/v1/user: 404 without the error envelope: %s", raw)
		}
	default:
		t.Errorf("GET /api/v1/user: status %d, want 200 or 404: %s", status, raw)
	}
}

func TestListenAddressIsLoopbackUnlessConfigured(t *testing.T) {
	tests := []struct {
		name    string
		addr    string
		envAddr string
		want    string
	}{
		{name: "nothing configured", want: "127.0.0.1:8080"},
		{name: "address from the environment", envAddr: "0.0.0.0:9090", want: "0.0.0.0:9090"},
		{name: "address option wins over the environment", addr: "127.0.0.1:7070", envAddr: "0.0.0.0:9090", want: "127.0.0.1:7070"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			t.Setenv("FLEETD_ADDR", tt.envAddr)
			// apikit's own configuration binds all interfaces; it does not
			// decide where the fleet service listens.
			cfg := "[server]\nbind = \"0.0.0.0\"\nport = 9999\n"
			if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}

			srv, err := New(Options{DBPath: filepath.Join(dir, "fleetd.db"), Addr: tt.addr})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer srv.Shutdown(t.Context())

			if got := srv.listenAddress(); got != tt.want {
				t.Errorf("listen address = %q, want %q", got, tt.want)
			}
		})
	}

	// Where it really binds, with apikit's configuration naming all
	// interfaces: the address option's loopback.
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("FLEETD_ADDR", "")
	cfg := "[server]\nbind = \"0.0.0.0\"\nport = 0\n"
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := startServer(t, filepath.Join(dir, "fleetd.db"))
	host, _, err := net.SplitHostPort(ts.srv.Addr())
	if err != nil || host != "127.0.0.1" {
		t.Errorf("the server bound %q, want an address on 127.0.0.1", ts.srv.Addr())
	}
}

func TestNewStopsAfterFirstStartWritesTheAdminToken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)

	srv, err := New(Options{DBPath: filepath.Join(dir, "fleetd.db"), AdminEmail: "admin@example.com"})
	if srv != nil {
		t.Errorf("New returned a server on the first start")
	}
	var done *BootstrapCompleteError
	if !errors.As(err, &done) || !errors.Is(err, apikit.ErrBootstrapComplete) {
		t.Fatalf("New: err %v, want the first start to be reported", err)
	}
	if done.TokenFile != filepath.Join(dir, "admin_token") {
		t.Errorf("TokenFile = %q, want %q", done.TokenFile, filepath.Join(dir, "admin_token"))
	}
	info, err := os.Stat(done.TokenFile)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("token file mode %v, want 0600", info.Mode().Perm())
	}
}

func TestReadyzAnswers200WhileDatabaseWritable(t *testing.T) {
	ts := newTestServer(t)

	status, raw := do(t, http.MethodGet, ts.url+"/readyz", "", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /readyz: status %d, want 200: %s", status, raw)
	}
	var health struct {
		Status string `json:"status"`
	}
	decode(t, raw, &health)
	if health.Status == "" {
		t.Errorf("GET /readyz: empty status in %s", raw)
	}
}

func TestReadyzAnswers503WhenDatabaseUnwritable(t *testing.T) {
	tests := []struct {
		name           string
		makeUnwritable func(t *testing.T, db *apikit.DB)
	}{
		{
			name: "database handle closed",
			makeUnwritable: func(t *testing.T, db *apikit.DB) {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// Reads still work on a query-only connection, so only a check
			// that writes notices.
			name: "database read-only",
			makeUnwritable: func(t *testing.T, db *apikit.DB) {
				db.SqlDB.SetMaxOpenConns(1)
				if _, err := db.SqlDB.Exec("PRAGMA query_only = ON"); err != nil {
					t.Fatal(err)
				}
				var n int
				if err := db.SqlDB.QueryRow("SELECT count(*) FROM users").Scan(&n); err != nil {
					t.Fatalf("read after making the database read-only: %v", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTestServer(t)
			if status, raw := do(t, http.MethodGet, ts.url+"/readyz", "", nil); status != http.StatusOK {
				t.Fatalf("GET /readyz before: status %d, want 200: %s", status, raw)
			}

			tt.makeUnwritable(t, ts.srv.DB())

			status, raw := do(t, http.MethodGet, ts.url+"/readyz", "", nil)
			if status != http.StatusServiceUnavailable {
				t.Errorf("GET /readyz: status %d, want 503: %s", status, raw)
			}
		})
	}
}

func TestUsersAndCredentialsSurviveRestart(t *testing.T) {
	ts := newTestServer(t)
	userID := ts.createLocalUser(t, "agent-one")
	pat := ts.mustCreateToken(t, userID, "users:read", "devices:read")

	ts.stop()
	restarted := startServer(t, ts.dbPath)

	status, raw := do(t, http.MethodGet, restarted.url+"/api/v1/users", ts.adminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list users after restart: status %d: %s", status, raw)
	}
	if !strings.Contains(string(raw), userID) {
		t.Errorf("list users after restart: user %s missing from %s", userID, raw)
	}

	status, raw = do(t, http.MethodGet, restarted.url+"/api/v1/user", pat, nil)
	if status != http.StatusOK {
		t.Fatalf("token after restart: status %d, want 200: %s", status, raw)
	}
	var me struct {
		ID string `json:"id"`
	}
	decode(t, raw, &me)
	if me.ID != userID {
		t.Errorf("token after restart authenticates as %q, want %q", me.ID, userID)
	}
}
