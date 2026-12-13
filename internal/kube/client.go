// Package kube talks to the Kubernetes API of the cluster the process runs
// in, with plain HTTPS requests under the pod's service account: a JSON
// object to and from a path, with no client library.
//
// The service account's token, CA certificate and namespace are read from
// their files at each use, so a token the kubelet rotated is picked up and a
// file that is missing is an error of the request, not of the start.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultServiceAccountDir is where a pod finds its service account's token,
// the cluster's CA certificate and its namespace.
const DefaultServiceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// DefaultTimeout bounds one request to the API.
const DefaultTimeout = 30 * time.Second

// The environment variables a pod is given the API's address in.
const (
	HostEnv = "KUBERNETES_SERVICE_HOST"
	PortEnv = "KUBERNETES_SERVICE_PORT"
)

// maxAnswer bounds how much of an answer the client reads.
const maxAnswer = 4 << 20

// Config says where the client finds the service account and the API. The
// zero Config is the one of a pod.
type Config struct {
	// ServiceAccountDir holds the files token, ca.crt and namespace;
	// DefaultServiceAccountDir when empty.
	ServiceAccountDir string
	// Host is the API's host:port; else KUBERNETES_SERVICE_HOST and
	// KUBERNETES_SERVICE_PORT, read at each request.
	Host string
	// Timeout bounds each request; DefaultTimeout when 0.
	Timeout time.Duration
}

// Client sends requests to the Kubernetes API as Config says. It is safe for
// concurrent use.
type Client struct {
	cfg Config
}

// New returns a client for cfg. It reads nothing yet.
func New(cfg Config) *Client {
	if cfg.ServiceAccountDir == "" {
		cfg.ServiceAccountDir = DefaultServiceAccountDir
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	return &Client{cfg: cfg}
}

// APIError is an answer of the API that is not a success: its status, and
// the reason and message of the Status object it carried, or the body's text
// when it carried none.
type APIError struct {
	// Method and Path are the request's.
	Method string
	Path   string
	// StatusCode is the HTTP status of the answer.
	StatusCode int
	// Reason is the Status object's reason, such as Forbidden or NotFound;
	// empty when the answer carried no Status object.
	Reason string
	// Message is the Status object's message, else the body's text.
	Message string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("%s %s: the Kubernetes API answered %d %s", e.Method, e.Path, e.StatusCode, http.StatusText(e.StatusCode))
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

// IsNotFound reports whether err is an answer 404 of the API.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// Namespace is the namespace of the service account, read from its file.
func (c *Client) Namespace() (string, error) {
	raw, err := c.readFile("namespace")
	if err != nil {
		return "", err
	}
	ns := strings.TrimSpace(string(raw))
	if ns == "" {
		return "", fmt.Errorf("the service account's namespace file %s is empty", c.path("namespace"))
	}
	return ns, nil
}

// Get reads the object at path, such as
// /api/v1/namespaces/<ns>/secrets/<name>, into out; out may be nil.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out)
}

// Post sends the object in to path as JSON and reads the answer into out;
// out may be nil.
func (c *Client) Post(ctx context.Context, path string, in, out any) error {
	return c.do(ctx, http.MethodPost, path, in, out)
}

// Put replaces the object at path with in, sent as JSON, and reads the
// answer into out; out may be nil. At the path of a subresource, such as
// .../certificates/<name>/status, the API takes that part of in alone.
func (c *Client) Put(ctx context.Context, path string, in, out any) error {
	return c.do(ctx, http.MethodPut, path, in, out)
}

// Delete deletes the object at path.
func (c *Client) Delete(ctx context.Context, path string) error {
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}

// do sends one request with the service account's token, within the
// client's timeout, and decodes a successful answer into out. An answer that
// is not a success is an *APIError. No error carries the token.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	host, err := c.host()
	if err != nil {
		return err
	}
	token, err := c.readFile("token")
	if err != nil {
		return err
	}
	httpClient, err := c.httpClient()
	if err != nil {
		return err
	}

	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("%s %s: encoding the request: %w", method, path, err)
		}
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "https://"+host+path, body)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s %s: the Kubernetes API did not answer within %s: %w", method, path, c.cfg.Timeout, context.DeadlineExceeded)
		}
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s %s: the Kubernetes API did not finish its answer within %s: %w", method, path, c.cfg.Timeout, context.DeadlineExceeded)
		}
		return fmt.Errorf("%s %s: reading the answer: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return apiError(method, path, resp.StatusCode, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: decoding the answer: %w", method, path, err)
	}
	return nil
}

// apiError makes the error of an answer that is not a success from its
// Status object, or from its text when it is not one.
func apiError(method, path string, code int, raw []byte) *APIError {
	e := &APIError{Method: method, Path: path, StatusCode: code}
	var status struct {
		Kind    string `json:"kind"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &status) == nil && status.Kind == "Status" {
		e.Reason, e.Message = status.Reason, status.Message
		return e
	}
	e.Message = strings.TrimSpace(string(raw))
	return e
}

// host is the API's host:port: Config.Host, else the pod's environment.
func (c *Client) host() (string, error) {
	if c.cfg.Host != "" {
		return c.cfg.Host, nil
	}
	host, port := os.Getenv(HostEnv), os.Getenv(PortEnv)
	if host == "" || port == "" {
		return "", fmt.Errorf("%s and %s are not set: the Kubernetes API is reached from a pod only", HostEnv, PortEnv)
	}
	return net.JoinHostPort(host, port), nil
}

// httpClient is a client for one request that trusts the service account's
// CA certificate alone. It keeps no connection open after the request, since
// the next one makes its own client from the files as they are then.
func (c *Client) httpClient() (*http.Client, error) {
	caPEM, err := c.readFile("ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("the service account's CA file %s holds no PEM certificate", c.path("ca.crt"))
	}
	return &http.Client{Transport: &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
	}}, nil
}

// readFile reads one file of the service account.
func (c *Client) readFile(name string) ([]byte, error) {
	raw, err := os.ReadFile(c.path(name))
	if err != nil {
		return nil, fmt.Errorf("reading the service account's %s: %w", name, err)
	}
	return raw, nil
}

func (c *Client) path(name string) string {
	return filepath.Join(c.cfg.ServiceAccountDir, name)
}
