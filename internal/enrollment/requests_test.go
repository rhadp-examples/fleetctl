package enrollment_test

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/audit"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/fleets"
)

// didOf returns a well-formed DID, 32 lowercase hexadecimal characters, made
// from n.
func didOf(n int) string {
	return fmt.Sprintf("%032x", n)
}

// newDeviceKey makes a P-256 key pair, as a device makes its own.
func newDeviceKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return key
}

// csrDER returns a certificate signing request with common name cn, signed by
// key, in DER form.
func csrDER(t *testing.T, key crypto.Signer, cn string) []byte {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: cn},
	}, key)
	if err != nil {
		t.Fatalf("create signing request: %v", err)
	}
	return der
}

// csrPEM returns a certificate signing request with common name cn, signed by
// key, in PEM form.
func csrPEM(t *testing.T, key crypto.Signer, cn string) string {
	t.Helper()
	return pemCSR(csrDER(t, key, cn))
}

// pemCSR encodes der as a PEM certificate signing request.
func pemCSR(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

// enrollBody is the body of an enrollment request of did with token and a
// signing request by key.
func enrollBody(t *testing.T, token, did string, key crypto.Signer) map[string]any {
	t.Helper()
	return map[string]any{
		"token":        token,
		"did":          did,
		"device_type":  "demo-a",
		"architecture": "aarch64",
		"csr":          csrPEM(t, key, did),
	}
}

// postEnroll sends an enrollment request with body and no operator
// credential, and returns the answer.
func postEnroll(t *testing.T, svc *fleetdtest.Service, body any) (int, []byte) {
	t.Helper()
	return svc.Do(t, http.MethodPost, "/enroll/requests", "", body)
}

// mustEnroll sends an enrollment request with body and fails the test unless
// the fleet service answers 202.
func mustEnroll(t *testing.T, svc *fleetdtest.Service, body map[string]any) {
	t.Helper()
	if status, raw := postEnroll(t, svc, body); status != http.StatusAccepted {
		t.Fatalf("enroll %v: status %d, want 202: %s", body["did"], status, raw)
	}
}

// assertRefused fails the test unless the answer is status with errorType.
func assertRefused(t *testing.T, status int, raw []byte, wantStatus int, errorType string) fleetdtest.ErrorBody {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status %d, want %d: %s", status, wantStatus, raw)
	}
	e := fleetdtest.DecodeError(t, raw)
	if e.Error.ErrorType != errorType {
		t.Errorf("error_type %q, want %s", e.Error.ErrorType, errorType)
	}
	return e
}

// requestCount returns how many enrollment requests the fleet service's
// database holds.
func requestCount(t *testing.T, svc *fleetdtest.Service) int {
	t.Helper()
	var n int
	if err := svc.Server.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM enrollment_requests`).Scan(&n); err != nil {
		t.Fatalf("count enrollment requests: %v", err)
	}
	return n
}

// deviceCount returns how many devices the fleet service's database holds.
func deviceCount(t *testing.T, svc *fleetdtest.Service) int {
	t.Helper()
	var n int
	if err := svc.Server.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM devices`).Scan(&n); err != nil {
		t.Fatalf("count devices: %v", err)
	}
	return n
}

// auditEntryCount returns how many entries the audit log holds.
func auditEntryCount(t *testing.T, svc *fleetdtest.Service) int {
	t.Helper()
	page, err := svc.Server.AuditLog().List(context.Background(), audit.Filter{Limit: audit.MaxLimit})
	if err != nil {
		t.Fatalf("list audit entries: %v", err)
	}
	if page.NextCursor != "" {
		t.Fatalf("more than %d audit entries", audit.MaxLimit)
	}
	return len(page.Items)
}

