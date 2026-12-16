package registry

import (
	"container/list"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/rhadp/fleetctl/internal/catalog"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultUpstreamHeaderTimeout is how long the front waits for an
	// upstream's response header.
	DefaultUpstreamHeaderTimeout = 30 * time.Second
	// upstreamConnectTimeout bounds one attempt to connect to an upstream.
	upstreamConnectTimeout = 30 * time.Second
	// MaxManifest is the largest manifest the front passes on, in bytes.
	MaxManifest = 4 << 20
	// maxRedirects is how many redirects of an upstream the front follows.
	maxRedirects = 5
	// maxManifests is how many verified manifests the front keeps in
	// memory.
	maxManifests = 1000
	// maxManifestBytes is how many bytes of manifests it keeps at most,
	// whatever their number.
	maxManifestBytes = 64 << 20
	// maxTokenAnswer bounds the answer of a token realm, in bytes.
	maxTokenAnswer = 1 << 20
	// defaultTokenLifetime is how long a token counts whose realm named no
	// expires_in, and tokenMargin how long before its end the front stops
	// using one, in seconds.
	defaultTokenLifetime = 60
	tokenMargin          = 10
)

// The media types the front asks an upstream for.
const manifestAccept = "application/vnd.oci.image.manifest.v1+json, application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json"

// More error codes of the registry endpoint, and the reasons of the
// refusals that have to do with an image or the upstream.
const (
	codeDenied          = "DENIED"
	codeUpstream        = "UPSTREAM"
	codeManifestUnknown = "MANIFEST_UNKNOWN"
	codeBlobUnknown     = "BLOB_UNKNOWN"
	codeRangeInvalid    = "RANGE_INVALID"
	codeTooManyRequests = "TOOMANYREQUESTS"

	reasonTag            = "tag"
	reasonNotInState     = "not-in-desired-state"
	reasonNotFound       = "not-found"
	reasonDigestMismatch = "digest-mismatch"
	reasonTooLarge       = "manifest-too-large"
	reasonRateLimited    = "rate-limited"
	reasonRange          = "range"
	reasonUpstream       = "upstream"
	reasonDeviceGone     = "device-gone"
	reasonStopping       = "stopping"

	detailTimeout   = "timeout"
	detailConnect   = "connect"
	detailRedirects = "redirects"
	detailBroken    = "broken"
	detailStalled   = "stalled"
)

// statusDeviceGone is the status in the log line of a request whose device
// closed its connection before the answer; no device sees it.
const statusDeviceGone = 499

// errRedirects ends a request whose upstream redirects once more than the
// front follows.
var errRedirects = errors.New("the upstream redirects more than 5 times")

// failure is why a request under /v2/ is not served: the answer's status
// and error, and what its log line says.
type failure struct {
	status        int
	code, message string
	// reason and detail are those of the log line; detail is set with the
	// reason upstream alone.
	reason, detail string
	// retryAfter is the Retry-After of an upstream's 429, "" when it sent
	// none.
	retryAfter string
	// unanswered is set when nobody is there to read an answer: the request
	// is logged and its connection closed.
	unanswered bool
}

// upstreamFailed is the failure of an upstream that did not answer as the
// front can pass on; detail is its status, or what went wrong. Nothing the
// upstream said is in the message.
func upstreamFailed(detail string) *failure {
	return &failure{status: http.StatusBadGateway, code: codeUpstream, reason: reasonUpstream, detail: detail,
		message: "the upstream registry did not serve the request (upstream: " + detail + ")"}
}

// ended is the failure of a request that ended while an upstream was asked
// through no fault of the upstream: its device left the list or closed its
// connection, or the front is stopping. It is nil for a request that is
// still its device's.
func ended(ctx context.Context) *failure {
	switch cause := context.Cause(ctx); {
	case cause == nil:
		return nil
	case errors.Is(cause, errLeft):
		return notEnrolled()
	case errors.Is(cause, errClosing):
		return &failure{status: http.StatusServiceUnavailable, reason: reasonStopping, unanswered: true}
	default:
		return &failure{status: statusDeviceGone, reason: reasonDeviceGone, unanswered: true}
	}
}

