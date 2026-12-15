package enrollment_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/enrollment"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/rhadp/fleetctl/internal/pki"
)

// useTestCA makes a certificate authority, writes its certificate and key to
// a temporary directory and names the two files in FLEETD_CA_CERT_FILE and
// FLEETD_CA_KEY_FILE for the rest of the test.
func useTestCA(t *testing.T) *pki.KeyPair {
	t.Helper()
	ca, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("make CA: %v", err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	if err := ca.Write(certFile, keyFile); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	t.Setenv("FLEETD_CA_CERT_FILE", certFile)
	t.Setenv("FLEETD_CA_KEY_FILE", keyFile)
	return ca
}

// createDeviceType creates the device type name for aarch64 with the admin
// token, and fails the test unless the fleet service answers 201.
func createDeviceType(t *testing.T, svc *fleetdtest.Service, name string) {
	t.Helper()
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/device-types", svc.AdminToken, map[string]any{
		"name": name, "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
	})
	if status != http.StatusCreated {
		t.Fatalf("create device type %s: status %d, want 201: %s", name, status, raw)
	}
}

// decide sends POST /api/v1/enrollments/<did>/<action> with body, nil for
// none, and the admin token, and returns the answer.
func decide(t *testing.T, svc *fleetdtest.Service, did, action string, body any) (int, []byte) {
	t.Helper()
	return svc.Do(t, http.MethodPost, "/api/v1/enrollments/"+did+"/"+action, svc.AdminToken, body)
}

// mustDecide sends the decision as decide does, fails the test unless the
// fleet service answers 200, and returns the answer.
func mustDecide(t *testing.T, svc *fleetdtest.Service, did, action string, body any) map[string]any {
	t.Helper()
	status, raw := decide(t, svc, did, action, body)
	if status != http.StatusOK {
		t.Fatalf("%s %s: status %d, want 200: %s", action, did, status, raw)
	}
	var answer map[string]any
	fleetdtest.Decode(t, raw, &answer)
	return answer
}

// listedEnrollment is an enrollment request as the list answers it.
type listedEnrollment struct {
	DID          string  `json:"did"`
	State        string  `json:"state"`
	DeviceType   string  `json:"device_type"`
	Architecture string  `json:"architecture"`
	Reason       *string `json:"reason"`
	RequestedAt  string  `json:"requested_at"`
	DecidedAt    *string `json:"decided_at"`
}

// enrollmentPage is a page of the list of enrollment requests.
type enrollmentPage struct {
	Items      []listedEnrollment `json:"items"`
	NextCursor string             `json:"next_cursor"`
}

// listEnrollments asks for the list of enrollment requests with query, such
// as "state=pending", fails the test unless the fleet service answers 200,
// and returns the page.
func listEnrollments(t *testing.T, svc *fleetdtest.Service, query string) enrollmentPage {
	t.Helper()
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/enrollments?"+query, svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list enrollments ?%s: status %d, want 200: %s", query, status, raw)
	}
	var page enrollmentPage
	fleetdtest.Decode(t, raw, &page)
	return page
}

// listedDIDs returns the DIDs of page's items, in its order.
func listedDIDs(page enrollmentPage) []string {
	dids := []string{}
	for _, e := range page.Items {
		dids = append(dids, e.DID)
	}
	return dids
}

// storedRequest returns the enrollment request of did as the fleet service
// keeps it, and the error of reading it.
func storedRequest(t *testing.T, svc *fleetdtest.Service, did string) (enrollment.Request, error) {
	t.Helper()
	return svc.Server.Enrollment().Request(context.Background(), did)
}

// requestState returns the state of the enrollment request of did, and fails
// the test when there is none.
func requestState(t *testing.T, svc *fleetdtest.Service, did string) string {
	t.Helper()
	r, err := storedRequest(t, svc, did)
	if err != nil {
		t.Fatalf("read request %s: %v", did, err)
	}
	return r.State
}

