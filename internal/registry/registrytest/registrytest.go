// Package registrytest is an upstream registry for tests of the registry
// front: a TLS server under a CA of its own that serves manifests and blobs
// by digest, can ask for a credential as registries do, and records what it
// was asked.
package registrytest

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/pki"
)

// The media types of what the tests store.
const (
	ManifestType = "application/vnd.oci.image.manifest.v1+json"
	IndexType    = "application/vnd.oci.image.index.v1+json"
)

// Credential is a user name and a password.
type Credential struct{ Username, Password string }

// Bearer makes a registry ask for a token of its realm, as registries with
// a token service do.
type Bearer struct {
	// Service is the service the challenge names and the realm requires.
	Service string
	// Credential is what the realm requires as Basic; none when nil.
	Credential *Credential
	// AccessToken makes the realm answer {"access_token": …} in place of
	// {"token": …}, and ExpiresIn is the answer's expires_in; none when 0.
	AccessToken bool
	ExpiresIn   int
	// NoScope leaves the scope out of the challenge.
	NoScope bool
}

// Options are what a registry is started with.
type Options struct {
	// Names are DNS names of the registry's certificate beside 127.0.0.1.
	Names []string
	// Basic makes the registry require this credential as Basic, and Bearer
	// a token of its realm. With neither it serves anyone.
	Basic  *Credential
	Bearer *Bearer
}

// Request is a request the registry received.
type Request struct {
	Method, Path, Query string
	// Authorization and Range are the headers, "" when the request had
	// none.
	Authorization, Range string
}

// Registry is a running test registry.
type Registry struct {
	// Host is the registry's address, 127.0.0.1:port, and URL the same with
	// the scheme.
	Host string
	URL  string
	// CA is the CA of the registry's certificate.
	CA *pki.KeyPair

	opts   Options
	server *httptest.Server

	mu        sync.Mutex
	manifests map[string]stored
	blobs     map[string][]byte
	responses map[string]http.HandlerFunc
	requests  []Request
	tokens    []Request
	// issued holds the scope of each token the realm gave out.
	issued map[string]string
}

type stored struct {
	mediaType string
	body      []byte
}

// Digest is the digest of content, sha256:<hex>.
func Digest(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int    `json:"size"`
}

// Manifest is an image manifest with the config and the layers of the
// digests given.
func Manifest(config string, layers ...string) []byte {
	m := struct {
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		Config        descriptor   `json:"config"`
		Layers        []descriptor `json:"layers"`
	}{2, ManifestType, descriptor{"application/vnd.oci.image.config.v1+json", config, 1}, []descriptor{}}
	for _, layer := range layers {
		m.Layers = append(m.Layers, descriptor{"application/vnd.oci.image.layer.v1.tar+gzip", layer, 1})
	}
	body, _ := json.Marshal(m)
	return body
}

// Index is an image index that lists the manifests of the digests given.
func Index(manifests ...string) []byte {
	m := struct {
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		Manifests     []descriptor `json:"manifests"`
	}{2, IndexType, []descriptor{}}
	for _, digest := range manifests {
		m.Manifests = append(m.Manifests, descriptor{ManifestType, digest, 1})
	}
	body, _ := json.Marshal(m)
	return body
}

// Start starts a registry on 127.0.0.1 that runs until the test ends.
func Start(t testing.TB, opts Options) *Registry {
	t.Helper()
	// The CA is older than now, so that a clock a test moved back still
	// finds it valid.
	ca, err := pki.NewCA(time.Now().Add(-24 * time.Hour))
	if err != nil {
		t.Fatalf("make the test registry's CA: %v", err)
	}
	cert, err := pki.NewServerCert(ca, time.Now(), opts.Names, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make the test registry's certificate: %v", err)
	}
	r := &Registry{CA: ca, opts: opts, manifests: map[string]stored{}, blobs: map[string][]byte{},
		responses: map[string]http.HandlerFunc{}, issued: map[string]string{}}
	r.server = httptest.NewUnstartedServer(http.HandlerFunc(r.serve))
	r.server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Cert.Raw}, PrivateKey: cert.Key}}}
	r.server.StartTLS()
	t.Cleanup(r.server.Close)
	r.URL = r.server.URL
	r.Host = strings.TrimPrefix(r.URL, "https://")
	return r
}

