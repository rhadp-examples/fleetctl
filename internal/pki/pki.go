// Package pki makes the certificate authority of a local fleet service, the
// server certificates its TLS proxy and its broker present, and the client
// certificates the broker admits, and reads the certificate files of the
// two ends of a TLS session.
package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"time"
)

// CAValidity is how long a certificate authority made by NewCA is valid.
const CAValidity = 10 * 365 * 24 * time.Hour

// ServerCertValidity is how long a server certificate made by NewServerCert
// is valid: 825 days, the most macOS and iOS accept for a TLS server.
const ServerCertValidity = 825 * 24 * time.Hour

// ClientCertValidity is how long a client certificate made by NewClientCert
// is valid: 365 days, as long as the device certificates the fleet service
// signs.
const ClientCertValidity = 365 * 24 * time.Hour

// backdate moves NotBefore into the past, so a clock that runs a little
// behind still accepts a certificate made a moment ago.
const backdate = time.Hour

// KeyPair is a certificate and its private key.
type KeyPair struct {
	Cert *x509.Certificate
	Key  *ecdsa.PrivateKey
}

// NewCA makes a self-signed certificate authority with an ECDSA P-256 key,
// valid from now for CAValidity, that may sign certificates.
func NewCA(now time.Time) (*KeyPair, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating CA key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "fleetd local CA", Organization: []string{"fleetd"}},
		NotBefore:             now.Add(-backdate),
		NotAfter:              now.Add(CAValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	return sign(tmpl, nil, key)
}

// NewServerCert issues a TLS server certificate under ca for dnsNames and
// ips, with an ECDSA P-256 key of its own, valid from now for
// ServerCertValidity but never beyond the CA.
func NewServerCert(ca *KeyPair, now time.Time, dnsNames []string, ips []net.IP) (*KeyPair, error) {
	if ca == nil || ca.Cert == nil || ca.Key == nil {
		return nil, errors.New("issuing server certificate: no CA")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating server key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	notAfter := now.Add(ServerCertValidity)
	if notAfter.After(ca.Cert.NotAfter) {
		notAfter = ca.Cert.NotAfter
	}
	cn := "fleetd"
	if len(dnsNames) > 0 {
		cn = dnsNames[0]
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"fleetd"}},
		NotBefore:             now.Add(-backdate),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	return sign(tmpl, ca, key)
}

// NewClientCert issues a TLS client certificate under ca for commonName,
// with an ECDSA P-256 key of its own, valid from now for ClientCertValidity
// but never beyond the CA.
func NewClientCert(ca *KeyPair, now time.Time, commonName string) (*KeyPair, error) {
	if ca == nil || ca.Cert == nil || ca.Key == nil {
		return nil, errors.New("issuing client certificate: no CA")
	}
	if commonName == "" {
		return nil, errors.New("issuing client certificate: no common name")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating client key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	notAfter := now.Add(ClientCertValidity)
	if notAfter.After(ca.Cert.NotAfter) {
		notAfter = ca.Cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName, Organization: []string{"fleetd"}},
		NotBefore:             now.Add(-backdate),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	return sign(tmpl, ca, key)
}

// MachineAddresses returns the names and addresses a server certificate of
// this machine is issued for: localhost, 127.0.0.1, ::1 and the address of
// every network interface.
func MachineAddresses() ([]string, []net.IP) {
	ips := []net.IP{net.IPv4(127, 0, 0, 1).To4(), net.IPv6loopback}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := n.IP
			if v4 := ip.To4(); v4 != nil {
				ip = v4
			}
			if !containsIP(ips, ip) {
				ips = append(ips, ip)
			}
		}
	}
	return []string{"localhost"}, ips
}

// CertPEM is the certificate, PEM-encoded.
func (kp *KeyPair) CertPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: kp.Cert.Raw})
}

// KeyPEM is the private key, PEM-encoded in PKCS #8.
func (kp *KeyPair) KeyPEM() ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(kp.Key)
	if err != nil {
		return nil, fmt.Errorf("encoding private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// Write writes the certificate to certFile with mode 0644 and the private
// key to keyFile with mode 0600, replacing both.
func (kp *KeyPair) Write(certFile, keyFile string) error {
	keyPEM, err := kp.KeyPEM()
	if err != nil {
		return err
	}
	if err := writeFile(keyFile, keyPEM, 0o600); err != nil {
		return err
	}
	return writeFile(certFile, kp.CertPEM(), 0o644)
}

// Load reads the certificate in certFile and the private key in keyFile, as
// Write wrote them, and checks that they belong together.
func Load(certFile, keyFile string) (*KeyPair, error) {
	cert, err := readCert(certFile)
	if err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("reading private key: %w", err)
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("%s holds no PEM private key", keyFile)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing private key in %s: %w", keyFile, err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s holds no ECDSA private key", keyFile)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, fmt.Errorf("the private key in %s does not belong to the certificate in %s", keyFile, certFile)
	}
	return &KeyPair{Cert: cert, Key: key}, nil
}