// readFailed is the failure of an upstream's answer that could not be read
// to its end.
func readFailed(ctx context.Context) *failure {
	if failed := ended(ctx); failed != nil {
		return failed
	}
	return upstreamFailed(detailBroken)
}

// transportFailed is the failure of a request to an upstream that got no
// response.
func transportFailed(ctx context.Context, err error) *failure {
	var dial *net.OpError
	var timeout net.Error
	if failed := ended(ctx); failed != nil {
		return failed
	}
	switch {
	case errors.Is(err, errRedirects):
		return upstreamFailed(detailRedirects)
	case errors.As(err, &dial) && dial.Op == "dial":
		return upstreamFailed(detailConnect)
	case errors.As(err, &timeout) && timeout.Timeout():
		return upstreamFailed(detailTimeout)
	default:
		return upstreamFailed(detailConnect)
	}
}

// statusFailed is the failure of an upstream's answer that is not the one
// asked for: a 429 is passed on, everything else is the upstream's failure.
// What is absent, a 404, is the caller's to name.
func statusFailed(resp *http.Response) *failure {
	if resp.StatusCode == http.StatusTooManyRequests {
		return &failure{status: http.StatusTooManyRequests, code: codeTooManyRequests, reason: reasonRateLimited,
			message: "the upstream registry limits the rate of requests", retryAfter: resp.Header.Get("Retry-After")}
	}
	return upstreamFailed(strconv.Itoa(resp.StatusCode))
}

// bearerToken is a token of an upstream's realm and when the front stops
// using it.
type bearerToken struct {
	token string
	until time.Time
}

// upstream fetches from the upstream registries, with the credentials the
// front holds for them.
type upstream struct {
	client      *http.Client
	credentials map[string]upstreamCredential
	now         func() time.Time

	mu sync.Mutex
	// tokens holds the token of each upstream host and repository path
	// whose realm gave one.
	tokens map[string]bearerToken
}

// newUpstream makes the client of the upstream registries: their
// certificates are verified under the system's CAs and cas.
func newUpstream(opts Options, cas []*x509.Certificate, credentials map[string]upstreamCredential, now func() time.Time) *upstream {
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	for _, ca := range cas {
		roots.AddCert(ca)
	}
	headerTimeout := opts.UpstreamHeaderTimeout
	if headerTimeout <= 0 {
		headerTimeout = DefaultUpstreamHeaderTimeout
	}
	dialer := &net.Dialer{Timeout: upstreamConnectTimeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: func(r *http.Request) (*url.URL, error) {
			if _, mapped := opts.UpstreamDial[r.URL.Hostname()]; mapped {
				return nil, nil
			}
			return http.ProxyFromEnvironment(r)
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if host, _, err := net.SplitHostPort(addr); err == nil {
				if to, mapped := opts.UpstreamDial[host]; mapped {
					addr = to
				}
			}
			return dialer.DialContext(ctx, network, addr)
		},
		TLSClientConfig:       &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   upstreamConnectTimeout,
		ResponseHeaderTimeout: headerTimeout,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		// The bytes are passed on as the upstream sends them.
		DisableCompression: true,
	}
	return &upstream{
		credentials: credentials, now: now, tokens: map[string]bearerToken{},
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(r *http.Request, via []*http.Request) error {
				// A registry sends the front to its store over TLS, never to
				// a server without it.
				if len(via) > maxRedirects || r.URL.Scheme != "https" {
					return errRedirects
				}
				// What the front shows the upstream it shows no other
				// server, such as the store a registry redirects a blob to.
				if r.URL.Host != via[0].URL.Host || r.URL.Scheme != via[0].URL.Scheme {
					r.Header.Del("Authorization")
				}
				return nil
			},
		},
	}
}

// close ends the connections the client keeps.
func (u *upstream) close() { u.client.CloseIdleConnections() }