// CAPEM is the registry's CA certificate, PEM.
func (r *Registry) CAPEM() []byte { return r.CA.CertPEM() }

// AddManifest stores body as a manifest of the repository repo and returns
// its digest.
func (r *Registry) AddManifest(repo, mediaType string, body []byte) string {
	digest := Digest(body)
	r.AddManifestAs(repo, digest, mediaType, body)
	return digest
}

// AddManifestAs stores body under digest, which need not be its own.
func (r *Registry) AddManifestAs(repo, digest, mediaType string, body []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.manifests[repo+"@"+digest] = stored{mediaType, body}
}

// AddBlob stores content as a blob of the repository repo and returns its
// digest.
func (r *Registry) AddBlob(repo string, content []byte) string {
	digest := Digest(content)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blobs[repo+"@"+digest] = content
	return digest
}

// Respond makes h answer every request for the manifest or the blob digest
// of repo, after the registry's check of the credential; with nil the
// registry answers as it does without.
func (r *Registry) Respond(repo, digest string, h http.HandlerFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h == nil {
		delete(r.responses, repo+"@"+digest)
		return
	}
	r.responses[repo+"@"+digest] = h
}

// Status is a response of the status alone, with body as its body.
func Status(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// Requests are the requests under /v2/ the registry received, in order.
func (r *Registry) Requests() []Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Request(nil), r.requests...)
}

// RequestsFor are the requests whose path ends in suffix.
func (r *Registry) RequestsFor(suffix string) []Request {
	var found []Request
	for _, req := range r.Requests() {
		if strings.HasSuffix(req.Path, suffix) {
			found = append(found, req)
		}
	}
	return found
}

// BlobRequests are the requests for blobs.
func (r *Registry) BlobRequests() []Request {
	var found []Request
	for _, req := range r.Requests() {
		if strings.Contains(req.Path, "/blobs/") {
			found = append(found, req)
		}
	}
	return found
}

// TokenRequests are the requests the realm received, in order.
func (r *Registry) TokenRequests() []Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Request(nil), r.tokens...)
}

func basicOf(c *Credential) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(c.Username+":"+c.Password))
}

func (r *Registry) serve(w http.ResponseWriter, req *http.Request) {
	seen := Request{req.Method, req.URL.Path, req.URL.RawQuery, req.Header.Get("Authorization"), req.Header.Get("Range")}
	if req.URL.Path == "/token" {
		r.mu.Lock()
		r.tokens = append(r.tokens, seen)
		r.mu.Unlock()
		r.serveToken(w, req)
		return
	}
	r.mu.Lock()
	r.requests = append(r.requests, seen)
	r.mu.Unlock()

	rest, ok := strings.CutPrefix(req.URL.Path, "/v2/")
	if !ok {
		http.NotFound(w, req)
		return
	}
	var repo, kind, digest string
	for _, k := range []string{"manifests", "blobs"} {
		if i := strings.LastIndex(rest, "/"+k+"/"); i > 0 {
			repo, kind, digest = rest[:i], k, rest[i+len(k)+2:]
		}
	}
	if !r.authorized(w, req, repo) {
		return
	}
	r.mu.Lock()
	respond := r.responses[repo+"@"+digest]
	manifest, isManifest := r.manifests[repo+"@"+digest]
	blob, isBlob := r.blobs[repo+"@"+digest]
	r.mu.Unlock()
	switch {
	case respond != nil:
		respond(w, req)
	case kind == "manifests" && isManifest:
		w.Header().Set("Content-Type", manifest.mediaType)
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Content-Length", fmt.Sprint(len(manifest.body)))
		if req.Method != http.MethodHead {
			_, _ = w.Write(manifest.body)
		}
	case kind == "blobs" && isBlob:
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Docker-Content-Digest", digest)
		http.ServeContent(w, req, "", time.Time{}, bytes.NewReader(blob))
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errors":[{"code":"NAME_UNKNOWN","message":"the test registry does not hold it"}]}`))
	}
}