// setRequestState puts the enrollment request of did in state with reason,
// as an operator's decision would.
func setRequestState(t *testing.T, svc *fleetdtest.Service, did, state, reason string) {
	t.Helper()
	res, err := svc.Server.DB().SqlDB.Exec(`UPDATE enrollment_requests SET state = ?, reason = ? WHERE did = ?`, state, reason, did)
	if err != nil {
		t.Fatalf("set request %s %s: %v", did, state, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("set request %s %s: %d rows changed, want 1", did, state, n)
	}
}

// addPendingRequests puts n pending enrollment requests in the database, for
// the DIDs didOf(1000000) on.
func addPendingRequests(t *testing.T, svc *fleetdtest.Service, n int) {
	t.Helper()
	tx, err := svc.Server.DB().SqlDB.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixNano()
	for i := range n {
		if _, err := tx.Exec(`INSERT INTO enrollment_requests (did, state, device_type, architecture, csr, token_id, requested_ns)
			VALUES (?, 'Pending', 'demo-a', 'aarch64', '', '', ?)`, didOf(1000000+i), now); err != nil {
			t.Fatalf("add pending request %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// assertUnused fails the test unless the token id is listed as unused.
func assertUnused(t *testing.T, svc *fleetdtest.Service, id string) {
	t.Helper()
	if got := tokenState(t, svc, id); got.State != "unused" || got.UsedBy != nil {
		t.Errorf("token %s is %s used by %v, want unused", id, got.State, got.UsedBy)
	}
}

func TestEnrollmentRequestWithAnUnusedTokenIsPendingAndUsesTheToken(t *testing.T) {
	clock := newTestClock()
	svc := startWithClock(t, clock)
	tok := createToken(t, svc, "")
	did := didOf(1)

	status, raw := postEnroll(t, svc, enrollBody(t, tok.Token, did, newDeviceKey(t)))
	if status != http.StatusAccepted {
		t.Fatalf("status %d, want 202: %s", status, raw)
	}
	var answer map[string]any
	fleetdtest.Decode(t, raw, &answer)
	if want := map[string]any{"did": did, "state": "Pending"}; !reflect.DeepEqual(answer, want) {
		t.Errorf("answered %v, want %v", answer, want)
	}

	got := tokenState(t, svc, tok.ID)
	if got.State != "used" || got.UsedBy == nil || *got.UsedBy != did {
		t.Errorf("token is %s used by %v, want used by %s", got.State, got.UsedBy, did)
	}

	req, err := svc.Server.Enrollment().Request(context.Background(), did)
	if err != nil {
		t.Fatalf("read request %s: %v", did, err)
	}
	if req.DID != did || req.State != "Pending" || req.DeviceType != "demo-a" || req.Architecture != "aarch64" {
		t.Errorf("stored request %+v, want %s Pending demo-a aarch64", req, did)
	}
	if !req.RequestedAt.Equal(clock.Now()) {
		t.Errorf("requested at %s, want %s", req.RequestedAt, clock.Now())
	}
	if req.Reason != nil || req.DecidedAt != nil {
		t.Errorf("pending request has reason %v and decided_at %v, want neither", req.Reason, req.DecidedAt)
	}
}

func TestEnrollmentRequestWithoutAValidTokenIsRefusedAndStoresNothing(t *testing.T) {
	clock := newTestClock()
	svc := startWithClock(t, clock)

	usedByOther := createToken(t, svc, "")
	mustEnroll(t, svc, enrollBody(t, usedByOther.Token, didOf(1), newDeviceKey(t)))
	revoked := createToken(t, svc, "")
	if status, raw := revokeToken(t, svc, revoked.ID); status != http.StatusNoContent {
		t.Fatalf("revoke: status %d, want 204: %s", status, raw)
	}
	expired := createToken(t, svc, "1m")
	clock.Advance(2 * time.Minute)
	valid := createToken(t, svc, "")

	cases := []struct {
		name  string
		token *string
	}{
		{"no token", nil},
		{"empty token", ptr("")},
		{"unknown token", ptr("nonsense")},
		{"expired token", &expired.Token},
		{"revoked token", &revoked.Token},
		{"token used by another DID", &usedByOther.Token},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := enrollBody(t, "", didOf(100+i), newDeviceKey(t))
			delete(body, "token")
			if tc.token != nil {
				body["token"] = *tc.token
			}
			tokensBefore := allTokens(t, svc)
			requests, devices, entries := requestCount(t, svc), deviceCount(t, svc), auditEntryCount(t, svc)

			status, raw := postEnroll(t, svc, body)
			assertRefused(t, status, raw, http.StatusUnauthorized, "invalid-enrollment-token")

			if !reflect.DeepEqual(allTokens(t, svc), tokensBefore) {
				t.Errorf("tokens changed by the refusal")
			}
			if n := requestCount(t, svc); n != requests {
				t.Errorf("%d enrollment requests after the refusal, want %d", n, requests)
			}
			if n := deviceCount(t, svc); n != devices {
				t.Errorf("%d devices after the refusal, want %d", n, devices)
			}
			if n := auditEntryCount(t, svc); n != entries {
				t.Errorf("%d audit entries after the refusal, want %d", n, entries)
			}
		})
	}
	assertUnused(t, svc, valid.ID)
}

func TestEnrollmentRequestForADIDInUseIsRefusedAndLeavesTheTokenUnused(t *testing.T) {
	svc := fleetdtest.Start(t)
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/device-types", svc.AdminToken, map[string]any{
		"name": "demo-a", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
	})
	if status != http.StatusCreated {
		t.Fatalf("create device type: status %d, want 201: %s", status, raw)
	}

	pending, rejected, device := didOf(1), didOf(2), didOf(3)
	mustEnroll(t, svc, enrollBody(t, createToken(t, svc, "").Token, pending, newDeviceKey(t)))
	mustEnroll(t, svc, enrollBody(t, createToken(t, svc, "").Token, rejected, newDeviceKey(t)))
	setRequestState(t, svc, rejected, "Rejected", "not ours")
	if _, err := svc.Server.Fleets().AddDevice(context.Background(), fleets.Device{DID: device, DeviceType: "demo-a"}); err != nil {
		t.Fatalf("add device: %v", err)
	}

	cases := []struct {
		name string
		did  string
	}{
		{"DID pending under another key", pending},
		{"DID rejected", rejected},
		{"DID of an existing device", device},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			second := createToken(t, svc, "")
			before, beforeErr := svc.Server.Enrollment().Request(context.Background(), tc.did)
			requests := requestCount(t, svc)

			status, raw := postEnroll(t, svc, enrollBody(t, second.Token, tc.did, newDeviceKey(t)))
			e := assertRefused(t, status, raw, http.StatusConflict, "did-in-use")
			if !strings.Contains(e.Error.Message, tc.did) {
				t.Errorf("message %q does not name the DID", e.Error.Message)
			}

			assertUnused(t, svc, second.ID)
			if n := requestCount(t, svc); n != requests {
				t.Errorf("%d enrollment requests after the refusal, want %d", n, requests)
			}
			after, afterErr := svc.Server.Enrollment().Request(context.Background(), tc.did)
			if !reflect.DeepEqual(after, before) || (beforeErr == nil) != (afterErr == nil) {
				t.Errorf("request of %s changed by the refusal: before %+v (%v), after %+v (%v)", tc.did, before, beforeErr, after, afterErr)
			}
		})
	}
}

