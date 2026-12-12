package pki

import (
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestCA(t *testing.T, now time.Time) *KeyPair {
	t.Helper()
	ca, err := NewCA(now)
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	return ca
}

func newTestServerCert(t *testing.T, ca *KeyPair, now time.Time) *KeyPair {
	t.Helper()
	cert, err := NewServerCert(ca, now, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")})
	if err != nil {
		t.Fatalf("NewServerCert: %v", err)
	}
	return cert
}

func verifyFor(cert *x509.Certificate, roots *x509.CertPool, name string, now time.Time) error {
	_, err := cert.Verify(x509.VerifyOptions{
		DNSName:     name,
		Roots:       roots,
		CurrentTime: now,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err
}

func TestServerCertVerifiesUnderItsCAForLocalNames(t *testing.T) {
	now := time.Now()
	ca := newTestCA(t, now)
	cert := newTestServerCert(t, ca, now)

	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	for _, name := range []string{"localhost", "127.0.0.1", "::1"} {
		if err := verifyFor(cert.Cert, roots, name, now); err != nil {
			t.Errorf("server certificate does not verify for %s under its CA: %v", name, err)
		}
	}
	if err := verifyFor(cert.Cert, roots, "example.com", now); err == nil {
		t.Errorf("server certificate verifies for example.com, a name it was not issued for")
	}
}

func TestCAIsACertificateAuthorityValidForTenYears(t *testing.T) {
	now := time.Now()
	ca := newTestCA(t, now)

	if !ca.Cert.IsCA || !ca.Cert.BasicConstraintsValid {
		t.Errorf("CA certificate is not marked as a CA: IsCA=%v BasicConstraintsValid=%v", ca.Cert.IsCA, ca.Cert.BasicConstraintsValid)
	}
	if ca.Cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Errorf("CA certificate may not sign certificates: key usage %v", ca.Cert.KeyUsage)
	}
	if min := now.Add(3649 * 24 * time.Hour); ca.Cert.NotAfter.Before(min) {
		t.Errorf("CA NotAfter = %s, want at least %s", ca.Cert.NotAfter, min)
	}
	if ca.Cert.NotBefore.After(now) {
		t.Errorf("CA NotBefore = %s is after now %s", ca.Cert.NotBefore, now)
	}
	if ca.Cert.PublicKeyAlgorithm != x509.ECDSA {
		t.Errorf("CA key algorithm = %v, want ECDSA", ca.Cert.PublicKeyAlgorithm)
	}
}

func TestServerCertFromAnotherCADoesNotVerify(t *testing.T) {
	now := time.Now()
	ca := newTestCA(t, now)
	other := newTestCA(t, now)
	foreign := newTestServerCert(t, other, now)

	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	if err := verifyFor(foreign.Cert, roots, "localhost", now); err == nil {
		t.Fatalf("a server certificate of a second CA verifies against the first CA")
	}
}

func TestMachineAddressesHoldLoopbackAndInterfaceAddresses(t *testing.T) {
	names, ips := MachineAddresses()

	if !containsString(names, "localhost") {
		t.Errorf("names %v lack localhost", names)
	}
	want := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("InterfaceAddrs: %v", err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			want = append(want, n.IP)
		}
	}
	for _, w := range want {
		if !containsIP(ips, w) {
			t.Errorf("addresses %v lack %s", ips, w)
		}
	}
}

func TestWriteAndLoadKeepTheKeyPrivate(t *testing.T) {
	now := time.Now()
	ca := newTestCA(t, now)
	dir := t.TempDir()
	certFile := filepath.Join(dir, "ca.crt")
	keyFile := filepath.Join(dir, "ca.key")

	if err := ca.Write(certFile, keyFile); err != nil {
		t.Fatalf("Write: %v", err)
	}
	info, err := os.Stat(keyFile)
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("key file mode = %o, want 600", mode)
	}

	loaded, err := Load(certFile, keyFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !loaded.Cert.Equal(ca.Cert) {
		t.Errorf("loaded certificate differs from the written one")
	}
	if !loaded.Key.Equal(ca.Key) {
		t.Errorf("loaded key differs from the written one")
	}

	// A certificate issued with the loaded CA verifies under the original.
	cert := newTestServerCert(t, loaded, now)
	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	if err := verifyFor(cert.Cert, roots, "localhost", now); err != nil {
		t.Errorf("certificate issued by the loaded CA does not verify: %v", err)
	}
}

func TestLoadRefusesFilesWithoutPEM(t *testing.T) {
	dir := t.TempDir()
	certFile := filepath.Join(dir, "ca.crt")
	keyFile := filepath.Join(dir, "ca.key")
	if err := os.WriteFile(certFile, []byte("not a certificate"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(certFile, keyFile); err == nil {
		t.Fatalf("Load accepted files without PEM blocks")
	}
}

func containsString(values []string, v string) bool {
	for _, s := range values {
		if s == v {
			return true
		}
	}
	return false
}

func TestClientCertVerifiesUnderItsCAForClientAuthenticationOnly(t *testing.T) {
	now := time.Now()
	ca := newTestCA(t, now)

	cert, err := NewClientCert(ca, now, "fleet-service")
	if err != nil {
		t.Fatalf("NewClientCert: %v", err)
	}

	if cn := cert.Cert.Subject.CommonName; cn != "fleet-service" {
		t.Errorf("common name = %q, want fleet-service", cn)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	verify := func(c *x509.Certificate, pool *x509.CertPool, usage x509.ExtKeyUsage, at time.Time) error {
		_, err := c.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{usage}})
		return err
	}
	if err := verify(cert.Cert, roots, x509.ExtKeyUsageClientAuth, now); err != nil {
		t.Errorf("client certificate does not verify under its CA as a client: %v", err)
	}
	if err := verify(cert.Cert, roots, x509.ExtKeyUsageServerAuth, now); err == nil {
		t.Errorf("client certificate verifies as a server")
	}
	if err := verify(cert.Cert, roots, x509.ExtKeyUsageClientAuth, now.Add(ClientCertValidity+time.Hour)); err == nil {
		t.Errorf("client certificate verifies after %s", ClientCertValidity)
	}
	if err := verify(cert.Cert, roots, x509.ExtKeyUsageClientAuth, now.Add(ClientCertValidity-time.Hour)); err != nil {
		t.Errorf("client certificate does not verify an hour before %s are over: %v", ClientCertValidity, err)
	}
	if !cert.Key.PublicKey.Equal(cert.Cert.PublicKey) {
		t.Errorf("the key does not belong to the certificate")
	}

	others := x509.NewCertPool()
	others.AddCert(newTestCA(t, now).Cert)
	if err := verify(cert.Cert, others, x509.ExtKeyUsageClientAuth, now); err == nil {
		t.Errorf("client certificate verifies under another CA")
	}
	if _, err := NewClientCert(ca, now, ""); err == nil {
		t.Errorf("NewClientCert issued a certificate without a common name")
	}
}
