package fleetd

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/pki"
)

// caBody is the body of GET /api/v1/ca.
type caBody struct {
	Certificates []struct {
		PEM      string `json:"pem"`
		NotAfter string `json:"not_after"`
	} `json:"certificates"`
	Replacing *bool `json:"replacing"`
}

// writeTestCA makes a CA certificate, writes it in PEM form to a file of the
// test's own and points FLEETD_CA_CERT_FILE at it.
func writeTestCA(t *testing.T) *x509.Certificate {
	t.Helper()
	ca, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	path := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(path, ca.CertPEM(), 0o644); err != nil {
		t.Fatalf("write CA certificate: %v", err)
	}
	t.Setenv("FLEETD_CA_CERT_FILE", path)
	return ca.Cert
}

// assertServesCA asserts that raw is the answer for exactly the certificate
// want.
func assertServesCA(t *testing.T, raw []byte, want *x509.Certificate) {
	t.Helper()
	var got caBody
	decode(t, raw, &got)
	if len(got.Certificates) != 1 {
		t.Fatalf("got %d certificates, want 1: %s", len(got.Certificates), raw)
	}
	block, rest := pem.Decode([]byte(got.Certificates[0].PEM))
	if block == nil || block.Type != "CERTIFICATE" || strings.TrimSpace(string(rest)) != "" {
		t.Fatalf("pem is not one PEM certificate: %q", got.Certificates[0].PEM)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse pem: %v", err)
	}
	if !cert.Equal(want) {
		t.Errorf("pem holds %q, serial %s; want the configured CA, serial %s", cert.Subject, cert.SerialNumber, want.SerialNumber)
	}
	notAfter, err := time.Parse(time.RFC3339, got.Certificates[0].NotAfter)
	if err != nil {
		t.Fatalf("not_after %q is not an RFC 3339 time: %v", got.Certificates[0].NotAfter, err)
	}
	if !notAfter.Equal(want.NotAfter) {
		t.Errorf("not_after = %s, want %s", notAfter, want.NotAfter)
	}
	if got.Replacing == nil || *got.Replacing {
		t.Errorf("replacing = %v, want false: %s", got.Replacing, raw)
	}
}

func TestCAAnswersTheConfiguredCertificateToAnyCredential(t *testing.T) {
	want := writeTestCA(t)
	ts := newTestServer(t)
	userID := ts.createLocalUser(t, "operator")
	apiKey := ts.mustCreateAPIKey(t, userID)
	agentID := ts.createLocalUser(t, "agent")
	pat := ts.mustCreateToken(t, agentID, "audit:read")

	tests := []struct {
		name  string
		token string
	}{
		{name: "admin token", token: ts.adminToken},
		{name: "API key of a user", token: apiKey},
		{name: "token with only audit:read", token: pat},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, raw := do(t, http.MethodGet, ts.url+"/api/v1/ca", tt.token, nil)
			if status != http.StatusOK {
				t.Fatalf("status %d, want 200: %s", status, raw)
			}
			assertServesCA(t, raw, want)
		})
	}
}

func TestCAServesTheFileAsItIsAtEachRequest(t *testing.T) {
	writeTestCA(t)
	ts := newTestServer(t)
	if status, raw := do(t, http.MethodGet, ts.url+"/api/v1/ca", ts.adminToken, nil); status != http.StatusOK {
		t.Fatalf("first GET status %d, want 200: %s", status, raw)
	}

	// Another CA, written to another file, is served without a restart.
	want := writeTestCA(t)
	status, raw := do(t, http.MethodGet, ts.url+"/api/v1/ca", ts.adminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("second GET status %d, want 200: %s", status, raw)
	}
	assertServesCA(t, raw, want)
}

func TestCARefusesCallersWithoutAValidCredential(t *testing.T) {
	writeTestCA(t)
	ts := newTestServer(t)

	tests := []struct {
		name  string
		token string
	}{
		{name: "no Authorization header"},
		{name: "unknown credential", token: "nonsense"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, raw := do(t, http.MethodGet, ts.url+"/api/v1/ca", tt.token, nil)
			if status != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401: %s", status, raw)
			}
			var e errorBody
			decode(t, raw, &e)
			if e.Error.Code != http.StatusUnauthorized || e.Error.ErrorType != "unauthenticated" {
				t.Errorf("error %+v, want code 401 and error_type unauthenticated", e.Error)
			}
			if strings.Contains(string(raw), "certificates") || strings.Contains(string(raw), "BEGIN CERTIFICATE") {
				t.Errorf("refusal carries a certificate: %s", raw)
			}
		})
	}
}

func TestCAAnswers503WhenNoCertificateIsConfigured(t *testing.T) {
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "not-pem.crt")
	if err := os.WriteFile(notPEM, []byte("this is not a certificate\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := newTestServer(t)

	tests := []struct {
		name string
		set  func(t *testing.T)
	}{
		{name: "variable unset", set: func(t *testing.T) {
			t.Setenv("FLEETD_CA_CERT_FILE", "")
			os.Unsetenv("FLEETD_CA_CERT_FILE")
		}},
		{name: "file missing", set: func(t *testing.T) {
			t.Setenv("FLEETD_CA_CERT_FILE", filepath.Join(dir, "missing.crt"))
		}},
		{name: "file not PEM", set: func(t *testing.T) {
			t.Setenv("FLEETD_CA_CERT_FILE", notPEM)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.set(t)
			status, raw := do(t, http.MethodGet, ts.url+"/api/v1/ca", ts.adminToken, nil)
			if status != http.StatusServiceUnavailable {
				t.Fatalf("status %d, want 503: %s", status, raw)
			}
			var e errorBody
			decode(t, raw, &e)
			if e.Error.Code != http.StatusServiceUnavailable || e.Error.ErrorType != "unavailable" {
				t.Errorf("error %+v, want code 503 and error_type unavailable", e.Error)
			}
			if !strings.Contains(e.Error.Message, "FLEETD_CA_CERT_FILE") {
				t.Errorf("message %q does not name FLEETD_CA_CERT_FILE", e.Error.Message)
			}
		})
	}
}