// shownDevice is a device as GET /api/v1/devices/<did> answers it.
type shownDevice struct {
	DID        string            `json:"did"`
	DeviceType string            `json:"device_type"`
	Labels     map[string]string `json:"labels"`
	State      string            `json:"state"`
	Desired    struct {
		UpdateMode string `json:"update_mode"`
		Change     int64  `json:"change"`
	} `json:"desired"`
}

// showDevice asks for the device did with the admin token and returns the
// status and the device.
func showDevice(t *testing.T, svc *fleetdtest.Service, did string) (int, shownDevice) {
	t.Helper()
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/devices/"+did, svc.AdminToken, nil)
	var d shownDevice
	if status == http.StatusOK {
		fleetdtest.Decode(t, raw, &d)
	}
	return status, d
}

// testSigner is a signer a test switches between signing as the local signer
// does, failing, and blocking until the test ends, and that counts its calls.
type testSigner struct {
	local enrollment.Signer

	mu      sync.Mutex
	mode    string
	calls   int
	release chan struct{}
}

// The modes of a testSigner.
const (
	signerWorks = ""
	signerFails = "fails"
	signerHangs = "hangs"
)

// newTestSigner returns a test signer that signs as the local signer does
// until it is switched; a hanging call returns when the test ends.
func newTestSigner(t *testing.T) *testSigner {
	s := &testSigner{local: enrollment.NewLocalSigner(time.Now), release: make(chan struct{})}
	t.Cleanup(func() { close(s.release) })
	return s
}

// set switches the signer to mode.
func (s *testSigner) set(mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mode = mode
}

// count returns how many times the signer was asked to sign.
func (s *testSigner) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// Sign signs as the mode says. A hanging call ignores ctx, so that only the
// fleet service's own timeout ends the wait.
func (s *testSigner) Sign(ctx context.Context, csr *x509.CertificateRequest, did string) ([]byte, error) {
	s.mu.Lock()
	s.calls++
	mode := s.mode
	s.mu.Unlock()
	switch mode {
	case signerFails:
		return nil, errors.New("the test signer fails")
	case signerHangs:
		<-s.release
		return nil, errors.New("the test signer was released")
	}
	return s.local.Sign(ctx, csr, did)
}

// verifyCertificate parses the PEM certificate text and fails the test unless
// it is a client certificate for key with did as its common name that
// verifies against roots.
func verifyCertificate(t *testing.T, text string, key *ecdsa.PrivateKey, did string, roots *x509.CertPool) *x509.Certificate {
	t.Helper()
	certs := parseCertificates(t, text)
	if len(certs) != 1 {
		t.Fatalf("%d certificates, want 1: %s", len(certs), text)
	}
	cert := certs[0]
	if cert.Subject.CommonName != did {
		t.Errorf("common name %q, want the DID %s", cert.Subject.CommonName, did)
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(key.Public()) {
		t.Errorf("the certificate is not for the key of the signing request")
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("the certificate does not verify for client authentication against the CA: %v", err)
	}
	return cert
}

// pendingWithCA starts the fleet service with a CA on disk, signer as its
// signer (nil for the one FLEETD_SIGNER names) and a short signing timeout,
// creates the device type demo-a, and leaves the enrollment requests of the
// DIDs dids Pending, each with a key of its own, which it returns.
func pendingWithCA(t *testing.T, signer enrollment.Signer, dids ...string) (*fleetdtest.Service, map[string]*ecdsa.PrivateKey) {
	t.Helper()
	useTestCA(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Signer: signer, SignTimeout: 500 * time.Millisecond})
	createDeviceType(t, svc, "demo-a")
	keys := map[string]*ecdsa.PrivateKey{}
	for _, did := range dids {
		keys[did] = newDeviceKey(t)
		mustEnroll(t, svc, enrollBody(t, createToken(t, svc, "").Token, did, keys[did]))
	}
	return svc, keys
}

