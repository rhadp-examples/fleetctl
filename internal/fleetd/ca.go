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

// caAnswer is the answer of GET /api/v1/ca. Replacing is true while a new CA
// is being rolled out beside the old one, which never happens locally.
type caAnswer struct {
	Certificates []caCertificate `json:"certificates"`
	Replacing    bool            `json:"replacing"`
}

// registerCA adds GET /ca to the authenticated API group: any valid
// credential may read the CA certificates.
func registerCA(api *echo.Group, enroll *enrollment.Store) {
	api.GET("/ca", func(c echo.Context) error { return handleCA(c, enroll) })
}

// handleCA answers every CA certificate the fleet service trusts
// (enrollment.Store.TrustedCAs): the certificates of the file
// FLEETD_CA_CERT_FILE names, or of the file the fleet service was started
// with, read at each request so a changed file is served without a restart,
// or 503 when there is none.
func handleCA(c echo.Context, enroll *enrollment.Store) error {
	trusted, err := enroll.TrustedCAs()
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
	return c.JSON(http.StatusOK, caAnswer{Certificates: certs, Replacing: false})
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
