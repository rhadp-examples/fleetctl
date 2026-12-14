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

	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/rhadp/fleetctl/internal/pki"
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
	certs, err := s.fileCAs()
	if err != nil {
		return nil, nil, err
	}
	recorded, err := readRecordedCA(ctx, s.db.SqlDB)
	if err != nil {
		return nil, nil, err
	}
	return certs, recorded, nil
}

// fileCAs reads the certificates of the file of CA certificates, in the
// file's order: at least one. Its errors are those TrustedCAs names for the
// file.
func (s *Store) fileCAs() ([]*x509.Certificate, error) {
	path := s.settings.CACert()
	if path == "" {
		return nil, fmt.Errorf("%w: %s is not set", ErrNoCAFile, CACertFileEnv)
	}
	certs, err := pki.ReadCertificates(path)
	if err != nil {
		return nil, fmt.Errorf("the file %s names: %w", CACertFileEnv, err)
	}
	return certs, nil
}

// OnUnseenCA has look called when a certificate was issued that tells of a
// CA the fleet service has not seen in its file: one under none of the CAs
// it trusts, or one issued while the file's first certificate is another
// than the CA recorded as current; and when an approved device is answered
// its outcome while the file's first certificate is another than that CA.
// look is the look at the file that WatchCA is part of, with whatever its
// caller does with what it finds; when it returns, the trusted CAs are read
// once more. It is set before the store issues anything, and nil for none.
func (s *Store) OnUnseenCA(look func()) { s.lookAtCA = look }

// trustedOnceSeen returns what TrustedCAs returns, after the file was looked
// at (OnUnseenCA) when its first certificate is another than the CA recorded
// as current. A device approved under the CA before asks for its outcome
// whenever it likes: answered in that time the file's CA alone, it could not
// verify a broker whose certificate is still under the old one, would never
// connect and so never renew. The look starts the overlap, and with it the
// old CA is among the trusted ones.
func (s *Store) trustedOnceSeen(ctx context.Context) ([]*x509.Certificate, error) {
	certs, recorded, err := s.fileAndRecordedCAs(ctx)
	if err != nil {
		return nil, err
	}
	if recorded != nil && !recorded.current.Equal(certs[0]) && s.lookAtCA != nil {
		s.lookAtCA()
	}
	certs, _, err = s.TrustedCAsAndOverlap(ctx)
	return certs, err
}

// errCAsNotRead is what errors.Is finds in the error of underTrusted when the
// trusted CA certificates could not be read.
var errCAsNotRead = errors.New("the CA certificates cannot be read")

// underTrusted is what the fleet service records of the device certificate
// cert, PEM, that the signer just issued, when it expires and the CA it is
// under, with every CA certificate the fleet service trusts then.
//
// The CA certificates are read once the certificate is there: it is under
// the CA the signer had when it signed. A signer may sign under a new CA
// before the fleet service has seen it in its file. So when the certificate
// is under none of the trusted CAs, or the file's CA is another than the one
// recorded as current, the file is looked at at once (OnUnseenCA), which
// starts the overlap when the file holds the new CA, and the certificate is
// held against what is trusted after that.
//
// A certificate that is under none of them still is nobody's to have: the
// device would be answered CA certificates that do not include its own, and
// the fleet service would record it under no CA, never tell it to renew and
// never count it. That is an error of ErrSignerUnavailable, as a certificate
// that cannot be read is; CA certificates that cannot be read are one of
// errCAsNotRead.
func (s *Store) underTrusted(ctx context.Context, cert []byte) (fleets.Certificate, []*x509.Certificate, error) {
	for looked := false; ; looked = true {
		trusted, recorded, err := s.fileAndRecordedCAs(ctx)
		if err != nil {
			return fleets.Certificate{}, nil, fmt.Errorf("%w: %w", errCAsNotRead, err)
		}
		seen := recorded == nil || recorded.current.Equal(trusted[0])
		if recorded != nil && recorded.old != nil && !slices.ContainsFunc(trusted, recorded.old.Equal) {
			trusted = append(trusted, recorded.old)
		}
		record, err := certificateRecord(cert, trusted)
		if err != nil {
			return fleets.Certificate{}, nil, fmt.Errorf("%w: the signer answered %v", ErrSignerUnavailable, err)
		}
		if (record.CA == "" || !seen) && !looked && s.lookAtCA != nil {
			s.lookAtCA()
			continue
		}
		if record.CA == "" {
			return fleets.Certificate{}, nil, fmt.Errorf("%w: the signer answered a certificate under no CA the fleet service trusts", ErrSignerUnavailable)
		}
		return record, trusted, nil
	}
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
// limit, a certificate that is under no CA the fleet service trusts, also
// after it looked at its CA file for it (OnUnseenCA), and CA certificates
// that cannot be read, are an error of ErrSignerUnavailable. A ctx that ends
// before the certificate is recorded, as the ctx of a request whose time to
// live has passed does, is one too: a certificate nobody waits for is not
// recorded. Each leaves what is recorded for the device as it was.
func (s *Store) Renew(ctx context.Context, did string, csr *x509.CertificateRequest, limit time.Duration) (Renewal, error) {
	if _, err := s.fleets.DeviceCertificate(ctx, did); err != nil {
		return Renewal{}, err
	}
	cert, err := s.sign(ctx, csr, did, limit, "renewal")
	if err != nil {
		return Renewal{}, err
	}
	issued, trusted, err := s.underTrusted(ctx, cert)
	if errors.Is(err, errCAsNotRead) {
		return Renewal{}, fmt.Errorf("%w: %v", ErrSignerUnavailable, err)
	}
	if err != nil {
		return Renewal{}, err
	}
	// The signer may have answered at the very moment the wait for it ended.
	if err := ctx.Err(); err != nil {
		return Renewal{}, fmt.Errorf("%w: the renewal was cancelled before the certificate was recorded: %v", ErrSignerUnavailable, err)
	}
	if err := s.fleets.SetCertificate(ctx, did, issued); err != nil {
		return Renewal{}, err
	}
	return Renewal{Certificate: string(cert), CACertificates: string(pki.EncodeCertificates(trusted))}, nil
}

// issued is what the fleet service records of the device certificate cert,
// PEM, that the signer just issued for an approval: when it expires, and the
// CA it is under among those the fleet service trusts (underTrusted), "" when
// they cannot be read. A certificate that cannot be read, or that is under
// none of the CAs that were read, is an error of ErrSignerUnavailable.
func (s *Store) issued(ctx context.Context, cert []byte) (fleets.Certificate, error) {
	record, _, err := s.underTrusted(ctx, cert)
	if errors.Is(err, errCAsNotRead) {
		// An approval does not fail for CA certificates that cannot be read:
		// the device's certificate is issued, and the device is answered
		// them when it asks.
		if record, err = certificateRecord(cert, nil); err != nil {
			return fleets.Certificate{}, fmt.Errorf("%w: the signer answered %v", ErrSignerUnavailable, err)
		}
		return record, nil
	}
	return record, err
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