func readCert(certFile string) (*x509.Certificate, error) {
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("reading certificate: %w", err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%s holds no PEM certificate", certFile)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing certificate in %s: %w", certFile, err)
	}
	return cert, nil
}

// sign makes the certificate tmpl describes for key, signed by issuer, or
// self-signed when issuer is nil.
func sign(tmpl *x509.Certificate, issuer *KeyPair, key *ecdsa.PrivateKey) (*KeyPair, error) {
	parent, signer := tmpl, key
	if issuer != nil {
		parent, signer = issuer.Cert, issuer.Key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, signer)
	if err != nil {
		return nil, fmt.Errorf("creating certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parsing certificate: %w", err)
	}
	return &KeyPair{Cert: cert, Key: key}, nil
}

func newSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generating serial number: %w", err)
	}
	return serial, nil
}

// writeFile writes data to path with mode perm. The mode is set before the
// data is written, also when path exists with another mode.
func writeFile(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return fmt.Errorf("setting the mode of %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

func containsIP(ips []net.IP, ip net.IP) bool {
	for _, i := range ips {
		if i.Equal(ip) {
			return true
		}
	}
	return false
}

// FileError says which of its two files LoadTLSCertificate cannot use.
type FileError struct {
	// Key says that the file is the private key's, not the certificate's.
	Key bool
	// Path is the file.
	Path string
	Err  error
}

func (e *FileError) Error() string { return e.Err.Error() }

func (e *FileError) Unwrap() error { return e.Err }

// LoadTLSCertificate reads the certificate in certFile and the private key
// in keyFile, both PEM, as a TLS server or client shows them. A file that
// cannot be used is a *FileError.
func LoadTLSCertificate(certFile, keyFile string) (tls.Certificate, error) {
	fail := func(key bool, path string, err error) (tls.Certificate, error) {
		return tls.Certificate{}, &FileError{Key: key, Path: path, Err: err}
	}
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return fail(false, certFile, fmt.Errorf("reading the certificate: %w", err))
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return fail(false, certFile, fmt.Errorf("%s holds no PEM certificate", certFile))
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return fail(false, certFile, fmt.Errorf("parsing the certificate in %s: %w", certFile, err))
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return fail(true, keyFile, fmt.Errorf("reading the private key: %w", err))
	}
	if block, _ := pem.Decode(keyPEM); block == nil {
		return fail(true, keyFile, fmt.Errorf("%s holds no PEM private key", keyFile))
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fail(true, keyFile, fmt.Errorf("using the private key in %s with the certificate in %s: %w", keyFile, certFile, err))
	}
	return cert, nil
}

// ReadCAs reads the CA certificates in caFile, PEM, which must hold one at
// least.
func ReadCAs(caFile string) (*x509.CertPool, error) {
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("reading the CA certificates: %w", err)
	}
	pool := x509.NewCertPool()
	found := false
	for {
		var block *pem.Block
		block, caPEM = pem.Decode(caPEM)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parsing a CA certificate in %s: %w", caFile, err)
		}
		pool.AddCert(cert)
		found = true
	}
	if !found {
		return nil, fmt.Errorf("%s holds no PEM certificate", caFile)
	}
	return pool, nil
}

// ErrNoCertificate is the error of ParseCertificates and ReadCertificates
// for a text that holds no PEM certificate.
var ErrNoCertificate = errors.New("no PEM certificate")

// ErrBadCertificate is what errors.Is finds in the error of
// ParseCertificates and ReadCertificates for a PEM certificate that cannot
// be parsed.
var ErrBadCertificate = errors.New("a certificate that cannot be parsed")

// ParseCertificates returns every certificate of the PEM text data, in its
// order; PEM blocks that are no certificate are passed over. A text without
// a certificate is ErrNoCertificate, and one that cannot be parsed an error
// of ErrBadCertificate.
func ParseCertificates(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBadCertificate, err)
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, ErrNoCertificate
	}
	return certs, nil
}

// ReadCertificates returns every certificate of the PEM file, in its order,
// as ParseCertificates does. A file that cannot be read is the error of
// reading it, which errors.Is tells from the two of ParseCertificates.
func ReadCertificates(file string) ([]*x509.Certificate, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return ParseCertificates(data)
}

// EncodeCertificates is certs as PEM, one block after the other in their
// order.
func EncodeCertificates(certs []*x509.Certificate) []byte {
	var bundle []byte
	for _, cert := range certs {
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	return bundle
}

// Fingerprint is the SHA-256 of the certificate cert, in lower-case hex: the
// name the fleet service knows a CA by.
func Fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}
