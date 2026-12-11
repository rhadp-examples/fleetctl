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
	"time"

	"github.com/labstack/echo/v4"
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
}

// newDeviceHandlers returns the device's handlers on store, with a stand-in
// signing request for a key made for the purpose.
func newDeviceHandlers(store *Store) (*deviceHandlers, error) {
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
		store:   store,
		standIn: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})),
	}, nil
}

// outcomeAnswer is the answer to a request for the outcome: the DID, the
// request's state, and the reason when it is Rejected.
type outcomeAnswer struct {
	DID    string  `json:"did"`
	State  string  `json:"state"`
	Reason *string `json:"reason,omitempty"`
}

// outcome serves GET /enroll/requests/:did for a device, which has no
// operator credential. The request carries X-Fleet-Timestamp, an RFC 3339
// time within 300 s of the store's clock, and X-Fleet-Signature, the base64
// ASN.1 ECDSA signature over the SHA-256 of "GET /enroll/requests/<did>", a
// line feed and the timestamp, by the key of the DID's stored signing
// request. It answers 200 with the request's state, and its reason when it
// is Rejected. Every refusal, an unknown DID included, is the same 401
// unauthenticated.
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
	if req.State == StateRejected {
		answer.Reason = req.Reason
	}
	return c.JSON(http.StatusOK, answer)
}

// csrKey returns the ECDSA key of the PEM signing request text.
func csrKey(text string) (*ecdsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("stored signing request is not PEM")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing stored signing request: %w", err)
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