func TestApprovalTellsThatTheDevicesChangedOnceTheDeviceIsStored(t *testing.T) {
	did, denied := didOf(1), didOf(2)
	svc, _ := pendingWithCA(t, nil, did, denied)
	// What a reader of the device store finds each time it is told.
	var mu sync.Mutex
	var seen [][]string
	svc.Server.Fleets().OnDevicesChanged(func() {
		devices, err := svc.Server.Fleets().ListDevices(context.Background(), fleets.DeviceFilter{}, "", 10)
		if err != nil {
			t.Errorf("list the devices: %v", err)
		}
		dids := []string{}
		for _, d := range devices {
			dids = append(dids, d.DID)
		}
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, dids)
	})

	mustDecide(t, svc, denied, "deny", map[string]any{"reason": "unknown serial"})
	mustDecide(t, svc, did, "approve", nil)
	if status, raw := decide(t, svc, did, "approve", nil); status != http.StatusConflict {
		t.Fatalf("approve again: status %d, want 409: %s", status, raw)
	}

	mu.Lock()
	defer mu.Unlock()
	if want := [][]string{{did}}; !reflect.DeepEqual(seen, want) {
		t.Errorf("told of the devices %v, want once, with the approved device stored: %v", seen, want)
	}
}

func TestApprovalAddsTheDeviceWithItsLabelsAndACertificateUnderTheCA(t *testing.T) {
	did := didOf(1)
	svc, keys := pendingWithCA(t, nil, did)

	answer := mustDecide(t, svc, did, "approve", map[string]any{"labels": map[string]string{"region": "eu"}})
	if want := map[string]any{"did": did, "state": "approved"}; !reflect.DeepEqual(answer, want) {
		t.Errorf("answered %v, want %v", answer, want)
	}

	status, d := showDevice(t, svc, did)
	if status != http.StatusOK {
		t.Fatalf("show device: status %d, want 200", status)
	}
	if d.State != "enrolled" || d.DeviceType != "demo-a" || !reflect.DeepEqual(d.Labels, map[string]string{"region": "eu"}) {
		t.Errorf("device %+v, want Enrolled, demo-a, region=eu", d)
	}
	if d.Desired.Change == 0 || d.Desired.UpdateMode == "" {
		t.Errorf("desired state %+v not worked out", d.Desired)
	}

	page := listEnrollments(t, svc, "")
	if len(page.Items) != 1 || page.Items[0].State != "approved" || page.Items[0].DecidedAt == nil || page.Items[0].Reason != nil {
		t.Errorf("listed %+v, want one Approved request with decided_at and no reason", page.Items)
	}

	status, raw := svc.Do(t, http.MethodGet, "/api/v1/ca", svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/ca: status %d: %s", status, raw)
	}
	var ca struct {
		Certificates []struct {
			PEM string `json:"pem"`
		} `json:"certificates"`
	}
	fleetdtest.Decode(t, raw, &ca)
	roots := x509.NewCertPool()
	for _, c := range ca.Certificates {
		roots.AppendCertsFromPEM([]byte(c.PEM))
	}
	outcome := signedOutcome(t, svc, keys[did], did)
	cert, _ := outcome["certificate"].(string)
	verifyCertificate(t, cert, keys[did], did, roots)
}

func TestApprovalForAnUnknownDeviceTypeLeavesTheRequestPending(t *testing.T) {
	signer := newTestSigner(t)
	svc, _ := pendingWithCA(t, signer)
	did := didOf(1)
	body := enrollBody(t, createToken(t, svc, "").Token, did, newDeviceKey(t))
	body["device_type"] = "ghost"
	mustEnroll(t, svc, body)

	status, raw := decide(t, svc, did, "approve", nil)
	e := assertRefused(t, status, raw, http.StatusNotFound, "unknown-device-type")
	if !strings.Contains(e.Error.Message, "ghost") {
		t.Errorf("message %q does not name the device type", e.Error.Message)
	}
	if got := requestState(t, svc, did); got != "pending" {
		t.Errorf("request is %s, want Pending", got)
	}
	if n := deviceCount(t, svc); n != 0 {
		t.Errorf("%d devices, want none", n)
	}
	if n := signer.count(); n != 0 {
		t.Errorf("the signer was asked %d times, want no certificate", n)
	}

	createDeviceType(t, svc, "ghost")
	mustDecide(t, svc, did, "approve", nil)
	if got := requestState(t, svc, did); got != "approved" {
		t.Errorf("request is %s after the type exists, want Approved", got)
	}
}

