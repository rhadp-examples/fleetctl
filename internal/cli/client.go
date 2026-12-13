package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/apierr"
)

// tokenPrefix is the token prefix fleetctl is linked with (the Makefile's
// FLEETCTL_LDFLAGS). apikit resolves the endpoint and the credential under it;
// the client resolves the CA file under the same names.
const tokenPrefix = "fleetctl"

// requestTimeout bounds every request of fleetctl's own commands.
const requestTimeout = 30 * time.Second

// Client sends the requests of fleetctl's own commands to the fleet service.
// Unlike apikit's client it keeps the error_type of the fleet service's error
// answers. It takes the endpoint URL and the credential apikit resolved for the
// command, and trusts the CA file apikit's settings name.
type Client struct {
	endpointURL string
	apiKey      string
	httpClient  *http.Client
}

// ClientFromCmd returns the client for cmd. The endpoint URL and the credential
// are those apikit's root command resolved for cmd, and its refusals are
// apikit's; the CA file is --ca-file, else FLEETCTL_CA_FILE, else ca_file of
// config.toml, trusted in addition to the system's authorities. A setting it
// cannot use is a usage error.
func ClientFromCmd(cmd *cobra.Command) (*Client, error) {
	ac, err := apikit.CLIClientFromCmd(cmd)
	if err != nil {
		return nil, newClientError(ErrorTypeUsage, err.Error(), err)
	}
	caFile, err := resolveCAFile(cmd)
	if err != nil {
		return nil, newClientError(ErrorTypeUsage, err.Error(), err)
	}
	httpClient, err := trustingHTTPClient(ac.EndpointURL(), caFile)
	if err != nil {
		return nil, newClientError(ErrorTypeUsage, err.Error(), err)
	}
	return &Client{endpointURL: ac.EndpointURL(), apiKey: ac.APIKey(), httpClient: httpClient}, nil
}

// Do sends one request to path below /api/v1 of the fleet service, with query
// and, unless body is nil, body as JSON, and returns the decoded answer. The
// request gets at most 30 s. An error answer is an *APIError; every failure on
// fleetctl's side is a *ClientError: unreachable when no answer arrived,
// untrusted-certificate when the server's certificate was refused (nothing was
// sent then), usage otherwise.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body any) (any, error) {
	return c.DoWithin(ctx, requestTimeout, method, path, query, body)
}

// DoWithin is Do with limit in place of the 30 s a request gets: for the
// request of a command that has the fleet service wait, which is answered
// only when the wait is over.
func (c *Client) DoWithin(ctx context.Context, limit time.Duration, method, path string, query url.Values, body any) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	u := strings.TrimRight(c.endpointURL, "/") + "/api/v1" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, newClientError(ErrorTypeUsage, fmt.Sprintf("failed to marshal request: %v", err), err)
		}
		bodyReader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bodyReader)
	if err != nil {
		return nil, newClientError(ErrorTypeUsage, fmt.Sprintf("invalid endpoint URL %s: %v", c.endpointURL, err), err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, c.transportError(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, c.transportError(err)
	}

	if resp.StatusCode >= 400 {
		return nil, decodeAPIError(resp.StatusCode, data)
	}
	var result any
	if len(data) > 0 {
		if err := json.Unmarshal(data, &result); err != nil {
			// The fleet service answered, and what it answered is its fault.
			return nil, &APIError{Code: resp.StatusCode, ErrorType: apierr.TypeFor(http.StatusInternalServerError),
				Message: fmt.Sprintf("the answer of %s is not JSON: %v", c.endpointURL, err)}
		}
	}
	return result, nil
}

// decodeAPIError turns an error answer into an *APIError: the envelope's code,
// message and error_type when the body is one, else the status and its text;
// an answer without an error_type gets the one its status maps to.
func decodeAPIError(status int, body []byte) *APIError {
	var env struct {
		Error struct {
			Code      int    `json:"code"`
			Message   string `json:"message"`
			ErrorType string `json:"error_type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error.Code != 0 {
		errorType := env.Error.ErrorType
		if errorType == "" {
			errorType = apierr.TypeFor(env.Error.Code)
		}
		return &APIError{Code: env.Error.Code, Message: env.Error.Message, ErrorType: errorType}
	}
	return &APIError{Code: status, Message: http.StatusText(status), ErrorType: apierr.TypeFor(status)}
}

// transportError is the error of a request that got no answer: untrusted-
// certificate, worded as apikit's client words it, when the server's
// certificate failed verification, else unreachable, naming the endpoint URL.
func (c *Client) transportError(err error) *ClientError {
	if reason, ok := certificateFailure(err); ok {
		return newClientError(ErrorTypeUntrustedCertificate,
			fmt.Sprintf("server certificate is not trusted: %s: %s", c.endpointURL, reason), err)
	}
	reason := err.Error()
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		reason = urlErr.Err.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		reason = "no answer in time"
	}
	return newClientError(ErrorTypeUnreachable,
		fmt.Sprintf("cannot reach the fleet service at %s: %s", c.endpointURL, reason), err)
}

// certificateFailure reports whether err is a failed verification of the
// server's certificate, and its reason.
func certificateFailure(err error) (string, bool) {
	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &verifyErr) {
		if verifyErr.Err != nil {
			return verifyErr.Err.Error(), true
		}
		return verifyErr.Error(), true
	}
	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthority) {
		return unknownAuthority.Error(), true
	}
	var hostname x509.HostnameError
	if errors.As(err, &hostname) {
		return hostname.Error(), true
	}
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) {
		return invalid.Error(), true
	}
	return "", false
}

// resolveCAFile returns the CA file setting as apikit resolves it: the flag
// --ca-file when given and non-empty, else FLEETCTL_CA_FILE, else ca_file of
// config.toml in FLEETCTL_CONFIG_DIR or $HOME/.fleetctl; "" when none is set.
func resolveCAFile(cmd *cobra.Command) (string, error) {
	if f := cmd.Flags().Lookup("ca-file"); f != nil && f.Changed && f.Value.String() != "" {
		return f.Value.String(), nil
	}
	prefix := strings.ToUpper(tokenPrefix)
	if v := os.Getenv(prefix + "_CA_FILE"); v != "" {
		return v, nil
	}
	dir := os.Getenv(prefix + "_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot determine home directory: %w", err)
		}
		dir = filepath.Join(home, "."+tokenPrefix)
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read config file: %w", err)
	}
	var cfg struct {
		CAFile string `toml:"ca_file"`
	}
	if _, err := toml.Decode(os.ExpandEnv(string(data)), &cfg); err != nil {
		return "", fmt.Errorf("config file is unparseable: %w", err)
	}
	return cfg.CAFile, nil
}

// trustingHTTPClient returns the HTTP client for endpointURL: one that trusts
// the system's authorities and, for an https endpoint with a CA file, the
// file's certificates too. Its TLS handshake has no bound of its own: the
// request's limit bounds it, as it bounds the rest of the request.
func trustingHTTPClient(endpointURL, caFile string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSHandshakeTimeout = 0
	if caFile == "" || !strings.HasPrefix(strings.ToLower(endpointURL), "https://") {
		return &http.Client{Transport: transport}, nil
	}
	data, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("cannot read CA file %s: %w", caFile, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("CA file %s contains no PEM certificate", caFile)
	}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.RootCAs = pool
	return &http.Client{Transport: transport}, nil
}
