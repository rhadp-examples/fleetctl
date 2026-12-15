package enrollment_test

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/enrollment"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/kube"
	"github.com/rhadp/fleetctl/internal/kube/kubetest"
	"github.com/rhadp/fleetctl/internal/pki"
)

// The service account and issuer the cert-manager tests run under.
const (
	fakeNamespace = "fleet-ns"
	fakeSAToken   = "token-of-the-fleet-service"
	fakeIssuer    = "fleetd-ca-issuer"
)

// certificateRequestPath is where the fake API keeps the CertificateRequests
// of the fleet service's namespace.
const certificateRequestPath = "/apis/cert-manager.io/v1/namespaces/" + fakeNamespace + "/certificaterequests"

// How the fake cert-manager answers a CertificateRequest it holds.
const (
	certManagerIssues = "issues"
	certManagerNever  = "never issues"
	certManagerDenies = "denies"
	certManagerFails  = "fails"
	certManagerForbid = "answers 403"
)

// The reasons the fake cert-manager gives when it denies or fails a request.
const (
	deniedMessage = "the approver policy does not allow this common name"
	failedMessage = "the CA issuer cannot read its secret fleetd-ca"
)

// postedRequest is a CertificateRequest as the fleet service posted it.
type postedRequest struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name         string `json:"name"`
		GenerateName string `json:"generateName"`
	} `json:"metadata"`
	Spec struct {
		Request   []byte   `json:"request"`
		Duration  string   `json:"duration"`
		Usages    []string `json:"usages"`
		IssuerRef struct {
			Name  string `json:"name"`
			Kind  string `json:"kind"`
			Group string `json:"group"`
		} `json:"issuerRef"`
	} `json:"spec"`
}

// fakeCertManager is a Kubernetes API over TLS with cert-manager's
// CertificateRequests, which it answers as its mode says, signing with the
// CA in FLEETD_CA_CERT_FILE and FLEETD_CA_KEY_FILE.
type fakeCertManager struct {
	t   *testing.T
	srv *httptest.Server
	dir string

	mu      sync.Mutex
	mode    string
	posted  []postedRequest
	stored  map[string]postedRequest
	deleted []string
	issued  map[string]string
	next    int
	// postDelay holds back the answer to a POST, after the request is
	// created, by as long.
	postDelay time.Duration
}