func TestApprovalWhileTheSignerCannotIssueLeavesTheRequestPending(t *testing.T) {
	signer := newTestSigner(t)
	svc, _ := pendingWithCA(t, signer)
	keyFile := filepath.Join(t.TempDir(), "missing.key")

	cases := []struct {
		name    string
		breakIt func(t *testing.T)
	}{
		{"CA key not configured", func(t *testing.T) { t.Setenv("FLEETD_CA_KEY_FILE", "") }},
		{"CA key file missing", func(t *testing.T) { t.Setenv("FLEETD_CA_KEY_FILE", keyFile) }},
		{"signer fails", func(*testing.T) { signer.set(signerFails) }},
		{"signer does not answer in time", func(*testing.T) { signer.set(signerHangs) }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			did := didOf(10 + i)
			mustEnroll(t, svc, enrollBody(t, createToken(t, svc, "").Token, did, newDeviceKey(t)))
			keyBefore := os.Getenv("FLEETD_CA_KEY_FILE")
			tc.breakIt(t)

			start := time.Now()
			status, raw := decide(t, svc, did, "approve", nil)
			assertRefused(t, status, raw, http.StatusServiceUnavailable, "unavailable")
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Errorf("the refusal took %s, want it after the signing timeout", elapsed)
			}
			if got := requestState(t, svc, did); got != "pending" {
				t.Errorf("request is %s, want Pending", got)
			}
			if _, err := svc.Server.Fleets().Device(context.Background(), did); err == nil {
				t.Errorf("device %s exists after the refusal", did)
			}

			signer.set(signerWorks)
			t.Setenv("FLEETD_CA_KEY_FILE", keyBefore)
			mustDecide(t, svc, did, "approve", nil)
			if got := requestState(t, svc, did); got != "approved" {
				t.Errorf("request is %s once the signer works, want Approved", got)
			}
		})
	}
}

func TestDenialRejectsTheRequestWithItsReason(t *testing.T) {
	did := didOf(1)
	svc, _ := pendingWithCA(t, nil, did)
	tokens := allTokens(t, svc)

	answer := mustDecide(t, svc, did, "deny", map[string]any{"reason": "not one of ours"})
	if want := map[string]any{"did": did, "state": "rejected", "reason": "not one of ours"}; !reflect.DeepEqual(answer, want) {
		t.Errorf("answered %v, want %v", answer, want)
	}

	page := listEnrollments(t, svc, "")
	if len(page.Items) != 1 {
		t.Fatalf("listed %d requests, want 1", len(page.Items))
	}
	got := page.Items[0]
	if got.State != "rejected" || got.Reason == nil || *got.Reason != "not one of ours" || got.DecidedAt == nil {
		t.Errorf("listed %+v, want Rejected with the reason and decided_at", got)
	}
	if n := deviceCount(t, svc); n != 0 {
		t.Errorf("%d devices, want none", n)
	}
	if after := allTokens(t, svc); !reflect.DeepEqual(after, tokens) || after[0].State != "used" {
		t.Errorf("tokens %+v after the denial, want %+v, used", after, tokens)
	}
}

