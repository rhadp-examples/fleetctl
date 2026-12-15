package enrollment_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// signOutcome returns the signature a device sends with its request for the
// outcome of did at the timestamp ts: base64 of key's ASN.1 ECDSA signature
// over the SHA-256 of "GET /enroll/requests/<did>", a line feed and ts.
func signOutcome(t *testing.T, key *ecdsa.PrivateKey, did, ts string) string {
	t.Helper()
	digest := sha256.Sum256([]byte("GET /enroll/requests/" + did + "\n" + ts))
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// getOutcome asks for the outcome of did with headers and no operator
// credential, and returns the answer.
func getOutcome(t *testing.T, svc *fleetdtest.Service, did string, headers map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, svc.URL+"/enroll/requests/"+did, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET outcome of %s: %v", did, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, raw
}

// signedHeaders returns the headers of a request for the outcome of did at
// ts, signed by key over the path of signedDID.
func signedHeaders(t *testing.T, key *ecdsa.PrivateKey, signedDID string, ts time.Time) map[string]string {
	t.Helper()
	stamp := ts.UTC().Format(time.RFC3339)
	return map[string]string{
		"X-Fleet-Timestamp": stamp,
		"X-Fleet-Signature": signOutcome(t, key, signedDID, stamp),
	}
}

func TestOutcomeIsRefusedAlikeUnlessSignedInTimeByTheRequestsKey(t *testing.T) {
	clock := newTestClock()
	svc := startWithClock(t, clock)
	key, otherKey := newDeviceKey(t), newDeviceKey(t)
	did, otherDID, unknownDID := didOf(1), didOf(2), didOf(3)
	mustEnroll(t, svc, enrollBody(t, createToken(t, svc, "").Token, did, key))
	mustEnroll(t, svc, enrollBody(t, createToken(t, svc, "").Token, otherDID, otherKey))
	now := clock.Now()

	for _, offset := range []time.Duration{0, -300 * time.Second, 300 * time.Second} {
		status, raw := getOutcome(t, svc, did, signedHeaders(t, key, did, now.Add(offset)))
		if status != http.StatusOK {
			t.Fatalf("signed %s from the clock: status %d, want 200: %s", offset, status, raw)
		}
		var answer map[string]any
		fleetdtest.Decode(t, raw, &answer)
		if want := map[string]any{"did": did, "state": "pending"}; !reflect.DeepEqual(answer, want) {
			t.Errorf("signed %s from the clock: answered %v, want %v", offset, answer, want)
		}
	}

	stamp := now.Format(time.RFC3339)
	cases := []struct {
		name    string
		did     string
		headers map[string]string
	}{
		{"no headers", did, nil},
		{"no signature", did, map[string]string{"X-Fleet-Timestamp": stamp}},
		{"no timestamp", did, map[string]string{"X-Fleet-Signature": signOutcome(t, key, did, stamp)}},
		{"timestamp not RFC 3339", did, map[string]string{
			"X-Fleet-Timestamp": "yesterday", "X-Fleet-Signature": signOutcome(t, key, did, "yesterday"),
		}},
		{"signature not base64", did, map[string]string{"X-Fleet-Timestamp": stamp, "X-Fleet-Signature": "%%%"}},
		{"timestamp 301 s old", did, signedHeaders(t, key, did, now.Add(-301*time.Second))},
		{"timestamp 301 s ahead", did, signedHeaders(t, key, did, now.Add(301*time.Second))},
		{"signature by another key", did, signedHeaders(t, otherKey, did, now)},
		{"signature over another DID's path", did, signedHeaders(t, key, otherDID, now)},
		{"unknown DID with a well-formed signature", unknownDID, signedHeaders(t, key, unknownDID, now)},
	}
	bodies := map[string][]byte{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := getOutcome(t, svc, tc.did, tc.headers)
			assertRefused(t, status, raw, http.StatusUnauthorized, "unauthenticated")
			if bytes.Contains(raw, []byte(tc.did)) {
				t.Errorf("the refusal names the DID: %s", raw)
			}
			bodies[tc.name] = raw
		})
	}
	wrong, unknown := bodies["signature by another key"], bodies["unknown DID with a well-formed signature"]
	if wrong == nil || !bytes.Equal(wrong, unknown) {
		t.Errorf("the refusal of an unknown DID %q differs from that of a wrong signature %q", unknown, wrong)
	}
	for name, raw := range bodies {
		if !bytes.Equal(raw, wrong) {
			t.Errorf("the refusal %q is %q, want the same body as every other %q", name, raw, wrong)
		}
	}
}

