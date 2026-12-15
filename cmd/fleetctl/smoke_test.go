package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/testutil"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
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

	typeFile := writeFile(t, "demo-a.json", `{"name":"demo-a","os_image_repository":"ghcr.io/example/demo-os","architecture":"aarch64"}`)
	releaseFile := writeFile(t, "r1.json", `{"name":"r1","device_type":"demo-a","os_image_digest":"`+digest("a")+`",
		"apps":[{"name":"ticker","class":"independent","image":"ghcr.io/example/ticker@`+digest("b")+`","activation":"restart"}]}`)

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
	ticker := `[{"name":"ticker","class":"independent","image":"ghcr.io/example/ticker@` + digest("b") + `",
		"config_files":[{"path":"/etc/ticker.conf","content":"region={{ .labels.region }} site={{ .labels.site }} interval={{ .values.interval }}"}],
		"activation":"restart"}]`

	run(0, "device-type", "create", writeFile(t, "demo-a.json", `{"name":"demo-a","os_image_repository":"ghcr.io/example/demo-os","architecture":"aarch64"}`))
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
		if !d.Done || d.State != "enrolled" || d.DesiredRelease == nil || *d.DesiredRelease != "r1" {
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

// enrollingDevice is a device that enrolls as the device's own software
// would: a P-256 key, a signing request whose common name is its DID, and
// requests for the outcome signed with that key.
type enrollingDevice struct {
	did string
	key *ecdsa.PrivateKey
	csr string
}

// newEnrollingDevice makes the key and the signing request of the device did.
func newEnrollingDevice(t *testing.T, did string) enrollingDevice {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate device key: %v", err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: did}}, key)
	if err != nil {
		t.Fatalf("create signing request: %v", err)
	}
	return enrollingDevice{did: did, key: key, csr: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))}
}

// requestEnrollment sends the device's enrollment request with token, without
// an operator credential, and returns the status and the answer.
func (d enrollingDevice) requestEnrollment(t *testing.T, endpoint, token, deviceType string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"token": token, "did": d.did, "device_type": deviceType, "architecture": "aarch64", "csr": d.csr,
	})
	if err != nil {
		t.Fatalf("marshal enrollment request: %v", err)
	}
	resp, err := http.Post(endpoint+"/enroll/requests", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /enroll/requests: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	return resp.StatusCode, raw
}

