package registry_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/registry"
	"github.com/rhadp/fleetctl/internal/registry/registrytest"
)

// smokeDeviceType is the device type of the devices of a whole.
const smokeDeviceType = "demo-a"

// whole is the front beside everything it works with: a fleet service and
// the broker it tells the front through, and an upstream registry that
// serves nobody without the credential the front holds.
type whole struct {
	broker *fleetdtest.Broker
	svc    *fleetdtest.Service
	up     *registrytest.Registry
	front  *testFront
}

// startWhole starts a broker, a fleet service at it that nudges nobody, an
// upstream registry that requires upstreamCredential and a front that
// holds it, and creates the device type smokeDeviceType, whose OS images
// are in the repository acme/os of the registry.
func startWhole(t *testing.T) *whole {
	t.Helper()
	w := &whole{broker: fleetdtest.StartBroker(t)}
	w.svc = fleetdtest.StartWith(t, fleetdtest.Config{Broker: w.broker, NoNudges: true, BrokerRetryCap: 2 * time.Second})
	w.up = registrytest.Start(t, registrytest.Options{Basic: &upstreamCredential})

	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	if err := w.broker.ClientCert(t, broker.FleetRegistry).Write(certFile, keyFile); err != nil {
		t.Fatalf("write the front's broker client certificate: %v", err)
	}
	w.front = startFront(t, func(o *registry.Options) {
		withUpstreams(t, map[string]registrytest.Credential{w.up.Host: upstreamCredential}, w.up)(o)
		// Device certificates and the broker's are under the fleet's CA.
		o.CAFile = w.broker.CAFile
		o.BrokerURL, o.BrokerClientCertFile, o.BrokerClientKeyFile = w.broker.URL, certFile, keyFile
		o.BrokerRetryCap = 200 * time.Millisecond
	})
	w.do(t, http.MethodPost, "/api/v1/device-types", map[string]any{
		"name": smokeDeviceType, "os_image_repository": w.up.Host + "/acme/os", "architecture": "aarch64",
	}, http.StatusCreated)
	return w
}

// do sends the fleet service a request with the admin token and fails the
// test unless it is answered with the status want.
func (w *whole) do(t *testing.T, method, path string, body any, want int) []byte {
	t.Helper()
	status, raw := w.svc.Do(t, method, path, w.svc.AdminToken, body)
	if status != want {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, status, want, raw)
	}
	return raw
}

// enroll has a device with the DID did enroll as a device does: it asks
// with a signing request of a key of its own, an operator approves it, and
// it fetches its outcome. It returns the device's certificate and key.
func (w *whole) enroll(t *testing.T, did string) *pki.KeyPair {
	t.Helper()
	var issued struct {
		Items []struct {
			Token string `json:"token"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, w.do(t, http.MethodPost, "/api/v1/enrollment-tokens", map[string]any{}, http.StatusCreated), &issued)
	if len(issued.Items) != 1 {
		t.Fatalf("issued %d enrollment tokens, want 1", len(issued.Items))
	}
	csr, key := fleetdtest.SigningRequest(t, did)
	status, raw := w.svc.Do(t, http.MethodPost, "/enroll/requests", "", map[string]string{
		"token": issued.Items[0].Token, "did": did, "device_type": smokeDeviceType, "architecture": "aarch64", "csr": csr,
	})
	if status != http.StatusAccepted {
		t.Fatalf("the enrollment request of %s: status %d, want 202: %s", did, status, raw)
	}
	w.do(t, http.MethodPost, "/api/v1/enrollments/"+did+"/approve", nil, http.StatusOK)
	return &pki.KeyPair{Cert: w.outcome(t, key, did), Key: key}
}

// outcome fetches the certificate of the approved device did, with a
// request signed by its key.
func (w *whole) outcome(t *testing.T, key *ecdsa.PrivateKey, did string) *x509.Certificate {
	t.Helper()
	stamp := time.Now().UTC().Format(time.RFC3339)
	digest := sha256.Sum256([]byte("GET /enroll/requests/" + did + "\n" + stamp))
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatalf("sign the request for the outcome: %v", err)
	}
	req, err := http.NewRequest(http.MethodGet, w.svc.URL+"/enroll/requests/"+did, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Fleet-Timestamp", stamp)
	req.Header.Set("X-Fleet-Signature", base64.StdEncoding.EncodeToString(sig))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET the outcome of %s: %v", did, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the outcome of %s is answered %d, want 200: %s", did, resp.StatusCode, raw)
	}
	var answer struct {
		Certificate string `json:"certificate"`
	}
	fleetdtest.Decode(t, raw, &answer)
	certs, err := pki.ParseCertificates([]byte(answer.Certificate))
	if err != nil || len(certs) != 1 {
		t.Fatalf("the outcome of %s holds %d certificates (%v), want 1", did, len(certs), err)
	}
	return certs[0]
}

// release creates the release name of smokeDeviceType with the OS image of
// the digest osImage and the app gateway with the image appImage.
func (w *whole) release(t *testing.T, name, osImage, appImage string) {
	t.Helper()
	_, err := w.svc.Server.Catalog().CreateRelease(context.Background(), catalog.Release{
		Name: name, DeviceType: smokeDeviceType, OSImageDigest: osImage,
		Apps: []catalog.App{{Name: "gateway", Class: catalog.ClassIndependent, Image: &appImage, Activation: catalog.ActivationRestart}},
	})
	if err != nil {
		t.Fatalf("create the release %s: %v", name, err)
	}
}

// fleet creates the fleet name of the devices of smokeDeviceType at the
// release.
func (w *whole) fleet(t *testing.T, name, release string) {
	t.Helper()
	w.do(t, http.MethodPost, "/api/v1/fleets", map[string]any{"name": name, "device_type": smokeDeviceType, "release": release}, http.StatusCreated)
}
