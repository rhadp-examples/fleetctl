package enrollment

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"time"

	"github.com/rhadp/fleetctl/internal/pki"
)

// The settings of the signer.
const (
	// SignerEnv names the signer that issues device certificates; unset is
	// SignerLocal.
	SignerEnv = "FLEETD_SIGNER"
	// CAKeyFileEnv names the file with the CA's private key, a PKCS#8 PEM
	// "PRIVATE KEY", that the local signer signs with.
	CAKeyFileEnv = "FLEETD_CA_KEY_FILE"
	// CACertFileEnv names the file with the CA certificates the fleet
	// service runs under: the first is the one the local signer signs
	// under, and every one is answered to an approved device.
	CACertFileEnv = "FLEETD_CA_CERT_FILE"
	// SignerIssuerEnv names the cert-manager Issuer, in the fleet service's
	// own namespace, that the cert-manager signer asks for certificates.
	SignerIssuerEnv = "FLEETD_SIGNER_ISSUER"
)

// Settings are the settings of enrollment that the caller who starts the
// fleet service may give in place of the environment, as two fleet services
// of one process need them. An empty field is what its environment variable
// holds when the setting is read, which is at each use.
type Settings struct {
	// CACertFile is the file with the CA certificates; else CACertFileEnv.
	CACertFile string
	// CAKeyFile is the file with the CA's private key; else CAKeyFileEnv.
	CAKeyFile string
	// BrokerPublicURL is the address devices reach the MQTT broker at; else
	// BrokerPublicURLEnv.
	BrokerPublicURL string
}

// CACert returns the file with the CA certificates, "" when none is set.
func (s Settings) CACert() string {
	if s.CACertFile != "" {
		return s.CACertFile
	}
	return os.Getenv(CACertFileEnv)
}

// caKey returns the file with the CA's private key, "" when none is set.
func (s Settings) caKey() string {
	if s.CAKeyFile != "" {
		return s.CAKeyFile
	}
	return os.Getenv(CAKeyFileEnv)
}

// brokerURL returns the address devices reach the broker at, "" when none
// is set.
func (s Settings) brokerURL() string {
	if s.BrokerPublicURL != "" {
		return s.BrokerPublicURL
	}
	return os.Getenv(BrokerPublicURLEnv)
}

// The signers there are.
const (
	// SignerLocal is the signer by which the fleet service signs with the
	// CA key it is given.
	SignerLocal = "local"
	// SignerCertManager is the signer that asks cert-manager for each
	// certificate, so that the CA key never enters the fleet service.
	SignerCertManager = "cert-manager"
)

// DefaultSignTimeout is how long an approval waits for the signer.
const DefaultSignTimeout = 30 * time.Second

// DeviceCertValidity is how long a device certificate is valid.
const DeviceCertValidity = 365 * 24 * time.Hour

// deviceCertBackdate moves a device certificate's NotBefore into the past, so
// that a device whose clock runs a little behind accepts it at once.
const deviceCertBackdate = 30 * time.Second

// ErrSignerUnavailable is what errors.Is finds in the error of a signer that
// cannot issue now: its key or certificate is not configured or cannot be
// read, or it did not answer in time. An approval it refuses can be tried
// again later.
var ErrSignerUnavailable = errors.New("the signer cannot issue a certificate")

// SignerRefusedError is the error of a signer that was asked and refused to
// issue, with the reason it gave. errors.Is finds ErrSignerUnavailable in it,
// and the reason is fit to show to the operator who approved.
type SignerRefusedError struct {
	// Reason is why the signer refused, in its own words.
	Reason string
}

func (e *SignerRefusedError) Error() string {
	return ErrSignerUnavailable.Error() + ": " + e.Reason
}

// Unwrap makes the error one of ErrSignerUnavailable.
func (e *SignerRefusedError) Unwrap() error { return ErrSignerUnavailable }

// Signer issues device certificates under the fleet service's CA.
type Signer interface {
	// Sign returns, as PEM, a client certificate for the key of csr, which
	// the caller has checked, with did as its common name, valid for
	// DeviceCertValidity from now. Its error is of ErrSignerUnavailable when
	// the signer cannot issue now.
	Sign(ctx context.Context, csr *x509.CertificateRequest, did string) ([]byte, error)
}

// NewSigner returns the signer name names: SignerLocal, or the empty name
// for it, or SignerCertManager, which asks the Issuer SignerIssuerEnv names
// from inside a pod. settings name the CA the local signer signs with, and
// now is the clock it issues certificates at, nil for time.Now. Any other
// name is an error naming SignerEnv, and SignerCertManager without an issuer
// one naming SignerIssuerEnv.
func NewSigner(name string, settings Settings, now func() time.Time) (Signer, error) {
	switch name {
	case "", SignerLocal:
		return newLocalSigner(settings, now), nil
	case SignerCertManager:
		return NewCertManagerSigner(CertManagerConfig{Issuer: os.Getenv(SignerIssuerEnv)})
	}
	return nil, fmt.Errorf("%s=%q names no signer; the signers are %q and %q", SignerEnv, name, SignerLocal, SignerCertManager)
}

// NewLocalSigner returns the signer that signs with the CA key in the file
// FLEETD_CA_KEY_FILE names, under the first certificate of the file
// FLEETD_CA_CERT_FILE names, reading both at each issue so that changed
// files are used without a restart. now is the clock certificates are
// issued at, nil for time.Now.
func NewLocalSigner(now func() time.Time) Signer {
	return newLocalSigner(Settings{}, now)
}

// newLocalSigner is NewLocalSigner with the CA files settings name, where
// they name any.
func newLocalSigner(settings Settings, now func() time.Time) Signer {
	if now == nil {
		now = time.Now
	}
	return &localSigner{settings: settings, now: now}
}

// localSigner signs with the CA key on disk.
type localSigner struct {
	settings Settings
	now      func() time.Time
}

// Sign issues the certificate for csr's key: the DID as common name, a
// random 128-bit serial, valid for DeviceCertValidity, for digital
// signatures and client authentication alone. A CA key or certificate that
// is not configured or cannot be read is an error of ErrSignerUnavailable
// naming its setting.
func (s *localSigner) Sign(ctx context.Context, csr *x509.CertificateRequest, did string) ([]byte, error) {
	keyFile, certFile := s.settings.caKey(), s.settings.CACert()
	switch {
	case keyFile == "":
		return nil, fmt.Errorf("%w: %s is not set", ErrSignerUnavailable, CAKeyFileEnv)
	case certFile == "":
		return nil, fmt.Errorf("%w: %s is not set", ErrSignerUnavailable, CACertFileEnv)
	}
	ca, err := pki.Load(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("%w: the CA of %s and %s cannot be read: %v", ErrSignerUnavailable, CACertFileEnv, CAKeyFileEnv, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSignerUnavailable, err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("making a serial number: %w", err)
	}
	now := s.now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: did},
		NotBefore:    now.Add(-deviceCertBackdate),
		NotAfter:     now.Add(DeviceCertValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, csr.PublicKey, ca.Key)
	if err != nil {
		return nil, fmt.Errorf("signing the certificate of %s: %w", did, err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}
