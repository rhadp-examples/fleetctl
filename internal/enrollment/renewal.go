package enrollment

import (
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/txsvc/fleetctl/internal/fleets"
	"github.com/txsvc/fleetctl/internal/pki"
)

// ErrNoCAFile is what errors.Is finds in the error of TrustedCAs when no
// setting names the file of the CA certificates.
var ErrNoCAFile = errors.New("no file of CA certificates is set")

// TrustedCAs returns every CA certificate the fleet service trusts: the
// certificates of the file FLEETD_CA_CERT_FILE names, or of the file the
// fleet service was started with, in the file's order, read at each call so
// that a changed file is used without a restart, and after them, while an
// overlap runs, the old CA the fleet service keeps for it (Overlap), unless
// the file holds it. They are what an approved device and a device that
// renews its certificate are answered, what GET /api/v1/ca shows, what the
// broker's own certificate is verified under, and, with the CA of
// AdmittedCAs, what the broker is told to admit certificates under.
//
// Its error names the setting: one of ErrNoCAFile when no file is set, the
// error of reading the file when it cannot be read, and one of
// pki.ErrNoCertificate or pki.ErrBadCertificate for a file that holds no
// certificate or one that cannot be parsed. An overlap that cannot be read
// is an error too: the old CA must not go missing for it.
func (s *Store) TrustedCAs() ([]*x509.Certificate, error) {
	certs, _, err := s.TrustedCAsAndOverlap(context.Background())
	return certs, err
}

// TrustedCAsAndOverlap returns what TrustedCAs and Overlap return, as they
// are at one moment: an overlap that ends meanwhile is in both or in
// neither.
func (s *Store) TrustedCAsAndOverlap(ctx context.Context) ([]*x509.Certificate, *Overlap, error) {
	certs, recorded, err := s.fileAndRecordedCAs(ctx)
	if err != nil || recorded == nil || recorded.old == nil {
		return certs, nil, err
	}
	if !slices.ContainsFunc(certs, recorded.old.Equal) {
		certs = append(certs, recorded.old)
	}
	return certs, &Overlap{StartedAt: recorded.started, EndsAt: recorded.ends, OldCA: recorded.old, NewCA: recorded.current}, nil
}

// AdmittedCAs returns the CA certificates the broker is told to admit
// certificates under: every CA the fleet service trusts (TrustedCAs), and
// with them the CA recorded as current when the file holds another already
// that the fleet service has not seen yet (WatchCA). Until it has, no overlap
// is recorded, and the devices are all under that CA: a list published in
// that time must not make the broker close their connections, which it does
// for a CA that left the list. Its errors are those of TrustedCAs.
func (s *Store) AdmittedCAs() ([]*x509.Certificate, error) {
	certs, recorded, err := s.fileAndRecordedCAs(context.Background())
	if err != nil || recorded == nil {
		return certs, err
	}
	for _, ca := range []*x509.Certificate{recorded.old, recorded.current} {
		if ca != nil && !slices.ContainsFunc(certs, ca.Equal) {
			certs = append(certs, ca)
		}
	}
	return certs, nil
}

// fileAndRecordedCAs reads the certificates of the file of CA certificates,
// in the file's order, and what is recorded of the CA, nil when nothing is,
// in one read. Its errors are those TrustedCAs names.
func (s *Store) fileAndRecordedCAs(ctx context.Context) ([]*x509.Certificate, *recordedCA, error) {
	path := s.settings.CACert()
	if path == "" {
		return nil, nil, fmt.Errorf("%w: %s is not set", ErrNoCAFile, CACertFileEnv)
	}
	certs, err := pki.ReadCertificates(path)
	if err != nil {
		return nil, nil, fmt.Errorf("the file %s names: %w", CACertFileEnv, err)
	}
	recorded, err := readRecordedCA(ctx, s.db.SqlDB)
	if err != nil {
		return nil, nil, err
	}
	return certs, recorded, nil
}

// Renewal is what a device that renewed its certificate is answered: the new
// certificate and every CA certificate the fleet service trusts, each as
// PEM.
type Renewal struct {
	Certificate    string
	CACertificates string
}