func TestReopenedRequestIsPendingAgainWithoutANewToken(t *testing.T) {
	did := didOf(1)
	svc, _ := pendingWithCA(t, nil, did)
	tokens := allTokens(t, svc)

	mustDecide(t, svc, did, "deny", map[string]any{"reason": "check the serial first"})
	if got := requestState(t, svc, did); got != "rejected" {
		t.Fatalf("request is %s after the denial, want Rejected", got)
	}
	answer := mustDecide(t, svc, did, "reopen", nil)
	if want := map[string]any{"did": did, "state": "pending"}; !reflect.DeepEqual(answer, want) {
		t.Errorf("reopen answered %v, want %v", answer, want)
	}
	page := listEnrollments(t, svc, "state=pending")
	if len(page.Items) != 1 || page.Items[0].DID != did || page.Items[0].Reason != nil || page.Items[0].DecidedAt != nil {
		t.Errorf("pending list %+v, want %s with no reason and no decided_at", page.Items, did)
	}
	mustDecide(t, svc, did, "approve", nil)
	if got := requestState(t, svc, did); got != "approved" {
		t.Errorf("request is %s after the approval, want Approved", got)
	}
	if n := deviceCount(t, svc); n != 1 {
		t.Errorf("%d devices, want 1", n)
	}
	if after := allTokens(t, svc); !reflect.DeepEqual(after, tokens) {
		t.Errorf("tokens %+v, want %+v: no new token", after, tokens)
	}
}

func TestDecisionsOnTheWrongStateOrWithInvalidBodiesChangeNothing(t *testing.T) {
	approved, rejected, pending, unknown := didOf(1), didOf(2), didOf(3), didOf(4)
	svc, _ := pendingWithCA(t, nil, approved, rejected, pending)
	mustDecide(t, svc, approved, "approve", nil)
	mustDecide(t, svc, rejected, "deny", map[string]any{"reason": "not ours"})
	reason := map[string]any{"reason": "no"}
	long := strings.Repeat("x", 64)

	cases := []struct {
		name      string
		did       string
		action    string
		body      any
		status    int
		errorType string
		message   string
	}{
		{"approve Approved", approved, "approve", nil, http.StatusConflict, "wrong-state", "approved"},
		{"approve Rejected", rejected, "approve", nil, http.StatusConflict, "wrong-state", "rejected"},
		{"deny Approved", approved, "deny", reason, http.StatusConflict, "wrong-state", "approved"},
		{"deny Rejected", rejected, "deny", reason, http.StatusConflict, "wrong-state", "rejected"},
		{"reopen Pending", pending, "reopen", nil, http.StatusConflict, "wrong-state", "pending"},
		{"reopen Approved", approved, "reopen", nil, http.StatusConflict, "wrong-state", "approved"},
		{"approve an unknown DID", unknown, "approve", nil, http.StatusNotFound, "unknown-enrollment", unknown},
		{"deny an unknown DID", unknown, "deny", reason, http.StatusNotFound, "unknown-enrollment", unknown},
		{"reopen an unknown DID", unknown, "reopen", nil, http.StatusNotFound, "unknown-enrollment", unknown},
		{"approve a malformed DID", "nope", "approve", nil, http.StatusNotFound, "unknown-enrollment", "nope"},
		{"approve with an empty label key", pending, "approve", map[string]any{"labels": map[string]string{"": "x"}}, http.StatusBadRequest, "invalid-request", "labels"},
		{"approve with an empty label value", pending, "approve", map[string]any{"labels": map[string]string{"k": ""}}, http.StatusBadRequest, "invalid-request", "labels"},
		{"approve with a label key of 64 characters", pending, "approve", map[string]any{"labels": map[string]string{long: "x"}}, http.StatusBadRequest, "invalid-request", "labels"},
		{"approve with a label value of 64 characters", pending, "approve", map[string]any{"labels": map[string]string{"k": long}}, http.StatusBadRequest, "invalid-request", "labels"},
		{"approve with labels not an object", pending, "approve", map[string]any{"labels": []string{"a=b"}}, http.StatusBadRequest, "invalid-request", "labels"},
		{"approve with an unknown field", pending, "approve", map[string]any{"color": "red"}, http.StatusBadRequest, "invalid-request", "color"},
		{"deny with no body", pending, "deny", nil, http.StatusBadRequest, "invalid-request", "reason"},
		{"deny with no reason", pending, "deny", map[string]any{}, http.StatusBadRequest, "invalid-request", "reason"},
		{"deny with an empty reason", pending, "deny", map[string]any{"reason": ""}, http.StatusBadRequest, "invalid-request", "reason"},
		{"deny with a reason of 501 characters", pending, "deny", map[string]any{"reason": strings.Repeat("r", 501)}, http.StatusBadRequest, "invalid-request", "reason"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := listEnrollments(t, svc, "")
			devices := deviceCount(t, svc)

			status, raw := decide(t, svc, tc.did, tc.action, tc.body)
			e := assertRefused(t, status, raw, tc.status, tc.errorType)
			if !strings.Contains(e.Error.Message, tc.message) {
				t.Errorf("message %q does not name %s", e.Error.Message, tc.message)
			}

			if after := listEnrollments(t, svc, ""); !reflect.DeepEqual(after, before) {
				t.Errorf("enrollment requests changed by the refusal: %+v, want %+v", after.Items, before.Items)
			}
			if n := deviceCount(t, svc); n != devices {
				t.Errorf("%d devices after the refusal, want %d", n, devices)
			}
		})
	}

	// A reason of 500 characters, multi-byte ones included, is accepted.
	mustDecide(t, svc, pending, "deny", map[string]any{"reason": strings.Repeat("é", 500)})
}