// askOutcome sends the device's signed request for the outcome and returns
// the status and the answer.
func (d enrollingDevice) askOutcome(t *testing.T, endpoint string) (int, []byte) {
	t.Helper()
	path := "/enroll/requests/" + d.did
	stamp := time.Now().UTC().Format(time.RFC3339)
	digest := sha256.Sum256([]byte("GET " + path + "\n" + stamp))
	sig, err := ecdsa.SignASN1(rand.Reader, d.key, digest[:])
	if err != nil {
		t.Fatalf("sign request for the outcome: %v", err)
	}
	req, err := http.NewRequest(http.MethodGet, endpoint+path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-Fleet-Timestamp", stamp)
	req.Header.Set("X-Fleet-Signature", base64.StdEncoding.EncodeToString(sig))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	return resp.StatusCode, raw
}

func TestDeviceEnrollsWithATokenIsApprovedAndReceivesItsCertificate(t *testing.T) {
	useCAOnDisk(t)
	endpoint, adminToken, srv := startFleetService(t)
	run := operator(t, endpoint, adminToken)
	auditCount := func() int {
		t.Helper()
		page, err := srv.AuditLog().List(context.Background(), audit.Filter{Limit: audit.MaxLimit})
		if err != nil {
			t.Fatalf("list the audit log: %v", err)
		}
		return len(page.Items)
	}
	createDemoCatalog(t, run)
	// The fleet's release has no config file to fill in, so the device needs
	// no label but the one the approval gives.
	run(0, "release", "create", writeFile(t, "r-eu.json",
		`{"name":"r-eu","device_type":"demo-a","os_image_digest":"sha256:`+strings.Repeat("e", 64)+`","apps":[]}`))
	run(0, "fleet", "create", writeFile(t, "f1.json",
		`{"name":"f1","device_type":"demo-a","selector":{"region":"eu"},"release":"r-eu"}`))

	// The operator issues a token and gives it to the device.
	var issued struct {
		Items []struct {
			ID    string `json:"id"`
			Token string `json:"token"`
		} `json:"items"`
	}
	testutil.DecodeOneJSON(t, run(0, "enrollment", "token", "create"), &issued)
	if len(issued.Items) != 1 || issued.Items[0].Token == "" {
		t.Fatalf("enrollment token create printed %+v, want one token", issued)
	}
	token := issued.Items[0]

	// The device asks to enroll; neither of its requests is audited.
	const did = "0123456789abcdef0123456789abcdef"
	device := newEnrollingDevice(t, did)
	before := auditCount()
	if status, answer := device.requestEnrollment(t, endpoint, token.Token, "demo-a"); status != http.StatusAccepted {
		t.Fatalf("enrollment request: status %d, want 202: %s", status, answer)
	}
	if got := auditCount(); got != before {
		t.Errorf("the enrollment request made %d audit entries, want none", got-before)
	}

	// The operator finds it pending and approves it with a label.
	var pending struct {
		Items []struct {
			DID        string `json:"did"`
			State      string `json:"state"`
			DeviceType string `json:"device_type"`
		} `json:"items"`
	}
	testutil.DecodeOneJSON(t, run(0, "enrollment", "list", "--state", "pending"), &pending)
	if len(pending.Items) != 1 || pending.Items[0].DID != did || pending.Items[0].DeviceType != "demo-a" {
		t.Fatalf("enrollment list --state Pending printed %+v, want the device's request", pending.Items)
	}
	var approved struct {
		DID   string `json:"did"`
		State string `json:"state"`
	}
	testutil.DecodeOneJSON(t, run(0, "enrollment", "approve", did, "--label", "region=eu"), &approved)
	if approved.DID != did || approved.State != "approved" {
		t.Fatalf("enrollment approve printed %+v, want %s Approved", approved, did)
	}

	// The device's next signed request for the outcome carries its certificate.
	afterApproval := auditCount()
	status, answer := device.askOutcome(t, endpoint)
	if status != http.StatusOK {
		t.Fatalf("request for the outcome: status %d, want 200: %s", status, answer)
	}
	if got := auditCount(); got != afterApproval {
		t.Errorf("the request for the outcome made %d audit entries, want none", got-afterApproval)
	}
	var outcome struct {
		State          string `json:"state"`
		Certificate    string `json:"certificate"`
		CACertificates string `json:"ca_certificates"`
	}
	fleetdtest.Decode(t, answer, &outcome)
	if outcome.State != "approved" {
		t.Fatalf("the outcome is %q, want Approved: %s", outcome.State, answer)
	}
	assertDeviceCertificate(t, outcome.Certificate, device, shownCA(t, run))

	// The operator sees an enrolled member of the fleet with its release desired.
	assertEnrolledMember(t, run, did, "demo-a", map[string]string{"region": "eu"}, "f1", "r-eu")

	// The token is used up by the device.
	assertTokenUsedBy(t, run, token.ID, did)

	// The audit log holds the token's creation and the approval.
	assertEnrollmentAudited(t, srv, token.ID, did)
}

// useCAOnDisk writes a new CA's certificate and key to files and has the fleet
// service the test starts next sign with them, through the local signer.
func useCAOnDisk(t *testing.T) {
	t.Helper()
	caDir := t.TempDir()
	ca, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("make CA: %v", err)
	}
	caCert, caKey := filepath.Join(caDir, "ca.crt"), filepath.Join(caDir, "ca.key")
	if err := ca.Write(caCert, caKey); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	t.Setenv("FLEETD_CA_CERT_FILE", caCert)
	t.Setenv("FLEETD_CA_KEY_FILE", caKey)
	t.Setenv("FLEETD_SIGNER", "")
}

