package enrollment

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/rhadp/fleetctl/internal/kube"
)

// DefaultPollInterval is how often the cert-manager signer reads a
// CertificateRequest while it waits for its answer.
const DefaultPollInterval = time.Second

// The CertificateRequest the cert-manager signer asks for.
const (
	// certificateRequestAPI is the API group and version of cert-manager's
	// resources.
	certificateRequestAPI = "cert-manager.io/v1"
	// certificateRequestDuration is DeviceCertValidity as cert-manager reads
	// a duration.
	certificateRequestDuration = "8760h"
	// certificateRequestPrefix starts the generated name of each request,
	// before the DID.
	certificateRequestPrefix = "fleetd-"
)

// certificateRequestUsages are the usages of a device certificate, in
// cert-manager's names.
var certificateRequestUsages = []string{"client auth", "digital signature"}

// CertManagerConfig is how the cert-manager signer reaches cert-manager. The
// zero values of all fields but Issuer are those of a pod.
type CertManagerConfig struct {
	// Kube says where the service account and the Kubernetes API are.
	Kube kube.Config
	// Issuer is the name of the cert-manager Issuer of the CA, in the
	// service account's namespace.
	Issuer string
	// PollInterval is how often a request is read while the signer waits;
	// DefaultPollInterval when 0.
	PollInterval time.Duration
	// Timeout bounds how long the signer waits for one certificate;
	// DefaultSignTimeout when 0.
	Timeout time.Duration
}

// NewCertManagerSigner returns the signer that asks cert-manager for each
// certificate with a CertificateRequest to cfg.Issuer in the service
// account's namespace, and deletes the request once it is answered. An empty
// issuer is an error naming SignerIssuerEnv. It reads nothing yet: the
// service account's files are read at each issue.
func NewCertManagerSigner(cfg CertManagerConfig) (Signer, error) {
	if cfg.Issuer == "" {
		return nil, fmt.Errorf("%s=%s needs %s, the name of the CA's cert-manager Issuer", SignerEnv, SignerCertManager, SignerIssuerEnv)
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultSignTimeout
	}
	return &certManagerSigner{cfg: cfg, kube: kube.New(cfg.Kube)}, nil
}

// certManagerSigner asks cert-manager for each certificate.
type certManagerSigner struct {
	cfg  CertManagerConfig
	kube *kube.Client
}

// certificateRequest is the part of a CertificateRequest the signer writes
// and reads. Request and Certificate are PEM, which JSON carries as base64.
type certificateRequest struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name         string `json:"name,omitempty"`
		GenerateName string `json:"generateName,omitempty"`
	} `json:"metadata"`
	Spec struct {
		Request   []byte    `json:"request"`
		Duration  string    `json:"duration"`
		Usages    []string  `json:"usages"`
		IssuerRef issuerRef `json:"issuerRef"`
	} `json:"spec"`
	Status struct {
		Certificate []byte                   `json:"certificate,omitempty"`
		Conditions  []certificateRequestCond `json:"conditions,omitempty"`
	} `json:"status,omitzero"`
}

// issuerRef names the Issuer that is to sign.
type issuerRef struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Group string `json:"group"`
}