func TestEnrollmentListIsNewestFirstPagedAndFilteredByState(t *testing.T) {
	clock := newTestClock()
	useTestCA(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Now: clock.Now})
	createDeviceType(t, svc, "demo-a")
	approved, rejected, pending := didOf(1), didOf(2), didOf(3)
	for _, did := range []string{approved, rejected, pending} {
		mustEnroll(t, svc, enrollBody(t, createToken(t, svc, "").Token, did, newDeviceKey(t)))
		clock.Advance(time.Second)
	}
	mustDecide(t, svc, approved, "approve", nil)
	mustDecide(t, svc, rejected, "deny", map[string]any{"reason": "not ours"})

	all := listEnrollments(t, svc, "")
	if got, want := listedDIDs(all), []string{pending, rejected, approved}; !reflect.DeepEqual(got, want) {
		t.Errorf("listed %v, want newest first %v", got, want)
	}
	for _, e := range all.Items {
		if e.DeviceType != "demo-a" || e.Architecture != "aarch64" || e.RequestedAt == "" {
			t.Errorf("listed %+v, want device type, architecture and requested_at", e)
		}
	}
	if all.NextCursor != "" {
		t.Errorf("next_cursor %q on the only page", all.NextCursor)
	}

	first := listEnrollments(t, svc, "limit=2")
	if got, want := listedDIDs(first), []string{pending, rejected}; !reflect.DeepEqual(got, want) || first.NextCursor == "" {
		t.Fatalf("first page %v with cursor %q, want %v and a cursor", got, first.NextCursor, want)
	}
	second := listEnrollments(t, svc, "limit=2&cursor="+url.QueryEscape(first.NextCursor))
	if got, want := listedDIDs(second), []string{approved}; !reflect.DeepEqual(got, want) || second.NextCursor != "" {
		t.Errorf("second page %v with cursor %q, want %v and none", got, second.NextCursor, want)
	}

	for state, did := range map[string]string{"pending": pending, "approved": approved, "rejected": rejected} {
		page := listEnrollments(t, svc, "state="+state)
		if got := listedDIDs(page); !reflect.DeepEqual(got, []string{did}) || page.Items[0].State != state {
			t.Errorf("state=%s listed %+v, want only %s", state, page.Items, did)
		}
	}

	for _, query := range []string{"state=Maybe", "state=Pending", "state=", "cursor=nonsense"} {
		status, raw := svc.Do(t, http.MethodGet, "/api/v1/enrollments?"+query, svc.AdminToken, nil)
		e := assertRefused(t, status, raw, http.StatusBadRequest, "invalid-request")
		param, _, _ := strings.Cut(query, "=")
		if !strings.Contains(e.Error.Message, param) {
			t.Errorf("?%s: message %q does not name %s", query, e.Error.Message, param)
		}
	}
}