// Renew issues the device did a new certificate for the key of csr, which
// the caller has read with ReadRenewalCSR and whose common name it has
// compared with the DID the request came from: it has the signer issue the
// certificate as an approval does, waiting at most limit for it, records
// with the device when the new certificate expires and the CA it is under,
// and returns the certificate with every CA certificate the fleet service
// trusts. No operator has a part in it. The certificate stored with the
// device's enrollment request stays the one of its enrollment.
//
// A DID no device has is fleets.ErrUnknownDevice, and the signer is not
// asked. A signer that cannot issue, refuses or does not answer within
// limit, and CA certificates that cannot be read, are an error of
// ErrSignerUnavailable. Each leaves what is recorded for the device as it
// was.
func (s *Store) Renew(ctx context.Context, did string, csr *x509.CertificateRequest, limit time.Duration) (Renewal, error) {
	if _, err := s.fleets.DeviceCertificate(ctx, did); err != nil {
		return Renewal{}, err
	}
	cert, err := s.sign(ctx, csr, did, limit, "renewal")
	if err != nil {
		return Renewal{}, err
	}
	// The CA certificates are read once the certificate is there: it is
	// under the CA the signer had when it signed.
	trusted, err := s.TrustedCAs()
	if err != nil {
		return Renewal{}, fmt.Errorf("%w: the CA certificates cannot be read: %v", ErrSignerUnavailable, err)
	}
	issued, err := certificateRecord(cert, trusted)
	if err != nil {
		return Renewal{}, fmt.Errorf("%w: the signer answered %v", ErrSignerUnavailable, err)
	}
	if err := s.fleets.SetCertificate(ctx, did, issued); err != nil {
		return Renewal{}, err
	}
	return Renewal{Certificate: string(cert), CACertificates: string(pki.EncodeCertificates(trusted))}, nil
}

// issued is what the fleet service records of the device certificate cert,
// PEM, that the signer just issued: when it expires, and the CA it is under
// among those the fleet service trusts now, "" when they cannot be read or
// it is under none of them. A certificate that cannot be read is an error
// of ErrSignerUnavailable.
func (s *Store) issued(cert []byte) (fleets.Certificate, error) {
	// An approval does not fail for the CA certificates: the device's
	// certificate is issued, and the device is answered them when it asks.
	trusted, _ := s.TrustedCAs()
	record, err := certificateRecord(cert, trusted)
	if err != nil {
		return fleets.Certificate{}, fmt.Errorf("%w: the signer answered %v", ErrSignerUnavailable, err)
	}
	return record, nil
}

// certificateRecord reads the first certificate of the PEM text cert and
// returns when it expires and the fingerprint of the first of trusted whose
// key signed it, "" when none did. A text whose certificate cannot be read
// is an error that says so.
func certificateRecord(cert []byte, trusted []*x509.Certificate) (fleets.Certificate, error) {
	certs, err := pki.ParseCertificates(cert)
	if err != nil {
		return fleets.Certificate{}, fmt.Errorf("a certificate that cannot be read: %w", err)
	}
	leaf := certs[0]
	record := fleets.Certificate{NotAfter: leaf.NotAfter.UTC()}
	for _, ca := range trusted {
		if leaf.CheckSignatureFrom(ca) == nil {
			record.CA = pki.Fingerprint(ca)
			break
		}
	}
	return record, nil
}

// recordEnrollmentCertificates records, for each device no certificate is
// recorded for, what the certificate of its approved enrollment request
// says: every device of a database that was made before certificates were
// recorded is one. A device without such a request stays without, and so
// does every device while the CA certificates cannot be read, which is
// logged: the next start records them.
func (s *Store) recordEnrollmentCertificates(ctx context.Context) error {
	dids, err := s.fleets.DIDsWithoutCertificate(ctx)
	if err != nil {
		return err
	}
	if len(dids) == 0 {
		return nil
	}
	var trusted []*x509.Certificate
	read := false
	for _, did := range dids {
		var stored sql.NullString
		err := s.db.SqlDB.QueryRowContext(ctx,
			`SELECT certificate FROM enrollment_requests WHERE did = ? AND state = ?`, did, StateApproved).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !stored.Valid) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading the enrollment certificate of %s: %w", did, err)
		}
		if !read {
			if trusted, err = s.TrustedCAs(); err != nil {
				logrus.WithFields(logrus.Fields{"error": err.Error()}).
					Warn("the certificates of the devices enrolled before are not recorded: the CA certificates cannot be read")
				return nil
			}
			read = true
		}
		record, err := certificateRecord([]byte(stored.String), trusted)
		if err != nil {
			logrus.WithFields(logrus.Fields{"did": did, "error": err.Error()}).
				Warn("the enrollment certificate of a device cannot be read, and is not recorded")
			continue
		}
		if err := s.fleets.SetCertificate(ctx, did, record); err != nil && !errors.Is(err, fleets.ErrUnknownDevice) {
			return err
		}
	}
	return nil
}
