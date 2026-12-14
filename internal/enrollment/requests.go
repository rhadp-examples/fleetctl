package enrollment

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"

	"github.com/labstack/echo/v4"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/txsvc/apikit"
)

// The error types of the device's endpoints.
const (
	errorTypeInvalidToken    = "invalid-enrollment-token"
	errorTypeDIDInUse        = "did-in-use"
	errorTypeTooManyPending  = "too-many-pending"
	errorTypeTooLarge        = "too-large"
	errorTypeUnauthenticated = "unauthenticated"
)

// maxRequestBytes is the largest body of an enrollment request: a signing
// request with the few fields beside it is under 2 KiB.
const maxRequestBytes = 16 << 10

// The architectures a device may name.
const (
	archAarch64 = "aarch64"
	archX8664   = "x86_64"
)

// didPattern is what a DID is: 32 lowercase hexadecimal characters.
var didPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// RegisterDevice adds the device's endpoints to e, outside /api/v1, where
// no operator credential is asked for: POST /enroll/requests, which takes an
// enrollment request, and GET /enroll/requests/:did, which answers its
// outcome to a request signed with the key the enrollment request carried.
// They answer their own refusals, with an error_type, since the API group's
// middleware does not run for them. settings name the CA file and the
// broker's address an approved device is answered, where the environment
// does not.
func RegisterDevice(e *echo.Echo, store *Store, settings Settings) error {
	h, err := newDeviceHandlers(store, settings)
	if err != nil {
		return err
	}
	e.POST("/enroll/requests", h.submitRequest)
	e.GET("/enroll/requests/:did", h.outcome)
	return nil
}

// requestBody is the body of POST /enroll/requests: the enrollment token's
// plaintext, the device's DID, its device type and architecture, and a PEM
// certificate signing request for its key.
type requestBody struct {
	Token        string `json:"token"`
	DID          string `json:"did"`
	DeviceType   string `json:"device_type"`
	Architecture string `json:"architecture"`
	CSR          string `json:"csr"`
}

// submitRequest serves POST /enroll/requests for a device, which has no
// operator credential: it refuses a body over 16 KiB with 413, one it
// cannot use with 400 naming the field, then stores the request as Pending
// and uses its token up, and answers 202 with the DID and the request's
// state. A repeat of a stored request answers the same with its state now.
func (h *deviceHandlers) submitRequest(c echo.Context) error {
	r := c.Request()
	if r.ContentLength > maxRequestBytes {
		return tooLarge(c)
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Response(), r.Body, maxRequestBytes))
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return tooLarge(c)
	}
	if err != nil {
		return invalidRequest(c, fmt.Errorf("invalid body: %w", err))
	}
	var body requestBody
	if err := catalog.DecodeBody(bytes.NewReader(raw), &body); err != nil {
		return invalidRequest(c, err)
	}
	csr, err := body.check()
	if err != nil {
		return invalidRequest(c, err)
	}

	stored, err := h.store.SubmitRequest(r.Context(), body.Token, Request{
		DID: body.DID, DeviceType: body.DeviceType, Architecture: body.Architecture, CSR: csr,
	})
	switch {
	case errors.Is(err, ErrInvalidToken):
		return apikit.WriteAPIErrorWithType(c, http.StatusUnauthorized,
			"the enrollment token is missing, unknown, expired, revoked or used by another request", errorTypeInvalidToken)
	case errors.Is(err, ErrDIDInUse):
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict,
			fmt.Sprintf("did %s has an enrollment request or a device already", body.DID), errorTypeDIDInUse)
	case errors.Is(err, ErrTooManyPending):
		return apikit.WriteAPIErrorWithType(c, http.StatusTooManyRequests,
			fmt.Sprintf("%d enrollment requests are pending; try again once an operator has decided some", MaxPending),
			errorTypeTooManyPending)
	case err != nil:
		return writeFailed(c, err)
	}
	return c.JSON(http.StatusAccepted, map[string]string{"did": stored.DID, "state": stored.State})
}

// check checks every field of b but the token, which the store checks, and
// returns the signing request re-encoded as PEM. Its error names the field
// it cannot use.
func (b requestBody) check() (string, error) {
	switch {
	case b.DID == "":
		return "", errors.New("invalid did: missing")
	case !didPattern.MatchString(b.DID):
		return "", fmt.Errorf("invalid did: %q is not 32 lowercase hexadecimal characters", b.DID)
	case b.DeviceType == "":
		return "", errors.New("invalid device_type: missing")
	case b.Architecture == "":
		return "", errors.New("invalid architecture: missing")
	case b.Architecture != archAarch64 && b.Architecture != archX8664:
		return "", fmt.Errorf("invalid architecture: %q is not %s or %s", b.Architecture, archAarch64, archX8664)
	case b.CSR == "":
		return "", errors.New("invalid csr: missing")
	}
	return checkCSR(b.CSR, b.DID)
}

// checkCSR checks that text is one PEM certificate signing request for an
// ECDSA P-256 key, with did as its common name, whose signature verifies
// with that key, and returns it re-encoded as PEM, so that the same request
// is stored the same way however it was sent. Its error names the field
// csr.
func checkCSR(text, did string) (string, error) {
	csr, err := readCSR(text)
	if err != nil {
		return "", err
	}
	if csr.Subject.CommonName != did {
		return "", fmt.Errorf("invalid csr: common name %q is not the did", csr.Subject.CommonName)
	}
	if err := csr.CheckSignature(); err != nil {
		return "", errors.New("invalid csr: its signature does not verify with its key")
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr.Raw})), nil
}

// readCSR reads text as one PEM certificate signing request, with nothing
// after it, for an ECDSA P-256 key. It checks neither the request's common
// name nor its signature. Its error names the field csr; with an error for
// the key, it returns the request it read beside it.
func readCSR(text string) (*x509.CertificateRequest, error) {
	block, rest := pem.Decode([]byte(text))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, errors.New("invalid csr: not a PEM certificate signing request (CERTIFICATE REQUEST)")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if len(bytes.TrimSpace(rest)) != 0 {
		// The first request is returned where it can be read, for whoever
		// says what was asked for.
		if err != nil {
			csr = nil
		}
		return csr, errors.New("invalid csr: more than one PEM block")
	}
	if err != nil {
		return nil, fmt.Errorf("invalid csr: does not parse: %v", err)
	}
	key, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return csr, errors.New("invalid csr: not for an ECDSA P-256 key")
	}
	return csr, nil
}

// ReadRenewalCSR reads text as the certificate signing request of a device
// that renews its certificate: one PEM certificate signing request, with
// nothing after it, for an ECDSA P-256 key, whose signature verifies with
// that key. It does not look at the request's common name: whoever took the
// request compares it with the DID the request came from. A text that is no
// such request is an error that says why; where the text's first request
// can be read all the same, it is returned beside the error, for the log to
// name the DID that was asked for.
func ReadRenewalCSR(text string) (*x509.CertificateRequest, error) {
	csr, err := readCSR(text)
	if err != nil {
		return csr, err
	}
	if err := csr.CheckSignature(); err != nil {
		return csr, errors.New("invalid csr: its signature does not verify with its key")
	}
	return csr, nil
}

// tooLarge answers 413 too-large for a body over maxRequestBytes.
func tooLarge(c echo.Context) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusRequestEntityTooLarge,
		fmt.Sprintf("the body is larger than %d bytes", maxRequestBytes), errorTypeTooLarge)
}