// operator returns a runner of fleetctl against endpoint with the admin
// token, which fails the test unless the command exits want and returns its
// stdout.
func operator(t *testing.T, endpoint, adminToken string) func(want int, args ...string) string {
	t.Helper()
	as := []string{"--endpoint-url", endpoint, "--api-key", adminToken}
	return func(want int, args ...string) string {
		t.Helper()
		stdout, stderr, exit := runFleetctl(t, nil, append(args, as...)...)
		if exit != want {
			t.Fatalf("%s: exit %d, want %d; stdout %s; stderr %s", strings.Join(args, " "), exit, want, stdout, stderr)
		}
		return stdout
	}
}

// shownCA returns the PEM CA certificates fleetctl ca show prints.
func shownCA(t *testing.T, run func(want int, args ...string) string) []string {
	t.Helper()
	var shownCA struct {
		Certificates []struct {
			PEM string `json:"pem"`
		} `json:"certificates"`
	}
	testutil.DecodeOneJSON(t, run(0, "ca", "show"), &shownCA)
	var caPEMs []string
	for _, c := range shownCA.Certificates {
		caPEMs = append(caPEMs, c.PEM)
	}
	return caPEMs
}

// printedOverlap is the overlap as fleetctl ca show prints it.
type printedOverlap struct {
	StartedAt         time.Time `json:"started_at"`
	EndsAt            time.Time `json:"ends_at"`
	OldCA             string    `json:"old_ca"`
	NewCA             string    `json:"new_ca"`
	DevicesUnderOldCA int       `json:"devices_under_old_ca"`
}

// printedCA is what fleetctl ca show prints: the CA certificates, whether a
// CA is being replaced, and the overlap, nil when it printed null. stdout is
// all of it.
type printedCA struct {
	Certificates []struct {
		PEM string `json:"pem"`
	} `json:"certificates"`
	Replacing *bool           `json:"replacing"`
	Overlap   *printedOverlap `json:"overlap"`
	stdout    string
}

// printCA runs fleetctl ca show and fails the test unless it printed the keys
// certificates, replacing and overlap, and nothing else.
func printCA(t *testing.T, run func(want int, args ...string) string) printedCA {
	t.Helper()
	printed := printedCA{stdout: run(0, "ca", "show")}
	var keys map[string]json.RawMessage
	testutil.DecodeOneJSON(t, printed.stdout, &keys)
	if got, want := slices.Sorted(maps.Keys(keys)), []string{"certificates", "overlap", "replacing"}; !slices.Equal(got, want) {
		t.Fatalf("ca show printed the keys %v, want %v: %s", got, want, printed.stdout)
	}
	testutil.DecodeOneJSON(t, printed.stdout, &printed)
	return printed
}