// newFakeCertManager starts the fake API, which issues until it is switched,
// and writes a service account directory for it.
func newFakeCertManager(t *testing.T) *fakeCertManager {
	t.Helper()
	f := &fakeCertManager{t: t, mode: certManagerIssues, stored: map[string]postedRequest{}, issued: map[string]string{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	f.dir = kubetest.ServiceAccountDir(t, f.srv, fakeNamespace, fakeSAToken)
	return f
}

// signer returns a cert-manager signer aimed at the fake API that reads the
// request every 20 ms.
func (f *fakeCertManager) signer() enrollment.Signer {
	f.t.Helper()
	s, err := enrollment.NewCertManagerSigner(enrollment.CertManagerConfig{
		Kube:         kube.Config{ServiceAccountDir: f.dir, Host: strings.TrimPrefix(f.srv.URL, "https://")},
		Issuer:       fakeIssuer,
		PollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		f.t.Fatalf("new cert-manager signer: %v", err)
	}
	return s
}

// set switches how the fake answers.
func (f *fakeCertManager) set(mode string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mode = mode
}

// delayPostAnswers holds back the answer to each POST by d once the
// request is created.
func (f *fakeCertManager) delayPostAnswers(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.postDelay = d
}

// snapshot returns what the fake was posted, which names it deleted and
// which it still holds.
func (f *fakeCertManager) snapshot() (posted []postedRequest, deleted, stored []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range f.stored {
		stored = append(stored, name)
	}
	return append([]postedRequest(nil), f.posted...), append([]string(nil), f.deleted...), stored
}

// waitUntilAllDeleted waits up to five seconds until every request the fake
// was posted is deleted, and fails the test if one is left.
func (f *fakeCertManager) waitUntilAllDeleted(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		posted, deleted, stored := f.snapshot()
		if len(stored) == 0 && len(deleted) == len(posted) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("CertificateRequests %v are left; %d posted, %v deleted", stored, len(posted), deleted)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// serve is the fake API's handler.
func (f *fakeCertManager) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	if r.Header.Get("Authorization") != "Bearer "+fakeSAToken {
		kubetest.WriteStatus(w, http.StatusUnauthorized, "Unauthorized", "Unauthorized")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mode == certManagerForbid {
		kubetest.WriteStatus(w, http.StatusForbidden, "Forbidden", `certificaterequests.cert-manager.io is forbidden: User "system:serviceaccount:fleet-ns:fleetd" cannot create resource "certificaterequests"`)
		return
	}
	name, _ := strings.CutPrefix(r.URL.Path, certificateRequestPath+"/")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == certificateRequestPath:
		var cr postedRequest
		if err := json.Unmarshal(raw, &cr); err != nil {
			kubetest.WriteStatus(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		f.posted = append(f.posted, cr)
		f.next++
		cr.Metadata.Name = fmt.Sprintf("%s%05d", cr.Metadata.GenerateName, f.next)
		f.stored[cr.Metadata.Name] = cr
		if delay := f.postDelay; delay > 0 {
			f.mu.Unlock()
			time.Sleep(delay)
			f.mu.Lock()
		}
		kubetest.WriteJSON(w, http.StatusCreated, map[string]any{
			"apiVersion": cr.APIVersion, "kind": cr.Kind,
			"metadata": map[string]any{"name": cr.Metadata.Name, "namespace": fakeNamespace},
			"spec":     cr.Spec,
		})
	case r.Method == http.MethodGet && name != r.URL.Path:
		cr, ok := f.stored[name]
		if !ok {
			kubetest.WriteStatus(w, http.StatusNotFound, "NotFound", "certificaterequests.cert-manager.io "+name+" not found")
			return
		}
		kubetest.WriteJSON(w, http.StatusOK, map[string]any{
			"apiVersion": cr.APIVersion, "kind": cr.Kind,
			"metadata": map[string]any{"name": name, "namespace": fakeNamespace},
			"spec":     cr.Spec,
			"status":   f.status(name, cr),
		})
	case r.Method == http.MethodDelete && name != r.URL.Path:
		if _, ok := f.stored[name]; !ok {
			kubetest.WriteStatus(w, http.StatusNotFound, "NotFound", "certificaterequests.cert-manager.io "+name+" not found")
			return
		}
		delete(f.stored, name)
		f.deleted = append(f.deleted, name)
		kubetest.WriteJSON(w, http.StatusOK, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Success"})
	default:
		kubetest.WriteStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
	}
}

// status is the status of the request name as the fake's mode says; when it
// issues, it signs the posted request for the posted duration under the CA.
func (f *fakeCertManager) status(name string, cr postedRequest) map[string]any {
	cond := func(typ, status, reason, message string) map[string]any {
		return map[string]any{"type": typ, "status": status, "reason": reason, "message": message}
	}
	switch f.mode {
	case certManagerNever:
		return map[string]any{"conditions": []any{
			cond("Approved", "True", "cert-manager.io", "Certificate request has been approved by cert-manager.io"),
			cond("Ready", "False", "Pending", "Waiting on certificate issuance from order fleet-ns/"+name),
		}}
	case certManagerDenies:
		return map[string]any{"conditions": []any{
			cond("Denied", "True", "policy.cert-manager.io", deniedMessage),
			cond("Ready", "False", "Denied", "The CertificateRequest was denied by an approval controller"),
		}}
	case certManagerFails:
		return map[string]any{"conditions": []any{
			cond("Approved", "True", "cert-manager.io", "Certificate request has been approved by cert-manager.io"),
			cond("Ready", "False", "Failed", failedMessage),
		}}
	}
	certPEM, ok := f.issued[name]
	if !ok {
		certPEM = f.sign(cr)
		f.issued[name] = certPEM
	}
	return map[string]any{
		"certificate": []byte(certPEM),
		"conditions": []any{
			cond("Approved", "True", "cert-manager.io", "Certificate request has been approved by cert-manager.io"),
			cond("Ready", "True", "Issued", "Certificate fetched from issuer successfully"),
		},
	}
}

// sign signs the signing request of cr under the test CA for its duration,
// for client authentication and digital signatures, as cert-manager's CA
// issuer does.
func (f *fakeCertManager) sign(cr postedRequest) string {
	t := f.t
	ca, err := pki.Load(os.Getenv("FLEETD_CA_CERT_FILE"), os.Getenv("FLEETD_CA_KEY_FILE"))
	if err != nil {
		t.Errorf("fake cert-manager: load CA: %v", err)
		return ""
	}
	block, _ := pem.Decode(cr.Spec.Request)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		t.Errorf("fake cert-manager: spec.request %q is not a PEM signing request", cr.Spec.Request)
		return ""
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Errorf("fake cert-manager: parse signing request: %v", err)
		return ""
	}
	duration, err := time.ParseDuration(cr.Spec.Duration)
	if err != nil {
		t.Errorf("fake cert-manager: duration %q: %v", cr.Spec.Duration, err)
		return ""
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	now := time.Now()
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: csr.Subject.CommonName},
		NotBefore:    now,
		NotAfter:     now.Add(duration),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca.Cert, csr.PublicKey, ca.Key)
	if err != nil {
		t.Errorf("fake cert-manager: sign: %v", err)
		return ""
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// caRoots returns the CA certificates GET /api/v1/ca answers as a pool.
func caRoots(t *testing.T, svc *fleetdtest.Service) *x509.CertPool {
	t.Helper()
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
	return roots
}

func TestCertManagerSignerAsksForTheCertificateWithACertificateRequestAndDeletesIt(t *testing.T) {
	fake := newFakeCertManager(t)
	did := didOf(1)
	svc, keys := pendingWithCA(t, fake.signer(), did)

	answer := mustDecide(t, svc, did, "approve", nil)
	if want := map[string]any{"did": did, "state": "approved"}; !reflect.DeepEqual(answer, want) {
		t.Errorf("answered %v, want %v", answer, want)
	}

	posted, _, _ := fake.snapshot()
	if len(posted) != 1 {
		t.Fatalf("%d CertificateRequests posted to %s, want 1", len(posted), certificateRequestPath)
	}
	cr := posted[0]
	if cr.APIVersion != "cert-manager.io/v1" || cr.Kind != "CertificateRequest" {
		t.Errorf("posted %s/%s, want cert-manager.io/v1 CertificateRequest", cr.APIVersion, cr.Kind)
	}
	if cr.Metadata.GenerateName == "" || cr.Metadata.Name != "" {
		t.Errorf("metadata name %q, generateName %q; want a generated name", cr.Metadata.Name, cr.Metadata.GenerateName)
	}
	block, _ := pem.Decode(cr.Spec.Request)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		t.Fatalf("spec.request %q is not a PEM signing request", cr.Spec.Request)
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatalf("parse posted signing request: %v", err)
	}
	if csr.Subject.CommonName != did || !keys[did].PublicKey.Equal(csr.PublicKey) {
		t.Errorf("posted the signing request of %q, want the device's own for %s", csr.Subject.CommonName, did)
	}
	if cr.Spec.Duration != "8760h" {
		t.Errorf("duration %q, want 8760h", cr.Spec.Duration)
	}
	if want := []string{"client auth", "digital signature"}; !reflect.DeepEqual(cr.Spec.Usages, want) {
		t.Errorf("usages %q, want %q", cr.Spec.Usages, want)
	}
	if ref := cr.Spec.IssuerRef; ref.Name != fakeIssuer || ref.Kind != "Issuer" || ref.Group != "cert-manager.io" {
		t.Errorf("issuerRef %+v, want the Issuer %s of cert-manager.io", ref, fakeIssuer)
	}

	outcome := signedOutcome(t, svc, keys[did], did)
	certPEM, _ := outcome["certificate"].(string)
	fake.mu.Lock()
	var issued []string
	for _, c := range fake.issued {
		issued = append(issued, c)
	}
	fake.mu.Unlock()
	if len(issued) != 1 || certPEM != issued[0] {
		t.Errorf("the device's certificate is not the one cert-manager issued:\n%s\nwant\n%v", certPEM, issued)
	}
	cert := verifyCertificate(t, certPEM, keys[did], did, caRoots(t, svc))
	if d := cert.NotAfter.Sub(cert.NotBefore) - 365*24*time.Hour; d < -time.Minute || d > time.Minute {
		t.Errorf("valid from %s to %s, want 365 days", cert.NotBefore, cert.NotAfter)
	}
	if len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		t.Errorf("extended key usage %v, want client authentication", cert.ExtKeyUsage)
	}

	fake.waitUntilAllDeleted(t)
}

func TestCertManagerRefusalLeavesTheRequestPendingAndDeletesTheCertificateRequest(t *testing.T) {
	fake := newFakeCertManager(t)
	svc, _ := pendingWithCA(t, fake.signer())

	cases := []struct {
		mode, reason string
	}{
		{certManagerNever, ""},
		{certManagerDenies, deniedMessage},
		{certManagerFails, failedMessage},
	}
	for i, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			did := didOf(10 + i)
			mustEnroll(t, svc, enrollBody(t, createToken(t, svc, "").Token, did, newDeviceKey(t)))
			fake.set(tc.mode)
			devices := deviceCount(t, svc)

			status, raw := decide(t, svc, did, "approve", nil)
			e := assertRefused(t, status, raw, http.StatusServiceUnavailable, "unavailable")
			if tc.reason != "" && !strings.Contains(e.Error.Message, tc.reason) {
				t.Errorf("message %q does not carry cert-manager's reason %q", e.Error.Message, tc.reason)
			}
			if got := requestState(t, svc, did); got != "pending" {
				t.Errorf("request is %s, want Pending", got)
			}
			if n := deviceCount(t, svc); n != devices {
				t.Errorf("%d devices after the refusal, want the %d there were", n, devices)
			}
			fake.waitUntilAllDeleted(t)

			fake.set(certManagerIssues)
			mustDecide(t, svc, did, "approve", nil)
			if got := requestState(t, svc, did); got != "approved" {
				t.Errorf("request is %s once cert-manager issues, want Approved", got)
			}
			fake.waitUntilAllDeleted(t)
		})
	}
}

func TestCertManagerSignerThatCannotReachTheAPILeavesTheRequestPending(t *testing.T) {
	cases := []struct {
		name    string
		breakIt func(f *fakeCertManager)
	}{
		{"API closed", func(f *fakeCertManager) { f.srv.Close() }},
		{"API answers 403", func(f *fakeCertManager) { f.set(certManagerForbid) }},
		{"token file missing", func(f *fakeCertManager) {
			if err := os.Remove(filepath.Join(f.dir, "token")); err != nil {
				f.t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeCertManager(t)
			working, did := didOf(1), didOf(2)
			svc, _ := pendingWithCA(t, fake.signer(), working, did)
			mustDecide(t, svc, working, "approve", nil)
			devices := deviceCount(t, svc)
			tc.breakIt(fake)

			status, raw := decide(t, svc, did, "approve", nil)
			assertRefused(t, status, raw, http.StatusServiceUnavailable, "unavailable")
			if got := requestState(t, svc, did); got != "pending" {
				t.Errorf("request is %s, want Pending", got)
			}
			if n := deviceCount(t, svc); n != devices {
				t.Errorf("%d devices after the refusal, want the %d there were", n, devices)
			}
		})
	}
}

func TestCertManagerSignerDeletesTheCertificateRequestWhenTheCallerGivesUpDuringItsCreation(t *testing.T) {
	fake := newFakeCertManager(t)
	fake.set(certManagerNever)
	fake.delayPostAnswers(300 * time.Millisecond)
	did := didOf(3)
	csr, err := x509.ParseCertificateRequest(csrDER(t, newDeviceKey(t), did))
	if err != nil {
		t.Fatalf("parse signing request: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	cert, err := fake.signer().Sign(ctx, csr, did)
	if cert != nil || !errors.Is(err, enrollment.ErrSignerUnavailable) {
		t.Fatalf("Sign = %d bytes, %v; want no certificate and the signer unavailable", len(cert), err)
	}
	if posted, _, _ := fake.snapshot(); len(posted) != 1 {
		t.Fatalf("%d CertificateRequests posted, want 1", len(posted))
	}
	fake.waitUntilAllDeleted(t)
}
