package main

import (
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
	"github.com/txsvc/fleetctl/internal/audit"
	"github.com/txsvc/fleetctl/internal/fleetd"
)

// startFleetService runs the fleet service in this process on a fresh database
// after its first start, with no identity provider configured, and returns its
// URL and the admin token. It is stopped when the test ends.
func startFleetService(t *testing.T) (endpointURL, adminToken string, srv *fleetd.Server) {
	t.Helper()
	logrus.SetOutput(io.Discard)
	dir := t.TempDir()
	// apikit's configuration directory: no config.toml, so no identity provider.
	t.Setenv("XDG_CONFIG_HOME", dir)
	dbPath := filepath.Join(dir, "fleetd.db")

	token, err := fleetd.Bootstrap(fleetd.Options{DBPath: dbPath, AdminEmail: "admin@example.invalid"})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	srv, err = fleetd.New(fleetd.Options{DBPath: dbPath, Addr: "127.0.0.1:0"})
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
	return "http://" + srv.Addr(), token, srv
}

func TestAdminGivesAnAgentATokenAndTheAuditLogShowsWhoDidWhat(t *testing.T) {
	endpoint, adminToken, srv := startFleetService(t)
	as := func(token string) []string {
		return []string{"--endpoint-url", endpoint, "--api-key", token}
	}

	stdout, stderr, exit := runFleetctl(t, nil, append([]string{"admin", "users", "create",
		"--username", "agent-1", "--email", "agent-1@example.invalid"}, as(adminToken)...)...)
	if exit != 0 {
		t.Fatalf("admin users create: exit %d, want 0; stdout %s; stderr %s", exit, stdout, stderr)
	}
	var user struct {
		ID       string `json:"id"`
		Provider string `json:"provider"`
	}
	decodeOneJSON(t, stdout, &user)
	if user.ID == "" || user.Provider != "local" {
		t.Fatalf("admin users create printed %s, want a user with provider local", stdout)
	}

	stdout, stderr, exit = runFleetctl(t, nil, append([]string{"admin", "tokens", "create", "agent-1",
		"--name", "ci", "--permissions", "audit:read"}, as(adminToken)...)...)
	if exit != 0 {
		t.Fatalf("admin tokens create: exit %d, want 0; stdout %s; stderr %s", exit, stdout, stderr)
	}
	var created struct {
		Token   string `json:"token"`
		TokenID string `json:"token_id"`
	}
	decodeOneJSON(t, stdout, &created)
	if created.Token == "" {
		t.Fatalf("admin tokens create printed no token: %s", stdout)
	}

	stdout, stderr, exit = runFleetctl(t, nil, append([]string{"audit", "list", "--resource", "users"}, as(created.Token)...)...)
	if exit != 0 {
		t.Fatalf("audit list: exit %d, want 0; stdout %s; stderr %s", exit, stdout, stderr)
	}
	var listed struct {
		Items []struct {
			User       string `json:"user"`
			Credential struct {
				Kind string `json:"kind"`
			} `json:"credential"`
			Action   string `json:"action"`
			Resource string `json:"resource"`
		} `json:"items"`
	}
	decodeOneJSON(t, stdout, &listed)
	if len(listed.Items) != 2 {
		t.Fatalf("audit list printed %d entries, want 2: %s", len(listed.Items), stdout)
	}
	// Newest first: the token creation, then the user creation.
	wantActions := []string{"POST /api/v1/users/:id/tokens", "POST /api/v1/users"}
	for i, e := range listed.Items {
		if e.User != "admin-token" || e.Credential.Kind != "admin_token" {
			t.Errorf("entry %d: user %q, credential kind %q; want admin-token, admin_token", i, e.User, e.Credential.Kind)
		}
		if e.Action != wantActions[i] {
			t.Errorf("entry %d: action %q, want %q", i, e.Action, wantActions[i])
		}
	}

	stdout, stderr, exit = runFleetctl(t, nil, append([]string{"admin", "users", "create",
		"--username", "agent-2", "--email", "agent-2@example.invalid"}, as(created.Token)...)...)
	if exit != 1 {
		t.Fatalf("admin users create with the agent's token: exit %d, want 1; stdout %s; stderr %s", exit, stdout, stderr)
	}
	// admin users create is apikit's command, unchanged: it prints apikit's
	// envelope, code and message, and drops the error_type of the answer.
	var refused errorEnvelope
	decodeOneJSON(t, stdout, &refused)
	if refused.Error == nil || refused.Error.Code != http.StatusForbidden || refused.Error.Message != "forbidden" {
		t.Errorf("admin users create with the agent's token printed %s, want code 403 and message forbidden", stdout)
	}
	// The fleet service's answer to the same request carries the error_type.
	status, answer := postJSON(t, endpoint+"/api/v1/users", created.Token,
		`{"username":"agent-3","email":"agent-3@example.invalid"}`)
	var served errorEnvelope
	if err := json.Unmarshal(answer, &served); err != nil || status != http.StatusForbidden ||
		served.Error == nil || served.Error.ErrorType != "forbidden" {
		t.Errorf("POST /api/v1/users with the agent's token answered %d %s, want 403 with error_type forbidden", status, answer)
	}

	page, err := srv.AuditLog().List(context.Background(), audit.Filter{Limit: audit.MaxLimit})
	if err != nil {
		t.Fatalf("list the audit log: %v", err)
	}
	if len(page.Items) != 2 {
		t.Errorf("the audit log holds %d entries after audit list and the refusals, want 2", len(page.Items))
	}
}

// postJSON sends body to url with a bearer token and returns the status and
// the answer.
func postJSON(t *testing.T, url, token, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	return resp.StatusCode, raw
}