// registryHost is the host the registry of the upstream host host is
// reached at.
func registryHost(host string) string {
	if host == "docker.io" {
		return "registry-1.docker.io"
	}
	return host
}

// token is the Authorization of the token held for key, "" when none is.
func (u *upstream) token(key string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	held, ok := u.tokens[key]
	if !ok {
		return ""
	}
	if !u.now().Before(held.until) {
		delete(u.tokens, key)
		return ""
	}
	return "Bearer " + held.token
}

// send sends one request to an upstream. The header is the caller's, and
// authorization what the upstream is shown, "" for nothing.
func (u *upstream) send(ctx context.Context, method, target string, header http.Header, authorization string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, err
	}
	for name, values := range header {
		req.Header[name] = values
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	return u.client.Do(req)
}

// discard reads what is left of a response the front does not pass on, so
// that its connection can be used again, and closes it.
func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// fetch sends method for rest ("manifests/<digest>" or "blobs/<digest>") of
// the repository path at the upstream host: with the token held for the
// repository when there is one, else without a credential, and once more
// with what the upstream's 401 asks for. The response is the caller's to
// close; a 401 to the front's credential is a failure.
func (u *upstream) fetch(ctx context.Context, method, host, path, rest string, header http.Header) (*http.Response, *failure) {
	target := "https://" + registryHost(host) + "/v2/" + path + "/" + rest
	key := host + "\x00" + path
	resp, err := u.send(ctx, method, target, header, u.token(key))
	if err != nil {
		return nil, transportFailed(ctx, err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	challenges := resp.Header.Values("WWW-Authenticate")
	discard(resp)
	u.mu.Lock()
	delete(u.tokens, key)
	u.mu.Unlock()
	authorization, failed := u.answer(ctx, host, path, key, challenges)
	if failed != nil {
		return nil, failed
	}
	if resp, err = u.send(ctx, method, target, header, authorization); err != nil {
		return nil, transportFailed(ctx, err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		discard(resp)
		return nil, upstreamFailed("401")
	}
	return resp, nil
}

// answer is the Authorization an upstream's 401 asks for: the credential
// of the file for a Basic challenge, a token of the realm for a Bearer one.
func (u *upstream) answer(ctx context.Context, host, path, key string, challenges []string) (string, *failure) {
	credential, held := u.credentials[host]
	basic := ""
	if held {
		probe := http.Request{Header: http.Header{}}
		probe.SetBasicAuth(credential.Username, credential.Password)
		basic = probe.Header.Get("Authorization")
	}
	for _, challenge := range challenges {
		scheme, params := parseChallenge(challenge)
		switch scheme {
		case "basic":
			if !held {
				continue
			}
			return basic, nil
		case "bearer":
			return u.askRealm(ctx, path, key, params, basic)
		}
	}
	// A challenge the front cannot answer, or no credential for the host.
	return "", upstreamFailed("401")
}

// askRealm gets a token of the realm a Bearer challenge names, showing it
// the credential basic unless that is "", and keeps the token for the
// repository.
func (u *upstream) askRealm(ctx context.Context, path, key string, params map[string]string, basic string) (string, *failure) {
	realm, err := url.Parse(params["realm"])
	// The credential is shown to no realm that is not reached over TLS.
	if err != nil || realm.Scheme != "https" || realm.Host == "" {
		return "", upstreamFailed(detailConnect)
	}
	query := realm.Query()
	if service := params["service"]; service != "" {
		query.Set("service", service)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + path + ":pull"
	}
	query.Set("scope", scope)
	realm.RawQuery = query.Encode()

	asked := u.now()
	resp, err := u.send(ctx, http.MethodGet, realm.String(), nil, basic)
	if err != nil {
		return "", transportFailed(ctx, err)
	}
	defer discard(resp)
	if resp.StatusCode != http.StatusOK {
		return "", upstreamFailed(strconv.Itoa(resp.StatusCode))
	}
	var answer struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenAnswer))
	if err != nil {
		return "", readFailed(ctx)
	}
	if json.Unmarshal(body, &answer) != nil {
		return "", upstreamFailed(strconv.Itoa(resp.StatusCode))
	}
	token := answer.Token
	if token == "" {
		token = answer.AccessToken
	}
	if token == "" {
		return "", upstreamFailed(strconv.Itoa(resp.StatusCode))
	}
	lifetime := answer.ExpiresIn
	if lifetime <= 0 {
		lifetime = defaultTokenLifetime
	}
	if lifetime > tokenMargin {
		u.mu.Lock()
		u.tokens[key] = bearerToken{token, asked.Add(time.Duration(lifetime-tokenMargin) * time.Second)}
		u.mu.Unlock()
	}
	return "Bearer " + token, nil
}

// parseChallenge reads one WWW-Authenticate value: its scheme, in lower
// case, and its parameters.
func parseChallenge(value string) (scheme string, params map[string]string) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(value), " ")
	params = map[string]string{}
	for rest = strings.TrimSpace(rest); rest != ""; {
		name, after, ok := strings.Cut(rest, "=")
		if !ok {
			break
		}
		name = strings.ToLower(strings.Trim(name, " ,"))
		var val string
		if strings.HasPrefix(after, `"`) {
			end := strings.Index(after[1:], `"`)
			if end < 0 {
				break
			}
			val, rest = after[1:1+end], after[end+2:]
		} else {
			val, rest, _ = strings.Cut(after, ",")
		}
		params[name] = strings.TrimSpace(val)
		rest = strings.TrimLeft(rest, " ,")
	}
	return strings.ToLower(scheme), params
}