func TestCAShowPrintsTheOverlapItsEndAndHowManyDevicesAreStillUnderTheOldCA(t *testing.T) {
	logrus.SetOutput(io.Discard)
	const (
		did3     = "89abcdef0123456789abcdef01234567"
		patience = 10 * time.Second
	)
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, NoNudges: true, CAPollInterval: 20 * time.Millisecond})
	run := operator(t, svc.URL, svc.AdminToken)
	run(0, "device-type", "create", writeFile(t, "demo-a.json",
		`{"name":"demo-a","os_image_repository":"ghcr.io/ns/os","architecture":"aarch64"}`))
	// Three devices: one that renews, one that is connected and does not, and
	// one that is not there.
	for _, did := range []string{did1, did2, did3} {
		svc.RequestEnrollment(t, did, "demo-a")
		run(0, "enrollment", "approve", did)
	}
	renewing, staying := b.Connect(t, did1), b.Connect(t, did2)
	renewing.Subscribe(t, "fleet/"+did1)
	staying.Publish(t, fleetdtest.InventoryPublication(did2, []byte(`{"did":"`+did2+`"}`)))

	// No CA is being replaced.
	before := printCA(t, run)
	if before.Replacing == nil || *before.Replacing || before.Overlap != nil || len(before.Certificates) != 1 {
		t.Fatalf("without an overlap ca show printed %s, want replacing false, overlap null and the one CA certificate", before.stdout)
	}

	old := b.CA
	replaced := time.Now()
	next := b.ReplaceCA(t)
	deadline := time.Now().Add(patience)
	printed := printCA(t, run)
	for printed.Overlap == nil {
		if time.Now().After(deadline) {
			t.Fatalf("ca show printed no overlap %s after the CA was replaced: %s", patience, printed.stdout)
		}
		printed = printCA(t, run)
	}
	if printed.Overlap.DevicesUnderOldCA != 3 {
		t.Errorf("at the overlap's start ca show printed %d devices under the old CA, want all 3", printed.Overlap.DevicesUnderOldCA)
	}

	// The first device renews its certificate.
	csr, _ := fleetdtest.SigningRequest(t, did1)
	request, id := fleetdtest.RenewalRequest(did1, csr)
	renewing.Publish(t, request)
	for answered := false; !answered; {
		p := renewing.Next(t, patience)
		answered = p.Properties != nil && bytes.Equal(p.Properties.CorrelationData, id[:])
		if status := fleetdtest.UserProperty(p, "8"); answered && status != "" && status != "0" {
			t.Fatalf("the renewal request failed with the status %s: %s", status, p.Payload)
		}
	}

	printed = printCA(t, run)
	if printed.Replacing == nil || !*printed.Replacing || printed.Overlap == nil {
		t.Fatalf("during the overlap ca show printed %s, want replacing true and the overlap", printed.stdout)
	}
	overlap := *printed.Overlap
	if overlap.DevicesUnderOldCA != 2 {
		t.Errorf("ca show printed %d devices under the old CA, want 2: the connected device that did not renew and the one that is not there", overlap.DevicesUnderOldCA)
	}
	if overlap.OldCA != pki.Fingerprint(old.Cert) || overlap.NewCA != pki.Fingerprint(next.Cert) {
		t.Errorf("ca show printed the old CA %s and the new CA %s, want the fingerprints %s and %s", overlap.OldCA, overlap.NewCA, pki.Fingerprint(old.Cert), pki.Fingerprint(next.Cert))
	}
	if overlap.StartedAt.Before(replaced.Add(-time.Second)) || overlap.StartedAt.After(time.Now()) {
		t.Errorf("ca show printed the overlap's start %s, want when the CA was replaced, at about %s", overlap.StartedAt, replaced)
	}
	if !overlap.EndsAt.Equal(overlap.StartedAt.Add(720 * time.Hour)) {
		t.Errorf("ca show printed the overlap's end %s, want 720 h after its start at %s", overlap.EndsAt, overlap.StartedAt)
	}
	// Every trusted CA is beside it: the new one and the old one.
	if shown := shownCA(t, run); !slices.Equal(shown, []string{string(next.CertPEM()), string(old.CertPEM())}) {
		t.Errorf("ca show printed the certificates %v, want the new CA's and the old CA's", shown)
	}
	// It prints what the fleet service answers, as it is.
	if _, answered := svc.Do(t, http.MethodGet, "/api/v1/ca", svc.AdminToken, nil); !sameJSON(t, []byte(printed.stdout), answered) {
		t.Errorf("ca show printed %s, want what GET /api/v1/ca answers, %s", printed.stdout, answered)
	}
}

