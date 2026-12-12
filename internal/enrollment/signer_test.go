package enrollment_test

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/enrollment"
	"github.com/txsvc/fleetctl/internal/fleetd"
)

// parseCertificates parses every PEM certificate of text, and fails the test
// on a block that is not one.
func parseCertificates(t *testing.T, text string) []*x509.Certificate {
	t.Helper()
	var certs []*x509.Certificate
	rest := []byte(text)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			t.Fatalf("PEM block %s, want CERTIFICATE", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatalf("parse certificate: %v", err)
		}
		certs = append(certs, cert)
	}
	return certs
}

func TestLocalSignerIssuesAClientCertificateForTheDIDUnderTheCA(t *testing.T) {
	ca := useTestCA(t)
	now := time.Now().UTC().Truncate(time.Second)
	signer := enrollment.NewLocalSigner(func() time.Time { return now })
	key, did := newDeviceKey(t), didOf(7)
	csr, err := x509.ParseCertificateRequest(csrDER(t, key, did))
	if err != nil {
		t.Fatalf("parse signing request: %v", err)
	}

	var serials []string
	for range 2 {
		raw, err := signer.Sign(context.Background(), csr, did)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		roots := x509.NewCertPool()
		roots.AddCert(ca.Cert)
		cert := verifyCertificate(t, string(raw), key, did, roots)

		if cert.NotBefore.After(now) || now.Sub(cert.NotBefore) > time.Minute {
			t.Errorf("valid from %s, want at most a minute before the time of issue %s", cert.NotBefore, now)
		}
		if d := cert.NotAfter.Sub(now) - 365*24*time.Hour; d < -time.Minute || d > time.Minute {
			t.Errorf("valid until %s, want 365 days after %s within a minute", cert.NotAfter, now)
		}
		if d := cert.NotAfter.Sub(cert.NotBefore) - 365*24*time.Hour; d < -time.Minute || d > time.Minute {
			t.Errorf("valid from %s to %s, want 365 days within a minute", cert.NotBefore, cert.NotAfter)
		}
		if len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
			t.Errorf("extended key usage %v, want client authentication alone", cert.ExtKeyUsage)
		}
		if cert.KeyUsage&x509.KeyUsageDigitalSignature == 0 || cert.IsCA {
			t.Errorf("key usage %v, CA %v; want digital signature and no CA", cert.KeyUsage, cert.IsCA)
		}
		if cert.SerialNumber.BitLen() < 64 {
			t.Errorf("serial %s has %d bits, want a random one of at least 64", cert.SerialNumber, cert.SerialNumber.BitLen())
		}
		if cert.Issuer.String() != ca.Cert.Subject.String() {
			t.Errorf("issuer %s, want the CA %s", cert.Issuer, ca.Cert.Subject)
		}
		serials = append(serials, cert.SerialNumber.String())
	}
	if serials[0] == serials[1] {
		t.Errorf("two certificates have the serial %s", serials[0])
	}
}

func TestLocalSignerCannotIssueWithoutTheCAFiles(t *testing.T) {
	useTestCA(t)
	key, did := newDeviceKey(t), didOf(7)
	csr, err := x509.ParseCertificateRequest(csrDER(t, key, did))
	if err != nil {
		t.Fatalf("parse signing request: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	cases := []struct {
		name, env, value string
	}{
		{"key not configured", "FLEETD_CA_KEY_FILE", ""},
		{"key file missing", "FLEETD_CA_KEY_FILE", missing},
		{"certificate not configured", "FLEETD_CA_CERT_FILE", ""},
		{"certificate file missing", "FLEETD_CA_CERT_FILE", missing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.env, tc.value)
			raw, err := enrollment.NewLocalSigner(time.Now).Sign(context.Background(), csr, did)
			if err == nil || raw != nil {
				t.Fatalf("signed %q with %s=%q, want an error", raw, tc.env, tc.value)
			}
			if !errors.Is(err, enrollment.ErrSignerUnavailable) {
				t.Errorf("error %v, want one of ErrSignerUnavailable", err)
			}
			if !strings.Contains(err.Error(), tc.env) {
				t.Errorf("error %q does not name %s", err, tc.env)
			}
		})
	}
}

func TestUnknownSignerStopsTheFleetServiceAtStart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("FLEETD_SIGNER", "vault")
	dbPath := filepath.Join(dir, "fleetd.db")

	srv, err := fleetd.New(fleetd.Options{DBPath: dbPath, Addr: "127.0.0.1:0", AdminEmail: "admin@example.invalid"})
	if srv != nil {
		_ = srv.Shutdown(context.Background())
		t.Fatalf("New returned a fleet service with FLEETD_SIGNER=vault")
	}
	if err == nil || !strings.Contains(err.Error(), "FLEETD_SIGNER") || !strings.Contains(err.Error(), "vault") {
		t.Errorf("New: error %v, want one naming FLEETD_SIGNER and its value", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the database exists after the refused start: %v", err)
	}

	for _, value := range []string{"local", ""} {
		t.Run("FLEETD_SIGNER="+value, func(t *testing.T) {
			t.Setenv("FLEETD_SIGNER", value)
			did := didOf(1)
			svc, keys := pendingWithCA(t, nil, did)
			mustDecide(t, svc, did, "approve", nil)
			if _, ok := signedOutcome(t, svc, keys[did], did)["certificate"].(string); !ok {
				t.Errorf("no certificate with FLEETD_SIGNER=%q", value)
			}
		})
	}
}

func TestCertManagerSignerWithoutAnIssuerStopsTheFleetServiceAtStart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("FLEETD_SIGNER", "cert-manager")
	t.Setenv("FLEETD_SIGNER_ISSUER", "")
	dbPath := filepath.Join(dir, "fleetd.db")

	if signer, err := enrollment.NewSigner("cert-manager", enrollment.Settings{}, nil); err == nil || !strings.Contains(err.Error(), "FLEETD_SIGNER_ISSUER") {
		t.Errorf("NewSigner(cert-manager) without an issuer: %v, %v; want an error naming FLEETD_SIGNER_ISSUER", signer, err)
	}

	srv, err := fleetd.New(fleetd.Options{DBPath: dbPath, Addr: "127.0.0.1:0", AdminEmail: "admin@example.invalid"})
	if srv != nil {
		_ = srv.Shutdown(context.Background())
		t.Fatalf("New returned a fleet service with FLEETD_SIGNER=cert-manager and no issuer")
	}
	if err == nil || !strings.Contains(err.Error(), "FLEETD_SIGNER_ISSUER") {
		t.Errorf("New: error %v, want one naming FLEETD_SIGNER_ISSUER", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the database exists after the refused start: %v", err)
	}

	t.Setenv("FLEETD_SIGNER_ISSUER", "fleetd-ca-issuer")
	if signer, err := enrollment.NewSigner("cert-manager", enrollment.Settings{}, nil); err != nil || signer == nil {
		t.Errorf("NewSigner(cert-manager) with an issuer: %v, %v; want a signer", signer, err)
	}
}
