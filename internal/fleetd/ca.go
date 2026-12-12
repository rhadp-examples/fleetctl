package fleetd

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/txsvc/fleetctl/internal/enrollment"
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
func registerCA(api *echo.Group, settings enrollment.Settings) {
	api.GET("/ca", func(c echo.Context) error { return handleCA(c, settings) })
}

// handleCA answers the certificates of the file FLEETD_CA_CERT_FILE names,
// or of the file the fleet service was started with, read at each request so
// a changed file is served without a restart, or 503 when there is none.
func handleCA(c echo.Context, settings enrollment.Settings) error {
	certs, err := readCACertificates(settings.CACert())
	if err != nil {
		return apikit.WriteAPIErrorWithType(c, http.StatusServiceUnavailable, err.Error(), "unavailable")
	}
	return c.JSON(http.StatusOK, caAnswer{Certificates: certs, Replacing: false})
}

// readCACertificates reads every PEM certificate of the file at path. The
// error, for a caller, names FLEETD_CA_CERT_FILE and why it gave none.
func readCACertificates(path string) ([]caCertificate, error) {
	if path == "" {
		return nil, fmt.Errorf("no CA certificate is configured: %s is not set", CACertFileEnv)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no CA certificate: the file %s names does not exist", CACertFileEnv)
		}
		return nil, fmt.Errorf("no CA certificate: the file %s names cannot be read", CACertFileEnv)
	}
	var certs []caCertificate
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
			return nil, fmt.Errorf("no CA certificate: the file %s names holds a certificate that cannot be parsed", CACertFileEnv)
		}
		certs = append(certs, caCertificate{
			PEM:      string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes})),
			NotAfter: cert.NotAfter.UTC().Format(time.RFC3339),
		})
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("no CA certificate: the file %s names holds no PEM certificate", CACertFileEnv)
	}
	return certs, nil
}
