package registry_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/registry"
	"github.com/rhadp/fleetctl/internal/registry/registrytest"
)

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
// holds it.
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
	return w
}

// deviceType creates the device type name, whose OS images are in the
// repository acme/os-<name> of the registry.
func (w *whole) deviceType(t *testing.T, name string) {
	t.Helper()
	w.do(t, http.MethodPost, "/api/v1/device-types", map[string]any{
		"name": name, "os_image_repository": w.up.Host + "/acme/os-" + name, "architecture": "aarch64",
	}, http.StatusCreated)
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

// enroll has a device with the DID did enroll as a device of deviceType
// does: it asks with a signing request of a key of its own, an operator
// approves it, and it fetches its outcome. It returns the device's
// certificate and key.
func (w *whole) enroll(t *testing.T, did, deviceType string) *pki.KeyPair {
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
		"token": issued.Items[0].Token, "did": did, "device_type": deviceType, "architecture": "aarch64", "csr": csr,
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

// release creates the release name of deviceType with the OS image of the
// digest osImage and the app gateway with the image appImage.
func (w *whole) release(t *testing.T, name, deviceType, osImage, appImage string) {
	t.Helper()
	_, err := w.svc.Server.Catalog().CreateRelease(context.Background(), catalog.Release{
		Name: name, DeviceType: deviceType, OSImageDigest: osImage,
		Apps: []catalog.App{{Name: "gateway", Class: catalog.ClassIndependent, Image: &appImage, Activation: catalog.ActivationRestart}},
	})
	if err != nil {
		t.Fatalf("create the release %s: %v", name, err)
	}
}

// fleet creates the fleet name of the devices of deviceType at the release.
func (w *whole) fleet(t *testing.T, name, deviceType, release string) {
	t.Helper()
	w.do(t, http.MethodPost, "/api/v1/fleets", map[string]any{"name": name, "device_type": deviceType, "release": release}, http.StatusCreated)
}

// pull is what a device has after it pulled its app image through the
// front.
type pull struct {
	w *whole
	// device is the device's certificate, and header its pull credential as
	// the header of a request.
	device *pki.KeyPair
	header http.Header
	// own is the image of the device's desired state, and others the one of
	// another device's.
	own, others app
	// asked counts the device's requests under /v2/.
	asked int
}

// get sends the front a GET of path with the device's credential.
func (p *pull) get(t *testing.T, path string) response {
	t.Helper()
	p.asked++
	return p.w.front.request(t, http.MethodGet, path, p.header)
}

// pullThroughTheFront runs a device's pull from the operator's side to the
// device's: a fleet service, a broker, a front and an upstream registry that
// wants a credential; two device types, each with a fleet whose release has
// an app image of its own; a device of each, enrolled as devices enroll. The
// device of the first type then asks for its pull credential with its
// certificate and pulls its app image, manifest first and then the config
// and the layers the manifest names.
func pullThroughTheFront(t *testing.T) *pull {
	t.Helper()
	w := startWhole(t)
	p := &pull{w: w, own: addApp(w.up, "acme/app", "own"), others: addApp(w.up, "acme/app", "others")}
	for name, image := range map[string]app{"demo-a": p.own, "demo-b": p.others} {
		w.deviceType(t, name)
		w.release(t, "r-"+name, name, digest("a"), image.image())
		w.fleet(t, "fleet-"+name, name, "r-"+name)
	}
	p.device = w.enroll(t, deviceA, "demo-a")
	w.enroll(t, deviceB, "demo-b")

	// The front answers once the broker has delivered it the list.
	var issued credential
	waitUntil(t, "the front issues the device a pull credential", func() bool {
		r := w.front.credentialRequest(t, http.MethodPost, "/credential", p.device)
		if r.status != http.StatusOK {
			return false
		}
		if err := json.Unmarshal(r.body, &issued); err != nil {
			t.Fatalf("the credential %s is no JSON: %v", r.body, err)
		}
		return true
	})
	p.header = basic(issued.Username, issued.Password)

	// And serves the device's images once the broker has delivered its shard.
	var manifest response
	waitUntil(t, "the front serves the manifest of the device's app image", func() bool {
		manifest = p.get(t, "/v2/"+p.own.repo+"/manifests/"+p.own.digest)
		return manifest.status == http.StatusOK
	})
	if registrytest.Digest(manifest.body) != p.own.digest {
		t.Fatalf("the manifest the device holds hashes to %s, want %s", registrytest.Digest(manifest.body), p.own.digest)
	}
	var named struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(manifest.body, &named); err != nil {
		t.Fatalf("the manifest is no JSON: %v", err)
	}
	blobs := []string{named.Config.Digest}
	for _, layer := range named.Layers {
		blobs = append(blobs, layer.Digest)
	}
	if len(blobs) != 3 {
		t.Fatalf("the manifest names %d blobs, want the config and two layers", len(blobs))
	}
	for _, blob := range blobs {
		expectBlob(t, "the blob "+blob, p.get(t, "/v2/"+p.own.repo+"/blobs/"+blob), blob)
	}
	return p
}

func TestADevicePullsAnImageOfItsDesiredStateThroughTheFront(t *testing.T) {
	p := pullThroughTheFront(t)
	w := p.w

	// What is another device's is not this one's to pull.
	for what, path := range map[string]string{
		"the manifest of another device's image": "/v2/" + p.others.repo + "/manifests/" + p.others.digest,
		"a layer of another device's image":      "/v2/" + p.others.repo + "/blobs/" + p.others.layer1,
	} {
		if r := p.get(t, path); r.status != http.StatusForbidden || errorCode(t, r) != "DENIED" {
			t.Errorf("%s: status %d, want 403 DENIED", what, r.status)
		}
	}

	// The upstream served the front for the credential of its file, and was
	// never shown the device's.
	held, devices := basicHeader(upstreamCredential), p.header.Get("Authorization")
	served := map[string]bool{}
	for _, req := range w.up.Requests() {
		if req.Authorization == devices || strings.Contains(req.Authorization, strings.TrimPrefix(devices, "Basic ")) {
			t.Errorf("the upstream was shown the device's credential: %s %s", req.Method, req.Path)
		}
		if req.Authorization == held {
			served[req.Path[strings.LastIndex(req.Path, "/")+1:]] = true
		}
	}
	for _, wanted := range []string{p.own.digest, p.own.config, p.own.layer1, p.own.lay2} {
		if !served[wanted] {
			t.Errorf("the upstream was not asked for %s with the credential of the front's file", wanted)
		}
	}
	for _, refused := range []string{p.others.digest, p.others.layer1} {
		if asked := w.up.RequestsFor("/" + refused); len(asked) != 0 {
			t.Errorf("the upstream was asked for %s, which the device was refused", refused)
		}
	}

	// One line of the front's log for each request, with the device's DID.
	if lines := w.front.log.with(t, map[string]any{"event": "request", "did": deviceA}); len(lines) != p.asked {
		t.Errorf("the front's log holds %d lines of requests with the device's DID, want one for each of its %d requests: %s", len(lines), p.asked, w.front.log)
	}
	if all := w.front.requestLines(t); len(all) != p.asked {
		t.Errorf("the front's log holds %d lines of requests, want %d", len(all), p.asked)
	}
}

func TestADeletedDeviceIsRefusedWithACredentialThatHasNotExpired(t *testing.T) {
	p := pullThroughTheFront(t)
	w := p.w
	manifest := "/v2/" + p.own.repo + "/manifests/" + p.own.digest

	w.do(t, http.MethodDelete, "/api/v1/devices/"+deviceA, nil, http.StatusNoContent)
	deleted := time.Now()

	for {
		r := p.get(t, manifest)
		if r.status == http.StatusUnauthorized {
			if line := w.front.lastRequest(t); line["reason"] != "not-enrolled" {
				t.Errorf("the refusal's log line has the reason %v, want not-enrolled", line["reason"])
			}
			break
		}
		if time.Since(deleted) > 10*time.Second {
			t.Fatalf("the manifest request is still answered %d, 10 s after the deletion", r.status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	r := w.front.credentialRequest(t, http.MethodPost, "/credential", p.device)
	if r.status != http.StatusUnauthorized || errorOf(t, r) != "not-enrolled" {
		t.Errorf("POST /credential with the deleted device's certificate: status %d with the error %q, want 401 with not-enrolled", r.status, errorOf(t, r))
	}

	// The device that is still enrolled is served as before.
	other := w.front.as(deviceB)
	if r := w.front.request(t, http.MethodGet, "/v2/"+p.others.repo+"/manifests/"+p.others.digest, other); r.status != http.StatusOK {
		t.Errorf("the manifest of the device that is still enrolled: status %d, want 200", r.status)
	}
}
