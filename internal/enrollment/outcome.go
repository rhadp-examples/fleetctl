package enrollment

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"
)

// The headers of a signed request for the outcome of an enrollment request.
const (
	headerTimestamp = "X-Fleet-Timestamp"
	headerSignature = "X-Fleet-Signature"
)

// maxClockSkew is how far the timestamp of a request for the outcome may be
// from the fleet service's clock, either way.
const maxClockSkew = 300 * time.Second

// unauthenticatedMessage is the one message of every refusal of a request
// for the outcome, so that no refusal tells whether the DID is known.
const unauthenticatedMessage = "the request is not signed in time by the key of an enrollment request for this did"

// deviceHandlers serves the device's endpoints from the enrollment store.
type deviceHandlers struct {
	store *Store
	// standIn is a signing request for a key of no device, whose key a
	// request for the outcome of an unknown DID is verified against, so that
	// it takes the time a known DID with a wrong signature takes.
	standIn string
	// settings name the CA file and the broker's address an approved device
	// is answered.
	settings Settings
}

// newDeviceHandlers returns the device's handlers on store, with a stand-in
// signing request for a key made for the purpose.
func newDeviceHandlers(store *Store, settings Settings) (*deviceHandlers, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("making the stand-in key: %w", err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "stand-in"},
	}, key)
	if err != nil {
		return nil, fmt.Errorf("making the stand-in signing request: %w", err)
	}
	return &deviceHandlers{
		store:    store,
		standIn:  string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})),
		settings: settings,
	}, nil
}

// BrokerPublicURLEnv names the address devices reach the MQTT broker at,
// such as tls://broker.example:8883, which an approved device is told.
const BrokerPublicURLEnv = "FLEETD_BROKER_PUBLIC_URL"

// outcomeAnswer is the answer to a request for the outcome: the DID, the
// request's state, the reason when it is Rejected, and when it is Approved
// the device's certificate and the CA certificates the fleet service
// trusts, each as PEM, and the broker's address when
// FLEETD_BROKER_PUBLIC_URL names one.
type outcomeAnswer struct {
	DID            string  `json:"did"`
	State          string  `json:"state"`
	Reason         *string `json:"reason,omitempty"`
	Certificate    string  `json:"certificate,omitempty"`
	CACertificates string  `json:"ca_certificates,omitempty"`
	BrokerURL      string  `json:"broker_url,omitempty"`
}

// outcome serves GET /enroll/requests/:did for a device, which has no
// operator credential. The request carries X-Fleet-Timestamp, an RFC 3339
// time within 300 s of the store's clock, and X-Fleet-Signature, the base64
// ASN.1 ECDSA signature over the SHA-256 of "GET /enroll/requests/<did>", a
// line feed and the timestamp, by the key of the DID's stored signing
// request. It answers 200 with the request's state, its reason when it is
// Rejected, and its certificate with the CA certificates of the file
// FLEETD_CA_CERT_FILE names and the value of FLEETD_BROKER_PUBLIC_URL, read
// for each answer, when it is Approved; 503 unavailable when that file
// cannot be read. Every refusal, an unknown DID included, is the same
// 401 unauthenticated.
func (h *deviceHandlers) outcome(c echo.Context) error {
	did := c.Param("did")
	stamp := c.Request().Header.Get(headerTimestamp)
	signature := c.Request().Header.Get(headerSignature)
	if stamp == "" || signature == "" {
		return unauthenticated(c)
	}
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return unauthenticated(c)
	}
	if skew := h.store.now().Sub(at); skew > maxClockSkew || skew < -maxClockSkew {
		return unauthenticated(c)
	}
	sig, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		return unauthenticated(c)
	}

	req, err := h.store.Request(c.Request().Context(), did)
	known := err == nil
	if err != nil && !errors.Is(err, ErrUnknownRequest) {
		return readFailed(c, err)
	}
	csr := h.standIn
	if known {
		csr = req.CSR
	}
	// An unknown DID is verified against the stand-in key, so that it is
	// refused after the same work as a wrong signature.
	key, err := csrKey(csr)
	if err != nil {
		// Only a request whose signing request was checked is stored, so this
		// is a damaged row; it is refused as an unknown DID would be.
		logrus.WithFields(logrus.Fields{
			"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
			"did":        did,
			"error":      err.Error(),
		}).Error("the stored signing request of an enrollment request cannot be read")
		known = false
		if key, err = csrKey(h.standIn); err != nil {
			return readFailed(c, err)
		}
	}
	digest := sha256.Sum256([]byte(http.MethodGet + " /enroll/requests/" + did + "\n" + stamp))
	if !ecdsa.VerifyASN1(key, digest[:], sig) || !known {
		return unauthenticated(c)
	}

	answer := outcomeAnswer{DID: req.DID, State: req.State}
	switch req.State {
	case StateRejected:
		answer.Reason = req.Reason
	case StateApproved:
		bundle, err := caCertificates(h.settings.CACert())
		if err != nil {
			logrus.WithFields(logrus.Fields{
				"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
				"error":      err.Error(),
			}).Error("CA certificates not read")
			return apikit.WriteAPIErrorWithType(c, http.StatusServiceUnavailable,
				"the CA certificates cannot be read; try again later", errorTypeUnavailable)
		}
		answer.Certificate = req.Certificate
		answer.CACertificates = bundle
		answer.BrokerURL = h.settings.brokerURL()
	}
	return c.JSON(http.StatusOK, answer)
}

// caCertificates returns every certificate of the file at path, the file
// FLEETD_CA_CERT_FILE names unless the fleet service was started with
// another: the CAs the fleet service trusts, as PEM, read at each call so
// that a changed file is answered without a restart. Its error names the
// setting and why it gave none.
func caCertificates(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("%s is not set", CACertFileEnv)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading the file %s names: %w", CACertFileEnv, err)
	}
	var bundle []byte
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return "", fmt.Errorf("the file %s names holds a certificate that cannot be parsed: %w", CACertFileEnv, err)
		}
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes})...)
	}
	if len(bundle) == 0 {
		return "", fmt.Errorf("the file %s names holds no PEM certificate", CACertFileEnv)
	}
	return string(bundle), nil
}

// csrKey returns the ECDSA key of the PEM signing request text.
func csrKey(text string) (*ecdsa.PublicKey, error) {
	csr, err := parseCSR(text)
	if err != nil {
		return nil, err
	}
	key, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("stored signing request is not for an ECDSA key")
	}
	return key, nil
}

// unauthenticated answers 401 unauthenticated with the one body of every
// refusal of a request for the outcome.
func unauthenticated(c echo.Context) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusUnauthorized, unauthenticatedMessage, errorTypeUnauthenticated)
}