// signedOutcome asks for the outcome of did with a request signed by key at
// the current time, fails the test unless the fleet service answers 200, and
// returns the answer.
func signedOutcome(t *testing.T, svc *fleetdtest.Service, key *ecdsa.PrivateKey, did string) map[string]any {
	t.Helper()
	status, raw := getOutcome(t, svc, did, signedHeaders(t, key, did, time.Now()))
	if status != http.StatusOK {
		t.Fatalf("outcome of %s: status %d, want 200: %s", did, status, raw)
	}
	var answer map[string]any
	fleetdtest.Decode(t, raw, &answer)
	return answer
}

func TestOutcomeAnswersEachStateWithTheCertificateOnceApproved(t *testing.T) {
	did := didOf(1)
	t.Setenv("FLEETD_BROKER_PUBLIC_URL", "tls://broker.example:8883")
	svc, keys := pendingWithCA(t, nil, did)
	key := keys[did]

	if got, want := signedOutcome(t, svc, key, did), map[string]any{"did": did, "state": "pending"}; !reflect.DeepEqual(got, want) {
		t.Errorf("pending: answered %v, want %v", got, want)
	}

	mustDecide(t, svc, did, "deny", map[string]any{"reason": "unknown serial"})
	if got, want := signedOutcome(t, svc, key, did), map[string]any{"did": did, "state": "rejected", "reason": "unknown serial"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rejected: answered %v, want %v", got, want)
	}

	mustDecide(t, svc, did, "reopen", nil)
	mustDecide(t, svc, did, "approve", nil)
	answer := signedOutcome(t, svc, key, did)
	if len(answer) != 5 || answer["did"] != did || answer["state"] != "approved" {
		t.Fatalf("approved: answered %v, want did, state Approved, certificate, ca_certificates and broker_url", answer)
	}
	// The broker's address is the setting's value as it is, and only an
	// approved device is told it: the answers above hold none.
	if got, want := answer["broker_url"], "tls://broker.example:8883"; got != want {
		t.Errorf("approved: broker_url %v, want %s", got, want)
	}
	cert, _ := answer["certificate"].(string)
	bundle, _ := answer["ca_certificates"].(string)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(bundle)) {
		t.Fatalf("ca_certificates holds no PEM certificate: %q", bundle)
	}
	verifyCertificate(t, cert, key, did, roots)
}

func TestApprovedOutcomeTellsNoBrokerWhenTheFleetServiceHasNoneAndFollowsTheSetting(t *testing.T) {
	did := didOf(1)
	t.Setenv("FLEETD_BROKER_PUBLIC_URL", "")
	svc, keys := pendingWithCA(t, nil, did)
	mustDecide(t, svc, did, "approve", nil)

	answer := signedOutcome(t, svc, keys[did], did)
	if _, told := answer["broker_url"]; told || len(answer) != 4 {
		t.Errorf("without a broker: answered %v, want did, state, certificate and ca_certificates alone", answer)
	}

	// The setting is read for each answer, as the CA certificates are.
	t.Setenv("FLEETD_BROKER_PUBLIC_URL", "tls://10.0.2.2:8883")
	if got := signedOutcome(t, svc, keys[did], did)["broker_url"]; got != "tls://10.0.2.2:8883" {
		t.Errorf("after the setting changed: broker_url %v, want tls://10.0.2.2:8883", got)
	}
}

func TestOutcomeOfAStoredSigningRequestThatCannotBeReadIsRefusedAndLogged(t *testing.T) {
	did := didOf(1)
	svc, keys := pendingWithCA(t, nil, did)
	if _, err := svc.Server.DB().SqlDB.Exec(`UPDATE enrollment_requests SET csr = 'not a signing request' WHERE did = ?`, did); err != nil {
		t.Fatalf("spoil the stored signing request: %v", err)
	}
	logged := captureLog(t)

	status, raw := getOutcome(t, svc, did, signedHeaders(t, keys[did], did, time.Now()))
	assertRefused(t, status, raw, http.StatusUnauthorized, "unauthenticated")
	if text := logged.String(); !strings.Contains(text, did) || !strings.Contains(text, "signing request") {
		t.Errorf("the log does not say that the signing request of %s cannot be read: %s", did, text)
	}
}
