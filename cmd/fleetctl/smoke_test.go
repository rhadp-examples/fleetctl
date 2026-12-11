package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/audit"
	"github.com/txsvc/fleetctl/internal/fleetd"
	"github.com/txsvc/fleetctl/internal/testutil"
)

// startFleetService runs the fleet service in this process on a fresh database
// after its first start, with no identity provider configured, and returns its
// URL and the admin token. It is stopped when the test ends. It sets
// XDG_CONFIG_HOME, so the tests that use it do not run in parallel.
// internal/fleetd's own tests start the service with helpers of their own:
// they are in package fleetd, which cannot import a helper that imports it.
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
	testutil.DecodeOneJSON(t, stdout, &user)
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
	testutil.DecodeOneJSON(t, stdout, &created)
	if created.Token == "" {
		t.Fatalf("admin tokens create printed no token: %s", stdout)
	}
	// The token is the agent's, and no later answer shows it again.
	info, err := apikit.ValidateCredential(context.Background(), srv.DB(), created.Token)
	if err != nil || info.CredentialType != "pat" || info.UserID != user.ID {
		t.Errorf("the agent's token authenticates as %+v (%v), want a pat of user %s", info, err, user.ID)
	}
	status, answer := send(t, http.MethodGet, endpoint+"/api/v1/users/"+user.ID+"/tokens", adminToken, "")
	if status != http.StatusOK || strings.Contains(string(answer), created.Token) {
		t.Errorf("the token list answered %d and shows the plaintext token: %s", status, answer)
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
	testutil.DecodeOneJSON(t, stdout, &listed)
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
	testutil.DecodeOneJSON(t, stdout, &refused)
	if refused.Error == nil || refused.Error.Code != http.StatusForbidden || refused.Error.Message != "forbidden" {
		t.Errorf("admin users create with the agent's token printed %s, want code 403 and message forbidden", stdout)
	}
	// The fleet service's answer to the same request carries the error_type.
	status, answer = send(t, http.MethodPost, endpoint+"/api/v1/users", created.Token,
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

// send sends a request with a bearer token and a JSON body (none when empty),
// and returns the status and the answer.
func send(t *testing.T, method, url, token, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	return resp.StatusCode, raw
}

func TestOperatorDefinesADeviceTypeAndAReleaseAndMakesItTheDefault(t *testing.T) {
	endpoint, adminToken, _ := startFleetService(t)
	as := []string{"--endpoint-url", endpoint, "--api-key", adminToken}
	run := func(want int, args ...string) string {
		t.Helper()
		stdout, stderr, exit := runFleetctl(t, nil, append(args, as...)...)
		if exit != want {
			t.Fatalf("%s: exit %d, want %d; stdout %s; stderr %s", strings.Join(args, " "), exit, want, stdout, stderr)
		}
		return stdout
	}
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		return path
	}
	digest := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }

	typeFile := write("demo-a.json", `{"name":"demo-a","os_image_repository":"quay.io/example/demo-os","architecture":"aarch64"}`)
	releaseFile := write("r1.json", `{"name":"r1","device_type":"demo-a","os_image_digest":"`+digest("a")+`",
		"apps":[{"name":"ticker","class":"independent","image":"quay.io/example/ticker@`+digest("b")+`","activation":"restart"}]}`)

	var created struct {
		Name           string  `json:"name"`
		DefaultRelease *string `json:"default_release"`
	}
	testutil.DecodeOneJSON(t, run(0, "device-type", "create", typeFile), &created)
	if created.Name != "demo-a" || created.DefaultRelease != nil {
		t.Errorf("device-type create printed %+v, want demo-a without a default release", created)
	}
	var release struct {
		Name       string `json:"name"`
		DeviceType string `json:"device_type"`
	}
	testutil.DecodeOneJSON(t, run(0, "release", "create", releaseFile), &release)
	if release.Name != "r1" || release.DeviceType != "demo-a" {
		t.Errorf("release create printed %+v, want r1 of demo-a", release)
	}

	run(0, "device-type", "set", "demo-a", "--default-release", "r1")
	var shown struct {
		DefaultRelease *string `json:"default_release"`
	}
	testutil.DecodeOneJSON(t, run(0, "device-type", "show", "demo-a"), &shown)
	if shown.DefaultRelease == nil || *shown.DefaultRelease != "r1" {
		t.Errorf("device-type show printed default_release %v, want r1", shown.DefaultRelease)
	}

	var refused errorEnvelope
	testutil.DecodeOneJSON(t, run(1, "release", "delete", "r1", "--confirm"), &refused)
	if refused.Error == nil || refused.Error.ErrorType != "in-use" || !strings.Contains(refused.Error.Message, "demo-a") {
		t.Errorf("release delete printed %+v, want error_type in-use naming demo-a", refused.Error)
	}
	testutil.DecodeOneJSON(t, run(0, "release", "show", "r1"), &release)
	if release.Name != "r1" {
		t.Errorf("release show after the refused delete printed %+v, want r1", release)
	}

	var listed struct {
		Items []struct {
			Action   string `json:"action"`
			Resource string `json:"resource"`
		} `json:"items"`
	}
	testutil.DecodeOneJSON(t, run(0, "audit", "list", "--resource", "device-types/demo-a"), &listed)
	actions := map[string]bool{}
	for _, e := range listed.Items {
		actions[e.Action] = true
	}
	for _, want := range []string{"device-type.create", "device-type.set"} {
		if !actions[want] {
			t.Errorf("audit list --resource device-types/demo-a lacks %s: %+v", want, listed.Items)
		}
	}
}
