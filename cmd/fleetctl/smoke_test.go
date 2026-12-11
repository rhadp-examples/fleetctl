package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/audit"
	"github.com/txsvc/fleetctl/internal/fleetd"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/fleets"
	"github.com/txsvc/fleetctl/internal/testutil"
)

// startFleetService runs the fleet service in this process on a fresh database
// after its first start, with no identity provider configured
// (fleetdtest.Start), and returns its URL, the admin token and the server. It
// is stopped when the test ends. It sets XDG_CONFIG_HOME, so the tests that
// use it do not run in parallel.
func startFleetService(t *testing.T) (endpointURL, adminToken string, srv *fleetd.Server) {
	t.Helper()
	logrus.SetOutput(io.Discard)
	svc := fleetdtest.Start(t)
	return svc.URL, svc.AdminToken, svc.Server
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
	digest := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }

	typeFile := writeFile(t, "demo-a.json", `{"name":"demo-a","os_image_repository":"quay.io/example/demo-os","architecture":"aarch64"}`)
	releaseFile := writeFile(t, "r1.json", `{"name":"r1","device_type":"demo-a","os_image_digest":"`+digest("a")+`",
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

// createDemoCatalog creates, with run, the device type demo-a with the
// releases r1 and r2, whose app has a config file filled in from the
// device's labels region and site and the fleet's value interval, and r0,
// without apps, as the type's default release.
func createDemoCatalog(t *testing.T, run func(want int, args ...string) string) {
	t.Helper()
	digest := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	release := func(name, c, apps string) string {
		return writeFile(t, name+".json", `{"name":"`+name+`","device_type":"demo-a","os_image_digest":"`+digest(c)+`","apps":`+apps+`}`)
	}
	ticker := `[{"name":"ticker","class":"independent","image":"quay.io/example/ticker@` + digest("b") + `",
		"config_files":[{"path":"/etc/ticker.conf","content":"region={{ .labels.region }} site={{ .labels.site }} interval={{ .values.interval }}"}],
		"activation":"restart"}]`

	run(0, "device-type", "create", writeFile(t, "demo-a.json", `{"name":"demo-a","os_image_repository":"quay.io/example/demo-os","architecture":"aarch64"}`))
	run(0, "release", "create", release("r0", "0", `[]`))
	run(0, "release", "create", release("r1", "1", ticker))
	run(0, "release", "create", release("r2", "2", ticker))
	run(0, "device-type", "set", "demo-a", "--default-release", "r0")
}

// shownDevice is what device show prints of a device's fleet and desired
// state.
type shownDevice struct {
	Fleet   *string `json:"fleet"`
	Desired struct {
		Release *string `json:"release"`
		Apps    []struct {
			ConfigFiles []struct {
				Content string `json:"content"`
			} `json:"config_files"`
		} `json:"apps"`
	} `json:"desired"`
}

// config returns the content of the one config file of the one app of d's
// desired state, or "" when it has not exactly one.
func (d shownDevice) config() string {
	if len(d.Desired.Apps) != 1 || len(d.Desired.Apps[0].ConfigFiles) != 1 {
		return ""
	}
	return d.Desired.Apps[0].ConfigFiles[0].Content
}

func TestOperatorGivesAFleetAReleaseAndWaitsUntilEveryMemberIsTold(t *testing.T) {
	endpoint, adminToken, srv := startFleetService(t)
	as := []string{"--endpoint-url", endpoint, "--api-key", adminToken}
	run := func(want int, args ...string) string {
		t.Helper()
		stdout, stderr, exit := runFleetctl(t, nil, append(args, as...)...)
		if exit != want {
			t.Fatalf("%s: exit %d, want %d; stdout %s; stderr %s", strings.Join(args, " "), exit, want, stdout, stderr)
		}
		return stdout
	}
	createDemoCatalog(t, run)

	// Enrollment arrives with a later package: the devices are added through
	// the device store, as an approved enrollment will add them.
	const (
		overridden = "0000000000000000000000000000000a"
		other      = "0000000000000000000000000000000b"
		outsider   = "0000000000000000000000000000000c"
	)
	for did, labels := range map[string]map[string]string{
		overridden: {"region": "eu", "site": "north"},
		other:      {"region": "eu", "site": "south"},
		outsider:   {"region": "us", "site": "west"},
	} {
		if _, err := srv.Fleets().AddDevice(context.Background(), fleets.Device{DID: did, DeviceType: "demo-a", Labels: labels}); err != nil {
			t.Fatalf("add device %s: %v", did, err)
		}
	}

	run(0, "fleet", "create", writeFile(t, "f1.json",
		`{"name":"f1","device_type":"demo-a","selector":{"region":"eu"},"config_values":{"interval":"5"}}`))

	started := time.Now()
	var waited struct {
		Fleet struct {
			Name    string  `json:"name"`
			Release *string `json:"release"`
		} `json:"fleet"`
		Devices []struct {
			DID            string  `json:"did"`
			State          string  `json:"state"`
			DesiredRelease *string `json:"desired_release"`
			Done           bool    `json:"done"`
		} `json:"devices"`
	}
	testutil.DecodeOneJSON(t, run(0, "fleet", "set", "f1", "--release", "r1", "--wait", "30"), &waited)
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Errorf("fleet set --wait 30 returned after %s, want within 30 s", elapsed)
	}
	if waited.Fleet.Name != "f1" || waited.Fleet.Release == nil || *waited.Fleet.Release != "r1" {
		t.Errorf("fleet set printed the fleet %+v, want f1 on r1", waited.Fleet)
	}
	members := map[string]bool{}
	for _, d := range waited.Devices {
		members[d.DID] = true
		if !d.Done || d.State != "Enrolled" || d.DesiredRelease == nil || *d.DesiredRelease != "r1" {
			t.Errorf("fleet set printed device %+v, want done, Enrolled, on r1", d)
		}
	}
	if len(waited.Devices) != 2 || !members[overridden] || !members[other] {
		t.Errorf("fleet set printed devices %+v, want %s and %s", waited.Devices, overridden, other)
	}

	run(0, "device", "override", "set", overridden, "--release", "r2")

	show := func(did string) shownDevice {
		t.Helper()
		var d shownDevice
		testutil.DecodeOneJSON(t, run(0, "device", "show", did), &d)
		return d
	}
	d := show(overridden)
	if d.Desired.Release == nil || *d.Desired.Release != "r2" {
		t.Errorf("the overridden device's desired release is %v, want r2", d.Desired.Release)
	}
	if got, want := d.config(), "region=eu site=north interval=5"; got != want {
		t.Errorf("the overridden device's config file is %q, want %q", got, want)
	}
	d = show(other)
	if d.Desired.Release == nil || *d.Desired.Release != "r1" {
		t.Errorf("the other member's desired release is %v, want r1", d.Desired.Release)
	}
	if got, want := d.config(), "region=eu site=south interval=5"; got != want {
		t.Errorf("the other member's config file is %q, want %q", got, want)
	}
	d = show(outsider)
	if d.Fleet != nil {
		t.Errorf("the device labelled region=us is a member of %q, want none", *d.Fleet)
	}
	if d.Desired.Release == nil || *d.Desired.Release != "r0" {
		t.Errorf("the device labelled region=us has desired release %v, want the type's default r0", d.Desired.Release)
	}
}