// manifest is a manifest whose bytes hash to its digest.
type manifest struct {
	mediaType string
	body      []byte
	// lists are the digests an index lists in manifests, and blobs the
	// digests of an image manifest's config and layers.
	lists, blobs []string
}

// readManifest reads what a verified manifest names.
func readManifest(mediaType string, body []byte) *manifest {
	m := &manifest{mediaType: mediaType, body: body}
	var read struct {
		MediaType string `json:"mediaType"`
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	// A manifest the front cannot read names nothing; its bytes are still
	// the ones asked for.
	if json.Unmarshal(body, &read) != nil {
		return m
	}
	if m.mediaType == "" {
		m.mediaType = read.MediaType
	}
	// What is no SHA-256 digest names nothing the front serves or asks an
	// upstream for.
	for _, listed := range read.Manifests {
		if catalog.ValidDigest(listed.Digest) {
			m.lists = append(m.lists, listed.Digest)
		}
	}
	if catalog.ValidDigest(read.Config.Digest) {
		m.blobs = append(m.blobs, read.Config.Digest)
	}
	for _, layer := range read.Layers {
		if catalog.ValidDigest(layer.Digest) {
			m.blobs = append(m.blobs, layer.Digest)
		}
	}
	return m
}

// fetchManifest gets the manifest digest of the repository path from the
// upstream host and verifies it: none of its bytes is used when they are
// too many or do not hash to the digest.
func (u *upstream) fetchManifest(ctx context.Context, host, path, digest string) (*manifest, *failure) {
	resp, failed := u.fetch(ctx, http.MethodGet, host, path, "manifests/"+digest, http.Header{"Accept": {manifestAccept}})
	if failed != nil {
		return nil, failed
	}
	defer discard(resp)
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, &failure{status: http.StatusNotFound, code: codeManifestUnknown, reason: reasonNotFound,
			message: "the upstream registry does not have the manifest"}
	default:
		return nil, statusFailed(resp)
	}
	tooLarge := &failure{status: http.StatusBadGateway, code: codeUpstream, reason: reasonTooLarge,
		message: "the upstream registry's manifest is larger than 4 MiB (manifest-too-large)"}
	if resp.ContentLength > MaxManifest {
		return nil, tooLarge
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxManifest+1))
	if err != nil {
		return nil, readFailed(ctx)
	}
	if len(body) > MaxManifest {
		return nil, tooLarge
	}
	if sum := sha256.Sum256(body); "sha256:"+hex.EncodeToString(sum[:]) != digest {
		return nil, &failure{status: http.StatusBadGateway, code: codeUpstream, reason: reasonDigestMismatch,
			message: "the upstream registry's manifest is not the one asked for (digest-mismatch)"}
	}
	return readManifest(resp.Header.Get("Content-Type"), body), nil
}

