package registry

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"github.com/rhadp/fleetctl/internal/catalog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/pki"
)

// CredentialLifetime is how long a pull credential is accepted after it was
// issued.
const CredentialLifetime = 24 * time.Hour

// Why a request is not served, as the log and the credential endpoint's
// answers name it.
const (
	reasonNotReady      = "not-ready"
	reasonBusy          = "busy"
	reasonUnsupported   = "unsupported"
	reasonNoCredential  = "no-credential"
	reasonBadCredential = "bad-credential"
	reasonExpired       = "expired"
	reasonNotEnrolled   = "not-enrolled"
)

// challenge is the WWW-Authenticate of every 401 of the registry endpoint.
const challenge = `Basic realm="fleetreg"`

// password is the password of the pull credential of did that expires at
// expiry, in Unix seconds: the expiry as 8 bytes, big-endian, then the
// HMAC-SHA256 under the signing key of the DID, a zero byte and those 8
// bytes, in unpadded URL-safe base64. Nothing is stored for a credential:
// every front with the same key makes and accepts the same one.
func (f *Front) password(did string, expiry int64) string {
	expiry8 := binary.BigEndian.AppendUint64(nil, uint64(expiry))
	return base64.RawURLEncoding.EncodeToString(f.mac(did, expiry8, expiry8))
}

// mac appends to to the HMAC over did, a zero byte and expiry8.
func (f *Front) mac(did string, expiry8, to []byte) []byte {
	mac := hmac.New(sha256.New, f.signingKey)
	mac.Write([]byte(did))
	mac.Write([]byte{0})
	mac.Write(expiry8)
	return mac.Sum(to)
}

// authenticate reads the pull credential of a registry request. It returns
// the user name when that is a DID, and why the request is refused, "" when
// it is not: the header is missing, is no Basic credential the signing key
// made for the user name, has expired, or is of a device the list does not
// name, in this order.
func (f *Front) authenticate(r *http.Request) (did, reason string) {
	header := r.Header.Get("Authorization")
	if header == "" {
		return "", reasonNoCredential
	}
	username, password, ok := r.BasicAuth()
	if !ok {
		return "", reasonBadCredential
	}
	if catalog.ValidDID(username) {
		did = username
	}
	raw, err := base64.RawURLEncoding.DecodeString(password)
	if err != nil || len(raw) != 8+sha256.Size {
		return did, reasonBadCredential
	}
	// In constant time: how long the comparison takes says nothing of the
	// password that would be right.
	if !hmac.Equal(raw[8:], f.mac(username, raw[:8], nil)) {
		return did, reasonBadCredential
	}
	if expiry := binary.BigEndian.Uint64(raw[:8]); uint64(f.now().Unix()) >= expiry {
		return did, reasonExpired
	}
	if !f.data.enrolled(username) {
		return did, reasonNotEnrolled
	}
	return username, ""
}

// clientCAs are the CA certificates a device's certificate may be under: the
// CAs of the CA file as it is now, and those of the list last read.
func (f *Front) clientCAs() *x509.CertPool {
	roots := x509.NewCertPool()
	file, err := pki.ReadCertificates(f.opts.CAFile)
	if err != nil {
		// The CAs of the list still count.
		f.log.write(entry{Level: levelError, Event: "ca-unreadable", Error: err.Error()})
	}
	for _, ca := range append(file, f.data.trusted()...) {
		roots.AddCert(ca)
	}
	return roots
}

// writeCredentialError answers a request of the credential endpoint with
// status and the reason.
func writeCredentialError(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, struct {
		Error string `json:"error"`
	}{reason})
}

// writeJSON answers with status and body as JSON.
func writeJSON(w http.ResponseWriter, status int, body any) {
	encoded, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

// serveCredential answers the credential endpoint: POST /credential gives
// the device whose certificate the client shows a pull credential.
func (f *Front) serveCredential(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path != "/credential":
		writeCredentialError(w, http.StatusNotFound, reasonUnsupported)
		return
	case r.Method != http.MethodPost:
		w.Header().Set("Allow", http.MethodPost)
		writeCredentialError(w, http.StatusMethodNotAllowed, reasonUnsupported)
		return
	}
	refuse := func(status int, did, reason string) {
		f.log.write(entry{Level: levelWarn, Event: "credential", Status: status, DID: did, Reason: reason})
		writeCredentialError(w, status, reason)
	}
	if !f.data.ready() {
		w.Header().Set("Retry-After", retryAfter)
		refuse(http.StatusServiceUnavailable, "", reasonNotReady)
		return
	}
	now := f.now()
	// The certificate is verified here and not in the handshake, which
	// could not tell the client why it is refused.
	commonName, reason := broker.VerifyClient(*r.TLS, f.clientCAs(), now)
	did := ""
	if catalog.ValidDID(commonName) {
		did = commonName
	}
	if reason == "" && !f.data.enrolled(commonName) {
		reason = reasonNotEnrolled
	}
	if reason != "" {
		refuse(http.StatusUnauthorized, did, reason)
		return
	}
	expiry := now.Add(CredentialLifetime).Unix()
	f.log.write(entry{Level: levelInfo, Event: "credential", Status: http.StatusOK, DID: did})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, struct {
		Username  string `json:"username"`
		Password  string `json:"password"`
		ExpiresAt string `json:"expires_at"`
	}{did, f.password(did, expiry), time.Unix(expiry, 0).UTC().Format(time.RFC3339)})
}

