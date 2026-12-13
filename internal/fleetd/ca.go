package fleetd

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/txsvc/fleetctl/internal/enrollment"
	"github.com/txsvc/fleetctl/internal/fleets"
	"github.com/txsvc/fleetctl/internal/pki"
)

// CACertFileEnv names the environment variable that holds the path of the
// file with the CA certificates the fleet service runs under.
const CACertFileEnv = "FLEETD_CA_CERT_FILE"

// caCertificate is one CA certificate as GET /api/v1/ca answers it.
type caCertificate struct {
	PEM      string `json:"pem"`
	NotAfter string `json:"not_after"`
}

// caOverlap is the overlap as GET /api/v1/ca answers it: when it started and
// when it ends, the old and the new CA, each as the hexadecimal SHA-256
// fingerprint of its certificate, which is how a device's certificate names
// its CA, and how many devices are still under the old one.
type caOverlap struct {
	StartedAt         string `json:"started_at"`
	EndsAt            string `json:"ends_at"`
	OldCA             string `json:"old_ca"`
	NewCA             string `json:"new_ca"`
	DevicesUnderOldCA int    `json:"devices_under_old_ca"`
}

// caAnswer is the answer of GET /api/v1/ca. Replacing is true while an
// overlap runs, in which a new CA is rolled out beside the old one and
// Overlap says how far that is; without one Overlap is null. An overlap
// never starts by itself locally, where nothing replaces the CA.
type caAnswer struct {
	Certificates []caCertificate `json:"certificates"`
	Replacing    bool            `json:"replacing"`
	Overlap      *caOverlap      `json:"overlap"`
}

// registerCA adds GET /ca to the authenticated API group: any valid
// credential may read the CA certificates.
func registerCA(api *echo.Group, enroll *enrollment.Store, fl *fleets.Store) {
	api.GET("/ca", func(c echo.Context) error { return handleCA(c, enroll, fl) })
}

// handleCA answers every CA certificate the fleet service trusts
// (enrollment.Store.TrustedCAs): the certificates of the file
// FLEETD_CA_CERT_FILE names, or of the file the fleet service was started
// with, read at each request so a changed file is served without a restart,
// and the old CA while an overlap runs; or 503 when there is none. With an
// overlap it answers the overlap too, and counts the devices whose recorded
// certificate is under the old CA, online or not. It reads without a
// transaction.
func handleCA(c echo.Context, enroll *enrollment.Store, fl *fleets.Store) error {
	ctx := c.Request().Context()
	// The CAs and the overlap are of one moment: an overlap that ends while
	// this is answered is shown whole or not at all.
	trusted, overlap, err := enroll.TrustedCAsAndOverlap(ctx)
	if err != nil {
		return apikit.WriteAPIErrorWithType(c, http.StatusServiceUnavailable, noCAMessage(err), "unavailable")
	}
	certs := make([]caCertificate, 0, len(trusted))
	for _, cert := range trusted {
		certs = append(certs, caCertificate{
			PEM:      string(pki.EncodeCertificates([]*x509.Certificate{cert})),
			NotAfter: cert.NotAfter.UTC().Format(time.RFC3339),
		})
	}
	answer := caAnswer{Certificates: certs}
	if overlap != nil {
		old := pki.Fingerprint(overlap.OldCA)
		under, err := fl.CountDevicesUnderCA(ctx, old)
		if err != nil {
			return err
		}
		answer.Replacing = true
		answer.Overlap = &caOverlap{
			StartedAt: overlap.StartedAt.UTC().Format(time.RFC3339), EndsAt: overlap.EndsAt.UTC().Format(time.RFC3339),
			OldCA: old, NewCA: pki.Fingerprint(overlap.NewCA), DevicesUnderOldCA: under,
		}
	}
	return c.JSON(http.StatusOK, answer)
}

// noCAMessage says, for a caller, why the CA certificates could not be read
// with err: it names FLEETD_CA_CERT_FILE and what is wrong with it or its
// file, and nothing of the file's path.
func noCAMessage(err error) string {
	switch {
	case errors.Is(err, enrollment.ErrNoCAFile):
		return fmt.Sprintf("no CA certificate is configured: %s is not set", CACertFileEnv)
	case errors.Is(err, os.ErrNotExist):
		return fmt.Sprintf("no CA certificate: the file %s names does not exist", CACertFileEnv)
	case errors.Is(err, pki.ErrBadCertificate):
		return fmt.Sprintf("no CA certificate: the file %s names holds a certificate that cannot be parsed", CACertFileEnv)
	case errors.Is(err, pki.ErrNoCertificate):
		return fmt.Sprintf("no CA certificate: the file %s names holds no PEM certificate", CACertFileEnv)
	}
	return fmt.Sprintf("no CA certificate: the file %s names cannot be read", CACertFileEnv)
}