func TestRepeatedEnrollmentRequestIsAnsweredWithItsCurrentStateAndStoresNothingNew(t *testing.T) {
	svc := fleetdtest.Start(t)
	tok := createToken(t, svc, "")
	did := didOf(1)
	body := enrollBody(t, tok.Token, did, newDeviceKey(t))

	var answers [2]map[string]any
	for i := range answers {
		status, raw := postEnroll(t, svc, body)
		if status != http.StatusAccepted {
			t.Fatalf("post %d: status %d, want 202: %s", i+1, status, raw)
		}
		fleetdtest.Decode(t, raw, &answers[i])
	}
	if want := map[string]any{"did": did, "state": "Pending"}; !reflect.DeepEqual(answers[0], want) || !reflect.DeepEqual(answers[1], want) {
		t.Errorf("answered %v and %v, want %v twice", answers[0], answers[1], want)
	}
	if n := requestCount(t, svc); n != 1 {
		t.Errorf("%d enrollment requests, want 1", n)
	}

	setRequestState(t, svc, did, "Rejected", "not ours")
	status, raw := postEnroll(t, svc, body)
	if status != http.StatusAccepted {
		t.Fatalf("post after rejection: status %d, want 202: %s", status, raw)
	}
	var again map[string]any
	fleetdtest.Decode(t, raw, &again)
	if again["did"] != did || again["state"] != "Rejected" {
		t.Errorf("answered %v after rejection, want did %s state Rejected", again, did)
	}

	otherKey := enrollBody(t, tok.Token, did, newDeviceKey(t))
	status, raw = postEnroll(t, svc, otherKey)
	assertRefused(t, status, raw, http.StatusUnauthorized, "invalid-enrollment-token")
	if n := requestCount(t, svc); n != 1 {
		t.Errorf("%d enrollment requests after another key, want 1", n)
	}
}