// certificateRequestCond is one condition of a CertificateRequest's status.
type certificateRequestCond struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// Sign creates a CertificateRequest for csr in the service account's
// namespace, reads it every PollInterval until cert-manager issued the
// certificate, refused it, or Timeout or ctx ended the wait, and returns the
// certificate cert-manager issued. The request is deleted in every case,
// also when ctx is done, even while the request was being created. Every
// error is of ErrSignerUnavailable; a refusal by cert-manager is a
// *SignerRefusedError with its reason.
func (s *certManagerSigner) Sign(ctx context.Context, csr *x509.CertificateRequest, did string) ([]byte, error) {
	ns, err := s.kube.Namespace()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSignerUnavailable, err)
	}
	collection := "/apis/" + certificateRequestAPI + "/namespaces/" + url.PathEscape(ns) + "/certificaterequests"

	var req certificateRequest
	req.APIVersion, req.Kind = certificateRequestAPI, "CertificateRequest"
	req.Metadata.GenerateName = certificateRequestPrefix + strings.ToLower(did) + "-"
	req.Spec.Request = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr.Raw})
	req.Spec.Duration = certificateRequestDuration
	req.Spec.Usages = certificateRequestUsages
	req.Spec.IssuerRef = issuerRef{Name: s.cfg.Issuer, Kind: "Issuer", Group: "cert-manager.io"}

	// The POST does not end with ctx, which the Kubernetes client bounds by
	// its timeout: a request created while the answer was on its way would
	// otherwise be left behind without its name.
	var created certificateRequest
	if err := s.kube.Post(context.WithoutCancel(ctx), collection, req, &created); err != nil {
		return nil, fmt.Errorf("%w: asking cert-manager for the certificate of %s: %v", ErrSignerUnavailable, did, err)
	}
	name := created.Metadata.Name
	if name == "" {
		return nil, fmt.Errorf("%w: the Kubernetes API answered the CertificateRequest of %s without its name", ErrSignerUnavailable, did)
	}
	path := collection + "/" + url.PathEscape(name)
	defer s.delete(ctx, ns, name, path)
	if ctx.Err() != nil {
		return nil, s.notIssued(ctx, ns, name)
	}

	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	tick := time.NewTicker(s.cfg.PollInterval)
	defer tick.Stop()
	for {
		var got certificateRequest
		if err := s.kube.Get(ctx, path, &got); err != nil {
			if ctx.Err() != nil {
				return nil, s.notIssued(ctx, ns, name)
			}
			return nil, fmt.Errorf("%w: reading the CertificateRequest %s/%s: %v", ErrSignerUnavailable, ns, name, err)
		}
		if cert, err := answered(ns, name, got); cert != nil || err != nil {
			return cert, err
		}
		select {
		case <-ctx.Done():
			return nil, s.notIssued(ctx, ns, name)
		case <-tick.C:
		}
	}
}

// answered reads the status of the CertificateRequest ns/name: the
// certificate once it is issued, a *SignerRefusedError once cert-manager
// denied it, found it invalid or failed it, and neither while it is pending.
func answered(ns, name string, cr certificateRequest) ([]byte, error) {
	cond := func(typ string) (certificateRequestCond, bool) {
		for _, c := range cr.Status.Conditions {
			if c.Type == typ {
				return c, true
			}
		}
		return certificateRequestCond{}, false
	}
	refused := func(what string, c certificateRequestCond) error {
		reason := fmt.Sprintf("cert-manager %s the CertificateRequest %s/%s", what, ns, name)
		for _, s := range []string{c.Reason, c.Message} {
			if s != "" {
				reason += ": " + s
			}
		}
		return &SignerRefusedError{Reason: reason}
	}

	if c, ok := cond("Denied"); ok && c.Status == "True" {
		return nil, refused("denied", c)
	}
	if c, ok := cond("InvalidRequest"); ok && c.Status == "True" {
		return nil, refused("found invalid", c)
	}
	ready, ok := cond("Ready")
	switch {
	case !ok:
		return nil, nil
	case ready.Status == "True" && len(cr.Status.Certificate) > 0:
		if block, _ := pem.Decode(cr.Status.Certificate); block == nil || block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("%w: the CertificateRequest %s/%s is ready but holds no PEM certificate", ErrSignerUnavailable, ns, name)
		}
		return cr.Status.Certificate, nil
	case ready.Status == "False" && ready.Reason == "Denied":
		return nil, refused("denied", ready)
	case ready.Status == "False" && ready.Reason == "Failed":
		return nil, refused("failed", ready)
	}
	return nil, nil
}

// notIssued is the error of a wait that ctx ended before cert-manager
// answered.
func (s *certManagerSigner) notIssued(ctx context.Context, ns, name string) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: cert-manager did not issue the CertificateRequest %s/%s in time", ErrSignerUnavailable, ns, name)
	}
	return fmt.Errorf("%w: the wait for the CertificateRequest %s/%s was cancelled: %v", ErrSignerUnavailable, ns, name, ctx.Err())
}

// delete deletes the CertificateRequest at path with a context of its own,
// since the caller's may be done, which the Kubernetes client bounds by its
// timeout. A request that cannot be deleted is logged and left behind.
func (s *certManagerSigner) delete(ctx context.Context, ns, name, path string) {
	if err := s.kube.Delete(context.WithoutCancel(ctx), path); err != nil && !kube.IsNotFound(err) {
		logrus.WithFields(logrus.Fields{
			"certificate_request": ns + "/" + name,
			"error":               err.Error(),
		}).Error("CertificateRequest not deleted")
	}
}