func TestDeletedDeviceCanEnrollAgainWithANewToken(t *testing.T) {
	did := didOf(1)
	svc, _ := pendingWithCA(t, nil, did)
	mustDecide(t, svc, did, "approve", nil)

	if status, raw := svc.Do(t, http.MethodDelete, "/api/v1/devices/"+did, svc.AdminToken, nil); status != http.StatusNoContent {
		t.Fatalf("delete device: status %d, want 204: %s", status, raw)
	}

	status, raw := postEnroll(t, svc, enrollBody(t, createToken(t, svc, "").Token, did, newDeviceKey(t)))
	if status != http.StatusAccepted {
		t.Fatalf("enroll again: status %d, want 202: %s", status, raw)
	}
	page := listEnrollments(t, svc, "")
	if len(page.Items) != 1 || page.Items[0].DID != did || page.Items[0].State != "pending" {
		t.Errorf("listed %+v, want one Pending request of %s", page.Items, did)
	}
}

func TestStatesStoredCapitalizedAreLowercaseAfterARestart(t *testing.T) {
	pending, approved, rejected := didOf(1), didOf(2), didOf(3)
	svc, _ := pendingWithCA(t, nil, pending, approved, rejected)
	mustDecide(t, svc, approved, "approve", nil)
	mustDecide(t, svc, rejected, "deny", map[string]any{"reason": "not ours"})

	// The database as it was while the states were capitalized.
	db := svc.Server.DB().SqlDB
	if _, err := db.Exec(`UPDATE enrollment_requests SET state = upper(substr(state, 1, 1)) || substr(state, 2)`); err != nil {
		t.Fatalf("capitalize the request states: %v", err)
	}
	if _, err := db.Exec(`UPDATE devices SET state = 'Enrolled'`); err != nil {
		t.Fatalf("capitalize the device states: %v", err)
	}
	svc.Stop(t)

	again := fleetdtest.StartWith(t, fleetdtest.Config{Dir: svc.Dir, AdminToken: svc.AdminToken})
	for state, did := range map[string]string{"pending": pending, "approved": approved, "rejected": rejected} {
		if got := listedDIDs(listEnrollments(t, again, "state="+state)); !reflect.DeepEqual(got, []string{did}) {
			t.Errorf("listed %v in state %s after the restart, want [%s]", got, state, did)
		}
	}
	var stored string
	if err := again.Server.DB().SqlDB.QueryRow(`SELECT state FROM devices WHERE did = ?`, approved).Scan(&stored); err != nil || stored != "enrolled" {
		t.Errorf("the device's stored state is %q, %v after the restart, want enrolled", stored, err)
	}
}

func TestApprovalCancelledByItsCallerIsNotReportedAsATimeout(t *testing.T) {
	did := didOf(1)
	signer := newTestSigner(t)
	svc, _ := pendingWithCA(t, signer, did)
	signer.set(signerHangs)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := svc.Server.Enrollment().Approve(ctx, did, nil)
	if !errors.Is(err, enrollment.ErrSignerUnavailable) {
		t.Fatalf("approve: %v, want an error of ErrSignerUnavailable", err)
	}
	if msg := err.Error(); strings.Contains(msg, "within") || !strings.Contains(msg, "cancelled") {
		t.Errorf("approve cancelled by its caller: %q, want it to say the approval was cancelled, not that the signer timed out", msg)
	}
	if got := requestState(t, svc, did); got != "pending" {
		t.Errorf("request is %s after the cancelled approval, want Pending", got)
	}
}