// assertDeviceCertificate fails the test unless certificate, a PEM
// certificate, is the device's: its DID as common name, valid for 365 days
// from now within a minute, for client authentication alone, for the key of
// its signing request, and verifying against the CA certificates caPEMs.
func assertDeviceCertificate(t *testing.T, certificate string, device enrollingDevice, caPEMs []string) {
	t.Helper()
	block, _ := pem.Decode([]byte(certificate))
	if block == nil {
		t.Fatalf("the outcome's certificate is not PEM: %q", certificate)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse the device's certificate: %v", err)
	}
	if cert.Subject.CommonName != device.did {
		t.Errorf("the certificate's common name is %q, want the DID %s", cert.Subject.CommonName, device.did)
	}
	if left := time.Until(cert.NotAfter); left < 365*24*time.Hour-time.Minute || left > 365*24*time.Hour+time.Minute {
		t.Errorf("the certificate is valid for another %s, want 365 days within a minute", left)
	}
	if !slices.Equal(cert.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}) {
		t.Errorf("the certificate's extended key usages are %v, want client authentication", cert.ExtKeyUsage)
	}
	if !device.key.PublicKey.Equal(cert.PublicKey) {
		t.Error("the certificate does not carry the key of the signing request")
	}

	roots := x509.NewCertPool()
	for _, c := range caPEMs {
		roots.AppendCertsFromPEM([]byte(c))
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("the device's certificate does not verify against the CA of ca show: %v", err)
	}
}

// assertEnrolledMember fails the test unless fleetctl device show prints the
// device did as Enrolled with deviceType and labels, a member of fleet with
// release desired.
func assertEnrolledMember(t *testing.T, run func(want int, args ...string) string, did, deviceType string, labels map[string]string, fleet, release string) {
	t.Helper()
	var shown struct {
		State      string            `json:"state"`
		DeviceType string            `json:"device_type"`
		Labels     map[string]string `json:"labels"`
		Fleet      *string           `json:"fleet"`
		Desired    struct {
			Release *string `json:"release"`
		} `json:"desired"`
	}
	testutil.DecodeOneJSON(t, run(0, "device", "show", did), &shown)
	if shown.State != "enrolled" || shown.DeviceType != deviceType || !maps.Equal(shown.Labels, labels) {
		t.Errorf("device show printed state %q, type %q, labels %v; want Enrolled, %s, %v", shown.State, shown.DeviceType, shown.Labels, deviceType, labels)
	}
	if shown.Fleet == nil || *shown.Fleet != fleet || shown.Desired.Release == nil || *shown.Desired.Release != release {
		t.Errorf("device show printed fleet %v and desired release %v, want %s and its release %s", shown.Fleet, shown.Desired.Release, fleet, release)
	}
}

// assertTokenUsedBy fails the test unless fleetctl enrollment token list
// prints the one token tokenID as used by did.
func assertTokenUsedBy(t *testing.T, run func(want int, args ...string) string, tokenID, did string) {
	t.Helper()
	var tokens struct {
		Items []struct {
			ID     string  `json:"id"`
			State  string  `json:"state"`
			UsedBy *string `json:"used_by"`
		} `json:"items"`
	}
	testutil.DecodeOneJSON(t, run(0, "enrollment", "token", "list"), &tokens)
	if len(tokens.Items) != 1 || tokens.Items[0].ID != tokenID || tokens.Items[0].State != "used" ||
		tokens.Items[0].UsedBy == nil || *tokens.Items[0].UsedBy != did {
		t.Errorf("enrollment token list printed %+v, want the token used by %s", tokens.Items, did)
	}
}

// assertEnrollmentAudited fails the test unless the audit log of srv names the
// creation of the token tokenID and the approval of did.
func assertEnrollmentAudited(t *testing.T, srv *fleetd.Server, tokenID, did string) {
	t.Helper()
	page, err := srv.AuditLog().List(context.Background(), audit.Filter{Limit: audit.MaxLimit})
	if err != nil {
		t.Fatalf("list the audit log: %v", err)
	}
	actions := map[string]string{}
	for _, e := range page.Items {
		actions[e.Action] = e.Resource
	}
	if got := actions["enrollment-token.create"]; got != "enrollment-tokens/"+tokenID {
		t.Errorf("the audit log's enrollment-token.create entry names %q, want enrollment-tokens/%s", got, tokenID)
	}
	if got := actions["enrollment.approve"]; got != "enrollments/"+did {
		t.Errorf("the audit log's enrollment.approve entry names %q, want enrollments/%s", got, did)
	}
}
