package fleetdtest_test

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/testutil"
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
				"name": "demo-a", "os_image_repository": "ghcr.io/ns/os", "architecture": "aarch64",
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

// A broker's port is its own from NewBroker to the end of the test, also
// while the broker does not run: the system gives it to no listener on port
// 0 and to no connection that leaves, and no other broker of a test gets it.
func TestABrokersPortIsOneTheSystemGivesNobodyElse(t *testing.T) {
	seen := map[string]bool{}
	for range 3 {
		b := fleetdtest.NewBroker(t)
		_, port, err := net.SplitHostPort(b.Addr)
		if err != nil {
			t.Fatalf("the broker's address %q: %v", b.Addr, err)
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < testutil.FirstClaimedPort || n > testutil.LastClaimedPort {
			t.Errorf("the broker's port is %s, want one of %d to %d, which the system hands out to nobody",
				port, testutil.FirstClaimedPort, testutil.LastClaimedPort)
		}
		if seen[b.Addr] {
			t.Errorf("two brokers that exist at once were given %s", b.Addr)
		}
		seen[b.Addr] = true
	}
}

// A broker whose port something else holds for a moment starts once the
// port is free, instead of failing the test.
func TestABrokerStartsOnceItsPortIsFreeAgain(t *testing.T) {
	b := fleetdtest.StartBroker(t)
	b.Stop(t)
	if conn, err := net.DialTimeout("tcp", b.Addr, time.Second); err == nil {
		conn.Close()
		t.Fatalf("something listens on %s while the broker is stopped", b.Addr)
	}

	taken, err := net.Listen("tcp", b.Addr)
	if err != nil {
		t.Fatalf("take the stopped broker's port: %v", err)
	}
	freed := time.AfterFunc(300*time.Millisecond, func() { _ = taken.Close() })
	defer freed.Stop()
	defer taken.Close()

	b.Start(t)
	// The broker's own listener answers, not the one that held the port: a
	// client the broker knows connects.
	b.Connect(t, broker.FleetService)
}