// manifestCache keeps verified manifests by upstream host, path and digest,
// the least recently used first out: at most max of them, and at most
// maxBytes of their bodies together, so that manifests near their largest
// size do not fill the front's memory. A manifest is the same for every
// device: whether a device may have it is decided for each request.
type manifestCache struct {
	mu       sync.Mutex
	max      int
	maxBytes int
	bytes    int
	order    *list.List
	held     map[string]*list.Element
}

type cached struct {
	key      string
	manifest *manifest
}

func newManifestCache(max, maxBytes int) *manifestCache {
	return &manifestCache{max: max, maxBytes: maxBytes, order: list.New(), held: map[string]*list.Element{}}
}

// get returns the manifest held under key.
func (c *manifestCache) get(key string) (*manifest, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.held[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(element)
	return element.Value.(*cached).manifest, true
}

// put keeps m under key, and lets go of the manifests used longest ago
// until what is kept is within both limits.
func (c *manifestCache) put(key string, m *manifest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.held[key]; ok {
		c.bytes += len(m.body) - len(element.Value.(*cached).manifest.body)
		element.Value.(*cached).manifest = m
		c.order.MoveToFront(element)
	} else {
		c.held[key] = c.order.PushFront(&cached{key, m})
		c.bytes += len(m.body)
	}
	for c.order.Len() > c.max || (c.bytes > c.maxBytes && c.order.Len() > 0) {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.held, last.Value.(*cached).key)
		c.bytes -= len(last.Value.(*cached).manifest.body)
	}
}

// copyBuffers are the buffers blobs are passed on through: a blob is never
// held, whatever its size.
var copyBuffers = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// passOn copies the blob body to the device, and ends the request to the
// upstream through stop when that sends nothing for as long as idle. A
// device that takes nothing for as long as idle is given up as well, and at
// once when the request is ended: a device that does not read holds no
// request open. It returns whether every byte was passed on, and for a
// transfer the front or the upstream ended, why, as the log names it.
func passOn(ctx context.Context, stop context.CancelCauseFunc, w http.ResponseWriter, body io.Reader, idle time.Duration) (complete bool, reason, detail string) {
	buf := copyBuffers.Get().(*[]byte)
	defer copyBuffers.Put(buf)
	out := http.NewResponseController(w)
	// Ending the request ends a write the device does not take, too.
	ended := context.AfterFunc(ctx, func() { _ = out.SetWriteDeadline(time.Now()) })
	defer ended()
	quiet := time.AfterFunc(idle, func() { stop(errStalled) })
	defer quiet.Stop()
	for {
		n, err := body.Read(*buf)
		if n > 0 {
			// The upstream is not what stands still while the device is
			// written to.
			quiet.Stop()
			if ctx.Err() == nil {
				_ = out.SetWriteDeadline(time.Now().Add(idle))
			}
			_, failed := w.Write((*buf)[:n])
			if failed == nil {
				failed = out.Flush()
			}
			if failed != nil {
				if errors.Is(context.Cause(ctx), errLeft) {
					return false, reasonNotEnrolled, ""
				}
				// The device is gone, or takes nothing.
				return false, "", ""
			}
			quiet.Reset(idle)
		}
		switch cause := context.Cause(ctx); {
		case err == nil:
		case err == io.EOF:
			// The connection serves the device's next request without a
			// limit of this one.
			_ = out.SetWriteDeadline(time.Time{})
			return true, "", ""
		case errors.Is(cause, errStalled):
			return false, reasonUpstream, detailStalled
		case errors.Is(cause, errLeft):
			return false, reasonNotEnrolled, ""
		case cause != nil:
			// The device is gone, or the front is stopping.
			return false, "", ""
		default:
			return false, reasonUpstream, detailBroken
		}
	}
}