func TestInvalidEnrollmentRequestIsRefusedNamingTheFieldAndLeavesTheTokenUnused(t *testing.T) {
	svc := fleetdtest.Start(t)
	tok := createToken(t, svc, "")
	did := didOf(1)
	key := newDeviceKey(t)

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	p384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-384 key: %v", err)
	}
	corrupted := csrDER(t, key, did)
	corrupted[len(corrupted)-1] ^= 0xff

	with := func(field string, value any) any {
		b := enrollBody(t, tok.Token, did, key)
		if value == nil {
			delete(b, field)
		} else {
			b[field] = value
		}
		return b
	}
	upper := strings.ToUpper("abcdef" + did[6:])

	cases := []struct {
		name  string
		body  any
		field string
	}{
		{"not JSON", []byte(`{"did": `), "body"},
		{"not an object", []byte(`[]`), "body"},
		{"unknown field", with("color", "red"), "color"},
		{"no did", with("did", nil), "did"},
		{"no device type", with("device_type", nil), "device_type"},
		{"no architecture", with("architecture", nil), "architecture"},
		{"no signing request", with("csr", nil), "csr"},
		{"DID of 31 characters", with("did", did[1:]), "did"},
		{"DID with upper-case letters", map[string]any{
			"token": tok.Token, "did": upper, "device_type": "demo-a", "architecture": "aarch64", "csr": csrPEM(t, key, upper),
		}, "did"},
		{"DID a number", with("did", 7), "did"},
		{"architecture outside its values", with("architecture", "arm64"), "architecture"},
		{"signing request not PEM", with("csr", "not a signing request"), "csr"},
		{"PEM of another kind", with("csr", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: csrDER(t, key, did)}))), "csr"},
		{"signing request that does not parse", with("csr", pemCSR([]byte("garbage"))), "csr"},
		{"RSA signing request", with("csr", csrPEM(t, rsaKey, did)), "csr"},
		{"P-384 signing request", with("csr", csrPEM(t, p384Key, did)), "csr"},
		{"common name other", with("csr", csrPEM(t, key, "other")), "csr"},
		{"corrupted signature", with("csr", pemCSR(corrupted)), "csr"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := postEnroll(t, svc, tc.body)
			e := assertRefused(t, status, raw, http.StatusBadRequest, "invalid-request")
			if !strings.Contains(e.Error.Message, tc.field) {
				t.Errorf("message %q does not name %s", e.Error.Message, tc.field)
			}
			assertUnused(t, svc, tok.ID)
			if n := requestCount(t, svc); n != 0 {
				t.Errorf("%d enrollment requests after the refusal, want 0", n)
			}
		})
	}
}

func TestEnrollmentRequestIsRefusedWhileAThousandArePending(t *testing.T) {
	svc := fleetdtest.Start(t)
	addPendingRequests(t, svc, 1000)
	tok := createToken(t, svc, "")
	body := enrollBody(t, tok.Token, didOf(1), newDeviceKey(t))

	status, raw := postEnroll(t, svc, body)
	assertRefused(t, status, raw, http.StatusTooManyRequests, "too-many-pending")
	assertUnused(t, svc, tok.ID)
	if n := requestCount(t, svc); n != 1000 {
		t.Errorf("%d enrollment requests after the refusal, want 1000", n)
	}

	setRequestState(t, svc, didOf(1000000), "Rejected", "too many")
	status, raw = postEnroll(t, svc, body)
	if status != http.StatusAccepted {
		t.Fatalf("with 999 pending: status %d, want 202: %s", status, raw)
	}
}

func TestOversizedEnrollmentRequestIsRefused(t *testing.T) {
	svc := fleetdtest.Start(t)
	tok := createToken(t, svc, "")
	body := fmt.Sprintf(`{"token": %q, "did": %q, "device_type": "demo-a", "architecture": "aarch64", "csr": "%s"}`,
		tok.Token, didOf(1), strings.Repeat("A", 17*1024))

	status, raw := postEnroll(t, svc, []byte(body))
	assertRefused(t, status, raw, http.StatusRequestEntityTooLarge, "too-large")
	assertUnused(t, svc, tok.ID)
	if n := requestCount(t, svc); n != 0 {
		t.Errorf("%d enrollment requests after the refusal, want 0", n)
	}
}

// ptr returns a pointer to s.
func ptr(s string) *string { return &s }