// authorized says whether the request shows what the registry requires for
// repo, and answers 401 with the challenge when it does not.
func (r *Registry) authorized(w http.ResponseWriter, req *http.Request, repo string) bool {
	header := req.Header.Get("Authorization")
	switch {
	case r.opts.Basic != nil:
		if header == basicOf(r.opts.Basic) {
			return true
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="test registry"`)
	case r.opts.Bearer != nil:
		scope := "repository:" + repo + ":pull"
		r.mu.Lock()
		granted := r.issued[strings.TrimPrefix(header, "Bearer ")]
		r.mu.Unlock()
		if strings.HasPrefix(header, "Bearer ") && granted == scope {
			return true
		}
		challenge := fmt.Sprintf(`Bearer realm="%s/token",service="%s"`, r.URL, r.opts.Bearer.Service)
		if !r.opts.Bearer.NoScope {
			challenge += fmt.Sprintf(`,scope="%s"`, scope)
		}
		w.Header().Set("WWW-Authenticate", challenge)
	default:
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"errors":[{"code":"UNAUTHORIZED","message":"the test registry wants a credential"}]}`))
	return false
}

// serveToken is the realm of a registry with Bearer.
func (r *Registry) serveToken(w http.ResponseWriter, req *http.Request) {
	b := r.opts.Bearer
	if b == nil {
		http.NotFound(w, req)
		return
	}
	if b.Credential != nil && req.Header.Get("Authorization") != basicOf(b.Credential) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	query := req.URL.Query()
	scope := query.Get("scope")
	if query.Get("service") != b.Service || !strings.HasPrefix(scope, "repository:") || !strings.HasSuffix(scope, ":pull") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	token := fmt.Sprintf("test-token-%d", len(r.issued)+1)
	r.issued[token] = scope
	r.mu.Unlock()
	answer := map[string]any{}
	if b.AccessToken {
		answer["access_token"] = token
	} else {
		answer["token"] = token
	}
	if b.ExpiresIn > 0 {
		answer["expires_in"] = b.ExpiresIn
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// announce writes the header of a blob of size bytes whose body follows
// piece by piece.
func announce(w http.ResponseWriter, size int) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprint(size))
	w.WriteHeader(http.StatusOK)
}

// flush sends what was written so far.
func flush(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() }

// Slowly answers with content in pieces of chunk bytes, pause apart.
func Slowly(content []byte, chunk int, pause time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		announce(w, len(content))
		for sent := 0; sent < len(content); sent += chunk {
			if _, err := w.Write(content[sent:min(sent+chunk, len(content))]); err != nil {
				return
			}
			flush(w)
			select {
			case <-r.Context().Done():
				return
			case <-time.After(pause):
			}
		}
	}
}

// Until answers with the first half of content, waits until release is
// closed or the client is gone, and sends the rest.
func Until(release <-chan struct{}, content []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		announce(w, len(content))
		_, _ = w.Write(content[:len(content)/2])
		flush(w)
		select {
		case <-r.Context().Done():
			return
		case <-release:
		}
		_, _ = w.Write(content[len(content)/2:])
	}
}

// StallAfter answers with the first sent bytes of content and then sends
// nothing more, until the client is gone.
func StallAfter(content []byte, sent int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		announce(w, len(content))
		_, _ = w.Write(content[:sent])
		flush(w)
		<-r.Context().Done()
	}
}

// BreakAfter answers with the first sent bytes of content and then closes
// the connection.
func BreakAfter(content []byte, sent int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		announce(w, len(content))
		_, _ = w.Write(content[:sent])
		flush(w)
		panic(http.ErrAbortHandler)
	}
}

// RedirectTo answers with a 307 to target.
func RedirectTo(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	}
}

// Pattern answers with size bytes that Fill makes, without holding them.
func Pattern(size int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		announce(w, size)
		buf := make([]byte, 64<<10)
		for sent := 0; sent < size; sent += len(buf) {
			n := min(len(buf), size-sent)
			Fill(buf[:n], sent)
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
		}
	}
}

// Fill writes to buf the bytes of Pattern from offset on.
func Fill(buf []byte, offset int) {
	for i := range buf {
		buf[i] = byte((offset + i) * 31 >> 3)
	}
}