// The kinds of a request under /v2/, as the log names them.
const (
	kindPing     = "ping"
	kindManifest = "manifest"
	kindBlob     = "blob"
	kindOther    = "other"
)

// v2Request is what a request under /v2/ asks for.
type v2Request struct {
	kind string
	// name is the repository as the path names it, the image's path alone,
	// and reference what follows manifests/ or blobs/.
	name, reference string
	// upstream is the repository, <upstream host>/<path>, that the device's
	// image set resolved name to, "" until it did.
	upstream string
}

// parseV2 reads what a request under /v2/ asks for. Everything that is no
// GET or HEAD of /v2/, of a manifest or of a blob is of the kind other.
func parseV2(method, path string) v2Request {
	if method != http.MethodGet && method != http.MethodHead {
		return v2Request{kind: kindOther}
	}
	rest := strings.TrimPrefix(path, "/v2")
	if rest == "" || rest == "/" {
		return v2Request{kind: kindPing}
	}
	rest = strings.TrimPrefix(rest, "/")
	for _, part := range []struct{ kind, separator string }{{kindManifest, "/manifests/"}, {kindBlob, "/blobs/"}} {
		if i := strings.LastIndex(rest, part.separator); i > 0 {
			if reference := rest[i+len(part.separator):]; reference != "" && !strings.Contains(reference, "/") {
				return v2Request{kind: part.kind, name: rest[:i], reference: reference}
			}
		}
	}
	return v2Request{kind: kindOther}
}

// answer is how a request under /v2/ ended, for its log line.
type answer struct {
	status int
	did    string
	// reason is why the request was not served, and detail what an upstream
	// failure was.
	reason, detail string
}

// logRequest writes the line of a request under /v2/. It never holds the
// credential.
func (f *Front) logRequest(req v2Request, a answer) {
	level := levelInfo
	// A device that hangs up is not something to look into.
	if a.status >= 400 && a.reason != reasonDeviceGone {
		level = levelWarn
	}
	f.log.write(entry{Level: level, Event: "request", Kind: req.kind, Status: a.status, DID: a.did,
		Repository: cmp.Or(req.upstream, req.name), Digest: req.reference, Reason: a.reason, Detail: a.detail})
}

// fail answers a request under /v2/ of the device did with the failure, and
// logs it.
func (f *Front) fail(w http.ResponseWriter, req v2Request, did string, failed *failure) {
	if failed.unanswered {
		f.logRequest(req, answer{status: failed.status, did: did, reason: failed.reason})
		panic(http.ErrAbortHandler)
	}
	switch failed.status {
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", challenge)
	case http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", retryAfter)
	case http.StatusTooManyRequests:
		if failed.retryAfter != "" {
			w.Header().Set("Retry-After", failed.retryAfter)
		}
	case http.StatusMethodNotAllowed:
		w.Header().Set("Allow", "GET, HEAD")
	}
	writeError(w, failed.status, failed.code, failed.message)
	f.logRequest(req, answer{status: failed.status, did: did, reason: failed.reason, detail: failed.detail})
}

// serveV2 answers a request under /v2/: whether the front is ready, then
// whose credential the request carries, then what it asks for.
func (f *Front) serveV2(w http.ResponseWriter, r *http.Request) {
	req := parseV2(r.Method, r.URL.Path)
	// The limit comes first of all: a front that is busy looks at nothing.
	defer f.inProgress.Add(-1)
	if f.inProgress.Add(1) > f.maxRequests {
		f.fail(w, req, "", &failure{status: http.StatusServiceUnavailable, code: codeUnavailable, reason: reasonBusy,
			message: "the front has as many requests in progress as it takes"})
		return
	}
	if !f.data.ready() {
		f.fail(w, req, "", &failure{status: http.StatusServiceUnavailable, code: codeUnavailable, reason: reasonNotReady,
			message: "the list of enrolled devices was not read yet"})
		return
	}
	did, reason := f.authenticate(r)
	if reason != "" {
		message := "the pull credential is not accepted: " + reason
		if reason == reasonNoCredential {
			message = "a pull credential is needed"
		}
		f.fail(w, req, did, &failure{status: http.StatusUnauthorized, code: codeUnauthorized, reason: reason, message: message})
		return
	}
	// The request ends when its device leaves the list or the front stops.
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	defer f.requests.add(did, cancel)()
	r = r.WithContext(ctx)
	// A list that came between the check above and here did not end it.
	if !f.data.enrolled(did) {
		f.fail(w, req, did, notEnrolled())
		return
	}
	switch req.kind {
	case kindPing:
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("{}"))
		}
		f.logRequest(req, answer{status: http.StatusOK, did: did})
	case kindManifest:
		f.serveManifest(w, r, req, did)
	case kindBlob:
		f.serveBlob(w, r, req, did)
	default:
		// Devices pull, and nothing else: no push, no tag list, no catalog.
		f.fail(w, req, did, &failure{status: http.StatusMethodNotAllowed, code: codeUnsupported, reason: reasonUnsupported,
			message: "the front serves pulls of manifests and blobs alone"})
	}
}

// notEnrolled is the refusal of a device the list does not name.
func notEnrolled() *failure {
	return &failure{status: http.StatusUnauthorized, code: codeUnauthorized, reason: reasonNotEnrolled,
		message: "the pull credential is not accepted: " + reasonNotEnrolled}
}
