package fleetdtest_test

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"testing"

	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
)

// Tests that each start a fleet service with a broker of its own run side by
// side, and each fleet service answers and signs with the CA of its own
// broker, not with that of a test beside it.
func TestFleetServicesWithTheirBrokersRunInParallelTestsEachUnderItsOwnCA(t *testing.T) {
	for i := range 4 {
		t.Run(fmt.Sprintf("service-%d", i), func(t *testing.T) {
			t.Parallel()
			b := fleetdtest.StartBroker(t)
			svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b})

			status, raw := svc.Do(t, http.MethodGet, "/api/v1/ca", svc.AdminToken, nil)
			if status != http.StatusOK {
				t.Fatalf("GET /api/v1/ca: status %d, want 200: %s", status, raw)
			}
			var answer struct {
				Certificates []struct {
					PEM string `json:"pem"`
				} `json:"certificates"`
			}
			fleetdtest.Decode(t, raw, &answer)
			if len(answer.Certificates) != 1 {
				t.Fatalf("GET /api/v1/ca answered %d certificates, want the one of the test's CA: %s", len(answer.Certificates), raw)
			}
			if got := parseCertificate(t, answer.Certificates[0].PEM); !got.Equal(b.CA.Cert) {
				t.Errorf("GET /api/v1/ca answered the CA %s, want the CA of the test's own broker, %s", got.SerialNumber, b.CA.Cert.SerialNumber)
			}

			status, raw = svc.Do(t, http.MethodPost, "/api/v1/device-types", svc.AdminToken, map[string]any{
				"name": "demo-a", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
			})
			if status != http.StatusCreated {
				t.Fatalf("create the device type: status %d: %s", status, raw)
			}
			did := fmt.Sprintf("%032x", i+1)
			svc.RequestEnrollment(t, did, "demo-a")
			if status, raw := svc.Do(t, http.MethodPost, "/api/v1/enrollments/"+did+"/approve", svc.AdminToken, nil); status != http.StatusOK {
				t.Fatalf("approve %s: status %d, want 200: %s", did, status, raw)
			}
			request, err := svc.Server.Enrollment().Request(context.Background(), did)
			if err != nil {
				t.Fatalf("read the enrollment request of %s: %v", did, err)
			}
			roots := x509.NewCertPool()
			roots.AddCert(b.CA.Cert)
			device := parseCertificate(t, request.Certificate)
			if _, err := device.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
				t.Errorf("the certificate of the approved device is not under the CA of the test's own broker: %v", err)
			}
		})
	}
}

// parseCertificate parses the first PEM certificate of text.
func parseCertificate(t *testing.T, text string) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		t.Fatalf("no PEM block in %q", text)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse the certificate: %v", err)
	}
	return cert
}
