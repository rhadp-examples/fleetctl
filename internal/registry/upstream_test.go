package registry_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/registry"
	"github.com/rhadp/fleetctl/internal/registry/registrytest"
)

// The credential the tests' front holds for an upstream, and its form in a
// request.
var upstreamCredential = registrytest.Credential{Username: "front", Password: "upstream-pass-7391"}

func basicHeader(c registrytest.Credential) string {
	return basic(c.Username, c.Password).Get("Authorization")
}

func TestFetchesAManifestWithTheCredentialTheUpstreamAsksFor(t *testing.T) {
	want := basicHeader(upstreamCredential)
	for _, tc := range []struct {
		name string
		opts registrytest.Options
		// realm says that the credential goes to the realm, registry that
		// it goes to the registry; neither means that nobody is shown it.
		realm, registry bool
	}{
		{"a registry that asks for Basic", registrytest.Options{Basic: &upstreamCredential}, false, true},
		{"a registry that asks for a token of its realm", registrytest.Options{Bearer: &registrytest.Bearer{Service: "registry.test", Credential: &upstreamCredential, ExpiresIn: 300}}, true, false},
		{"a realm that answers an access_token", registrytest.Options{Bearer: &registrytest.Bearer{Service: "registry.test", Credential: &upstreamCredential, AccessToken: true}}, true, false},
		{"a challenge that names no scope", registrytest.Options{Bearer: &registrytest.Bearer{Service: "registry.test", Credential: &upstreamCredential, NoScope: true}}, true, false},
		{"a registry that asks for nothing", registrytest.Options{}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := registrytest.Start(t, tc.opts)
			first, second := addApp(up, "acme/app", "one"), addApp(up, "acme/app", "two")
			f := startFront(t, withUpstreams(t, map[string]registrytest.Credential{up.Host: upstreamCredential}, up))
			f.tell(t, map[string][]string{deviceA: {first.image(), second.image()}})

			r := f.manifest(t, deviceA, first.repo, first.digest)

			if r.status != http.StatusOK || !bytes.Equal(r.body, first.manifest) {
				t.Fatalf("status %d with the body %q, want 200 with the upstream's bytes; log: %s", r.status, r.body, f.log)
			}
			if got := r.header.Get("Content-Type"); got != registrytest.ManifestType {
				t.Errorf("Content-Type %q, want the upstream's, %q", got, registrytest.ManifestType)
			}
			if got := r.header.Get("Docker-Content-Digest"); got != first.digest {
				t.Errorf("Docker-Content-Digest %q, want %q", got, first.digest)
			}
			if got := r.header.Get("Content-Length"); got != strconv.Itoa(len(first.manifest)) {
				t.Errorf("Content-Length %q, want %d", got, len(first.manifest))
			}

			// The first request shows the upstream no credential.
			asked := up.Requests()
			if len(asked) == 0 || asked[0].Authorization != "" {
				t.Errorf("the first request to the upstream carried a credential: %+v", asked)
			}
			shownRegistry := false
			for _, req := range asked {
				shownRegistry = shownRegistry || req.Authorization == want
			}
			if shownRegistry != tc.registry {
				t.Errorf("the registry was shown the credential: %v, want %v (%+v)", shownRegistry, tc.registry, asked)
			}
			tokens := up.TokenRequests()
			if tc.realm {
				if len(tokens) != 1 || tokens[0].Authorization != want {
					t.Fatalf("the realm was asked %d times (%+v), want once with the credential", len(tokens), tokens)
				}
				if q := tokens[0].Query; !strings.Contains(q, "service=registry.test") || !strings.Contains(q, "scope=repository%3Aacme%2Fapp%3Apull") {
					t.Errorf("the realm was asked with the query %q, want the service and the scope repository:acme/app:pull", q)
				}
			} else if len(tokens) != 0 {
				t.Errorf("the realm was asked %d times, want never", len(tokens))
			}

			// A second manifest of the repository needs no second token.
			if r := f.manifest(t, deviceA, second.repo, second.digest); r.status != http.StatusOK || !bytes.Equal(r.body, second.manifest) {
				t.Errorf("a second manifest of the repository: status %d, want 200 with it", r.status)
			}
			if again := up.TokenRequests(); len(again) != len(tokens) {
				t.Errorf("the realm was asked %d times after the second manifest, want %d", len(again), len(tokens))
			}
			for _, secret := range []string{upstreamCredential.Password, want, "test-token-"} {
				if strings.Contains(f.log.String(), secret) {
					t.Errorf("the log holds %q: %s", secret, f.log)
				}
			}
		})
	}

	t.Run("a registry without a credential in the file is asked without one", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{Bearer: &registrytest.Bearer{Service: "registry.test"}})
		own := addApp(up, "acme/app", "one")
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {own.image()}})
		if r := f.manifest(t, deviceA, own.repo, own.digest); r.status != http.StatusOK {
			t.Fatalf("status %d, want 200; log: %s", r.status, f.log)
		}
		if tokens := up.TokenRequests(); len(tokens) != 1 || tokens[0].Authorization != "" {
			t.Errorf("the realm was asked %+v, want once without a credential", tokens)
		}
	})
}

func TestSendsNothingOfAManifestThatIsNotWhatWasAskedForOrTooLarge(t *testing.T) {
	t.Run("other bytes under the digest", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		asked := digest("5")
		up.AddManifestAs("acme/app", asked, registrytest.ManifestType, []byte(`{"not":"what was asked for"}`))
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/app@" + asked}})

		r := f.manifest(t, deviceA, up.Host+"/acme/app", asked)

		f.expectRefused(t, r, http.StatusBadGateway, "UPSTREAM", "digest-mismatch")
		if bytes.Contains(r.body, []byte("what was asked for")) || !bytes.Contains(r.body, []byte("digest-mismatch")) {
			t.Errorf("the body %q holds the upstream's bytes or does not name the reason", r.body)
		}
	})
	t.Run("more than 4 MiB", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		large := []byte(`{"schemaVersion":2,"padding":"` + strings.Repeat("x", 4<<20) + `"}`)
		asked := up.AddManifest("acme/app", registrytest.ManifestType, large)
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/app@" + asked}})

		r := f.manifest(t, deviceA, up.Host+"/acme/app", asked)

		f.expectRefused(t, r, http.StatusBadGateway, "UPSTREAM", "manifest-too-large")
		if len(r.body) > 1024 || !bytes.Contains(r.body, []byte("manifest-too-large")) {
			t.Errorf("the body of %d bytes holds the upstream's bytes or does not name the reason", len(r.body))
		}
	})
	t.Run("exactly 4 MiB is served", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		frame := `{"schemaVersion":2,"padding":""}`
		whole := []byte(`{"schemaVersion":2,"padding":"` + strings.Repeat("x", 4<<20-len(frame)) + `"}`)
		asked := up.AddManifest("acme/app", registrytest.ManifestType, whole)
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/app@" + asked}})
		if r := f.manifest(t, deviceA, up.Host+"/acme/app", asked); r.status != http.StatusOK || len(r.body) != 4<<20 {
			t.Errorf("status %d with %d bytes, want 200 with %d", r.status, len(r.body), 4<<20)
		}
	})
}

// redirects answers with a redirect to the same path until n redirects were
// followed, and with body then.
func redirects(n int, mediaType string, body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		followed, _ := strconv.Atoi(r.URL.Query().Get("followed"))
		if followed < n {
			http.Redirect(w, r, fmt.Sprintf("%s?followed=%d", r.URL.Path, followed+1), http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", mediaType)
		_, _ = w.Write(body)
	}
}

func TestAnswersThatTheUpstreamFailed(t *testing.T) {
	const upstreamBody = "what-the-upstream-said-4417"
	// closed is an address nothing listens on.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	listener.Close()

	for _, tc := range []struct {
		name string
		opts registrytest.Options
		// respond is how the upstream answers for the manifest, when not as
		// it does anyway.
		respond func(own app) http.HandlerFunc
		// host is the upstream host of the image, when not the test
		// registry's.
		host   string
		detail string
	}{
		{name: "a 401 to the front's credential", opts: registrytest.Options{Basic: &registrytest.Credential{Username: "front", Password: "another"}}, detail: "401"},
		{name: "a 401 of the realm to the front's credential", opts: registrytest.Options{Bearer: &registrytest.Bearer{Service: "s", Credential: &registrytest.Credential{Username: "front", Password: "another"}}}, detail: "401"},
		{name: "a 403", respond: func(app) http.HandlerFunc { return registrytest.Status(http.StatusForbidden, upstreamBody) }, detail: "403"},
		{name: "a 500", respond: func(app) http.HandlerFunc { return registrytest.Status(http.StatusInternalServerError, upstreamBody) }, detail: "500"},
		{name: "a 400", respond: func(app) http.HandlerFunc { return registrytest.Status(http.StatusBadRequest, upstreamBody) }, detail: "400"},
		{name: "a sixth redirect", respond: func(own app) http.HandlerFunc { return redirects(6, registrytest.ManifestType, own.manifest) }, detail: "redirects"},
		{name: "no connection", host: closed, detail: "connect"},
		{name: "no response header inside the limit", respond: func(app) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
			}
		}, detail: "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := registrytest.Start(t, tc.opts)
			own := addApp(up, "acme/app", "own")
			if tc.respond != nil {
				up.Respond("acme/app", own.digest, tc.respond(own))
			}
			repo := own.repo
			if tc.host != "" {
				repo = tc.host + "/acme/app"
			}
			credentials := map[string]registrytest.Credential{up.Host: upstreamCredential}
			f := startFront(t, func(o *registry.Options) {
				withUpstreams(t, credentials, up)(o)
				o.UpstreamHeaderTimeout = 100 * time.Millisecond
			})
			f.tell(t, map[string][]string{deviceA: {repo + "@" + own.digest}})

			r := f.manifest(t, deviceA, repo, own.digest)

			f.expectRefused(t, r, http.StatusBadGateway, "UPSTREAM", "upstream")
			if line := f.lastRequest(t); line["detail"] != tc.detail {
				t.Errorf("the request's log line has the detail %v, want %s", line["detail"], tc.detail)
			}
			if !bytes.Contains(r.body, []byte("upstream")) || bytes.Contains(r.body, []byte(upstreamBody)) {
				t.Errorf("the body %q does not name the upstream, or holds what it said", r.body)
			}
			for name, values := range r.header {
				if strings.Contains(strings.Join(values, " "), upstreamBody) || name == "Www-Authenticate" {
					t.Errorf("the answer passes the upstream's header %s on: %v", name, values)
				}
			}
		})
	}

	t.Run("five redirects are followed", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		own := addApp(up, "acme/app", "own")
		up.Respond("acme/app", own.digest, redirects(5, registrytest.ManifestType, own.manifest))
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {own.image()}})
		if r := f.manifest(t, deviceA, own.repo, own.digest); r.status != http.StatusOK || !bytes.Equal(r.body, own.manifest) {
			t.Errorf("status %d, want 200 with the manifest; log: %s", r.status, f.log)
		}
	})
}

func TestLogsARequestThatEndedWhileAnUpstreamWasAskedAsEndedNotAsTheUpstreamsFailure(t *testing.T) {
	// waits is an upstream that does not answer while it is asked.
	waits := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}
	for _, tc := range []struct {
		name string
		// end ends the request: hangUp is how its device closes the
		// connection.
		end           func(f *testFront, hangUp func())
		status        int
		reason, level string
	}{
		{name: "the device closes its connection", end: func(_ *testFront, hangUp func()) { hangUp() },
			status: 499, reason: "device-gone", level: "info"},
		{name: "the front stops", end: func(f *testFront, _ func()) { _ = f.Close() },
			status: http.StatusServiceUnavailable, reason: "stopping", level: "warn"},
	} {
		for _, kind := range []string{"manifest", "blob"} {
			t.Run(tc.name+" during a "+kind+" request", func(t *testing.T) {
				up := registrytest.Start(t, registrytest.Options{})
				own := addApp(up, "acme/app", "own")
				path, asked := "/manifests/"+own.digest, own.digest
				if kind == "blob" {
					path, asked = "/blobs/"+own.layer1, own.layer1
				}
				up.Respond("acme/app", asked, waits)
				f := frontOf(t, up)
				f.tell(t, map[string][]string{deviceA: {own.image()}})

				ctx, hangUp := context.WithCancel(context.Background())
				defer hangUp()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+f.RegistryAddr()+"/v2/"+own.repo+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header = f.as(deviceA)
				answered := make(chan string, 1)
				go func() {
					resp, err := (&http.Client{}).Do(req)
					if err != nil {
						answered <- ""
						return
					}
					defer resp.Body.Close()
					body, _ := io.ReadAll(resp.Body)
					answered <- fmt.Sprintf("%d %s", resp.StatusCode, body)
				}()
				waitUntil(t, "the request reaches the upstream", func() bool { return len(up.RequestsFor(path)) == 1 })

				tc.end(f, hangUp)

				var line map[string]any
				waitUntil(t, "the request is logged", func() bool {
					lines := f.log.with(t, map[string]any{"event": "request", "kind": kind})
					if len(lines) == 0 {
						return false
					}
					line = lines[len(lines)-1]
					return true
				})
				if line["reason"] != tc.reason || line["status"] != float64(tc.status) || line["level"] != tc.level || line["detail"] != nil || line["did"] != deviceA {
					t.Errorf("the request's log line is %v, want the reason %s, the status %d, the level %s, no detail and the device", line, tc.reason, tc.status, tc.level)
				}
				select {
				case got := <-answered:
					if got != "" {
						t.Errorf("the request was answered %q, want its connection closed without an answer", got)
					}
				case <-time.After(5 * time.Second):
					t.Error("the device's request is still open 5 s after it ended")
				}
			})
		}
	}
}

func TestPassesTheUpstreamsRateLimitOn(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	own := addApp(up, "acme/app", "own")
	up.Respond("acme/app", own.digest, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("what-the-upstream-said"))
	})
	f := frontOf(t, up)
	f.tell(t, map[string][]string{deviceA: {own.image()}})

	r := f.manifest(t, deviceA, own.repo, own.digest)

	f.expectRefused(t, r, http.StatusTooManyRequests, "TOOMANYREQUESTS", "rate-limited")
	if got := r.header.Get("Retry-After"); got != "7" {
		t.Errorf("Retry-After %q, want the upstream's, 7", got)
	}
	if bytes.Contains(r.body, []byte("what-the-upstream-said")) {
		t.Errorf("the body %q holds what the upstream said", r.body)
	}

	// Without a Retry-After of the upstream the answer has none.
	up.Respond("acme/app", own.digest, registrytest.Status(http.StatusTooManyRequests, ""))
	if r := f.manifest(t, deviceA, own.repo, own.digest); r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") != "" {
		t.Errorf("status %d with Retry-After %q, want 429 without one", r.status, r.header.Get("Retry-After"))
	}
}

func TestStreamsABlobFollowingTheUpstreamsRedirectsItself(t *testing.T) {
	// The registry wants a credential and redirects blobs to a store that
	// wants none, as registries with a CDN do.
	up := registrytest.Start(t, registrytest.Options{Basic: &upstreamCredential})
	store := registrytest.Start(t, registrytest.Options{})
	own := addApp(up, "acme/app", "own")
	content := []byte("the bytes of a layer that the store holds, thirty and more of them")
	layer := store.AddBlob("store", content)
	up.Respond("acme/app", layer, registrytest.RedirectTo(store.URL+"/v2/store/blobs/"+layer))
	image := up.AddManifest("acme/app", registrytest.ManifestType, registrytest.Manifest(own.config, layer))
	f := startFront(t, withUpstreams(t, map[string]registrytest.Credential{up.Host: upstreamCredential}, up, store))
	f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/app@" + image}})

	r := f.blob(t, deviceA, up.Host+"/acme/app", layer, nil)
	expectBlob(t, "a blob the upstream redirects", r, layer)
	if got := r.header.Get("Content-Length"); got != strconv.Itoa(len(content)) {
		t.Errorf("Content-Length %q, want %d", got, len(content))
	}
	if r.header.Get("Location") != "" {
		t.Errorf("the device is answered a redirect to %q", r.header.Get("Location"))
	}
	asked := store.Requests()
	if len(asked) != 1 {
		t.Fatalf("the store was asked %d times, want once", len(asked))
	}
	for _, req := range asked {
		if req.Authorization != "" {
			t.Errorf("the store was shown a credential: %q", req.Authorization)
		}
	}

	partial := f.blob(t, deviceA, up.Host+"/acme/app", layer, http.Header{"Range": {"bytes=10-19"}})
	if partial.status != http.StatusPartialContent || !bytes.Equal(partial.body, content[10:20]) {
		t.Errorf("with a Range: status %d with the body %q, want 206 with %q", partial.status, partial.body, content[10:20])
	}
	if got, want := partial.header.Get("Content-Range"), fmt.Sprintf("bytes 10-19/%d", len(content)); got != want {
		t.Errorf("with a Range: Content-Range %q, want %q", got, want)
	}
	if line := f.lastRequest(t); line["status"] != 206.0 || line["reason"] != nil {
		t.Errorf("the log line of the partial answer is %v, want status 206 without a reason", line)
	}

	beyond := f.blob(t, deviceA, up.Host+"/acme/app", layer, http.Header{"Range": {"bytes=5000-"}})
	f.expectRefused(t, beyond, http.StatusRequestedRangeNotSatisfiable, "RANGE_INVALID", "range")
}

func TestStreamsALargeBlobWithoutHoldingIt(t *testing.T) {
	const size = 64 << 20
	up := registrytest.Start(t, registrytest.Options{})
	own := addApp(up, "acme/app", "own")
	// The digest of the bytes the upstream makes as it sends them.
	hash, buf := sha256.New(), make([]byte, 1<<20)
	for sent := 0; sent < size; sent += len(buf) {
		registrytest.Fill(buf, sent)
		hash.Write(buf)
	}
	layer := "sha256:" + hex.EncodeToString(hash.Sum(nil))
	up.Respond("acme/app", layer, registrytest.Pattern(size))
	image := up.AddManifest("acme/app", registrytest.ManifestType, registrytest.Manifest(own.config, layer))
	f := frontOf(t, up)
	f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/app@" + image}})

	req, err := http.NewRequest(http.MethodGet, "http://"+f.RegistryAddr()+"/v2/"+up.Host+"/acme/app/blobs/"+layer, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = f.as(deviceA)

	// The largest heap during the transfer, beside the one before it.
	var before, now runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	largest, done, sampled := before.HeapAlloc, make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
				runtime.ReadMemStats(&now)
				largest = max(largest, now.HeapAlloc)
			}
		}
	}()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET of the blob: %v", err)
	}
	defer resp.Body.Close()
	received := sha256.New()
	n, err := io.Copy(received, resp.Body)
	close(done)
	<-sampled

	if resp.StatusCode != http.StatusOK || err != nil || n != size {
		t.Fatalf("status %d with %d bytes (%v), want 200 with %d", resp.StatusCode, n, err, size)
	}
	if got := "sha256:" + hex.EncodeToString(received.Sum(nil)); got != layer {
		t.Errorf("the bytes received hash to %s, want %s", got, layer)
	}
	if grown := int64(largest) - int64(before.HeapAlloc); grown >= 16<<20 {
		t.Errorf("the heap grew by %d MiB during the transfer of 64 MiB, want less than 16", grown>>20)
	}
}

func TestPassesOnThatTheUpstreamDoesNotHaveIt(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	own := addApp(up, "acme/app", "own")
	f := frontOf(t, up)
	missing := digest("7")
	lost := registrytest.Digest([]byte("a layer the upstream lost"))
	image := up.AddManifest("acme/app", registrytest.ManifestType, registrytest.Manifest(own.config, lost))
	f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/app@" + missing, up.Host + "/acme/app@" + image}})

	f.expectRefused(t, f.manifest(t, deviceA, own.repo, missing), http.StatusNotFound, "MANIFEST_UNKNOWN", "not-found")
	f.expectRefused(t, f.blob(t, deviceA, own.repo, lost, nil), http.StatusNotFound, "BLOB_UNKNOWN", "not-found")
}

func TestEndsABlobTransferTheUpstreamStallsOrBreaks(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	for _, tc := range []struct {
		name    string
		respond http.HandlerFunc
		detail  string
	}{
		{"an upstream that sends nothing more", registrytest.StallAfter(content, len(content)/2), "stalled"},
		{"an upstream that closes early", registrytest.BreakAfter(content, len(content)/2), "broken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := registrytest.Start(t, registrytest.Options{})
			own := addApp(up, "acme/app", "own")
			layer := up.AddBlob("acme/app", content)
			image := up.AddManifest("acme/app", registrytest.ManifestType, registrytest.Manifest(own.config, layer))
			up.Respond("acme/app", layer, tc.respond)
			f := startFront(t, func(o *registry.Options) {
				withUpstreams(t, nil, up)(o)
				o.UpstreamIdleTimeout = 100 * time.Millisecond
			})
			f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/app@" + image}})

			started := time.Now()
			r := f.blob(t, deviceA, own.repo, layer, nil)

			if r.status != http.StatusOK || r.header.Get("Content-Length") != strconv.Itoa(len(content)) {
				t.Fatalf("status %d announcing %q bytes, want 200 announcing %d", r.status, r.header.Get("Content-Length"), len(content))
			}
			if !errors.Is(r.readErr, io.ErrUnexpectedEOF) || len(r.body) >= len(content) {
				t.Errorf("the body ended after %d of %d bytes with %v, want fewer bytes and an unexpected EOF", len(r.body), len(content), r.readErr)
			}
			if !bytes.Equal(r.body, content[:len(r.body)]) {
				t.Errorf("the %d bytes received are not the blob's first", len(r.body))
			}
			if took := time.Since(started); took > 5*time.Second {
				t.Errorf("the transfer was ended after %s, want soon after the limit of 100 ms", took)
			}
			waitUntil(t, "the request's log line", func() bool { return len(f.log.with(t, map[string]any{"event": "request", "kind": "blob"})) == 1 })
			if line := f.lastRequest(t); line["reason"] != "upstream" || line["detail"] != tc.detail {
				t.Errorf("the request's log line has the reason %v and the detail %v, want upstream and %s", line["reason"], line["detail"], tc.detail)
			}

			// The rest is served to a request that asks for it.
			up.Respond("acme/app", layer, nil)
			rest := f.blob(t, deviceA, own.repo, layer, http.Header{"Range": {fmt.Sprintf("bytes=%d-", len(r.body))}})
			if rest.status != http.StatusPartialContent || !bytes.Equal(rest.body, content[len(r.body):]) {
				t.Errorf("a request for the rest: status %d with %d bytes, want 206 with the %d that were missing", rest.status, len(rest.body), len(content)-len(r.body))
			}
		})
	}
}

func TestEndsABlobTransferTheDeviceDoesNotRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		// leaves says that the device leaves the list during the transfer;
		// otherwise the front's limit on a transfer that does not move ends
		// it.
		leaves bool
		reason any
	}{
		{"when the device leaves the list", true, "not-enrolled"},
		{"when nothing was taken for as long as a transfer may stand still", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const size = 64 << 20
			up := registrytest.Start(t, registrytest.Options{})
			own := addApp(up, "acme/app", "own")
			layer := digest("b")
			up.Respond("acme/app", layer, registrytest.Pattern(size))
			image := up.AddManifest("acme/app", registrytest.ManifestType, registrytest.Manifest(own.config, layer))
			f := startFront(t, func(o *registry.Options) {
				withUpstreams(t, nil, up)(o)
				if !tc.leaves {
					o.UpstreamIdleTimeout = 300 * time.Millisecond
				}
			})
			f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/app@" + image}})

			// A device that asks for the blob and then reads nothing of it.
			conn, err := net.Dial("tcp", f.RegistryAddr())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := fmt.Fprintf(conn, "GET /v2/%s/blobs/%s HTTP/1.1\r\nHost: front\r\nAuthorization: %s\r\n\r\n",
				own.repo, layer, f.as(deviceA).Get("Authorization")); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "the transfer reaches the upstream", func() bool { return len(up.BlobRequests()) == 1 })
			time.Sleep(300 * time.Millisecond)
			if tc.leaves {
				f.Deliver("fleet/broker", list(t, ""))
			}

			ended := func() []map[string]any { return f.log.with(t, map[string]any{"event": "request", "kind": "blob"}) }
			for start := time.Now(); len(ended()) == 0; time.Sleep(20 * time.Millisecond) {
				if time.Since(start) > 5*time.Second {
					t.Fatalf("the transfer is still in progress after 5 s; log: %s", f.log)
				}
			}
			if line := ended()[0]; line["reason"] != tc.reason {
				t.Errorf("the transfer's log line has the reason %v, want %v", line["reason"], tc.reason)
			}
		})
	}
}

func TestFollowsNoRedirectToAServerWithoutTLS(t *testing.T) {
	asked := make(chan string, 8)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.URL.Path
		_, _ = io.WriteString(w, "what another server holds")
	}))
	t.Cleanup(plain.Close)
	up := registrytest.Start(t, registrytest.Options{})
	own := addApp(up, "acme/app", "own")
	layer := digest("c")
	up.Respond("acme/app", layer, registrytest.RedirectTo(plain.URL+"/internal"))
	image := up.AddManifest("acme/app", registrytest.ManifestType, registrytest.Manifest(own.config, layer))
	f := frontOf(t, up)
	f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/app@" + image}})

	r := f.blob(t, deviceA, own.repo, layer, nil)

	f.expectRefused(t, r, http.StatusBadGateway, "UPSTREAM", "upstream")
	if line := f.lastRequest(t); line["detail"] != "redirects" {
		t.Errorf("the log line has the detail %v, want redirects", line["detail"])
	}
	if bytes.Contains(r.body, []byte("another server")) {
		t.Error("the device was sent what the other server holds")
	}
	select {
	case path := <-asked:
		t.Errorf("the server without TLS was asked for %s", path)
	default:
	}
}

func TestAsksTheUpstreamOnlyForManifestsAnIndexNamesByASHA256Digest(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	arm64 := addApp(up, "acme/app", "arm64")
	odd := []string{"sha512:" + strings.Repeat("a", 128), "../../v2/other/app/manifests/latest", "latest"}
	index := up.AddManifest("acme/app", registrytest.IndexType, registrytest.Index(append(odd, arm64.digest)...))
	f := frontOf(t, up)
	f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/app@" + index}})

	// A layer the front finds only by reading every manifest the index
	// lists.
	expectBlob(t, "a layer of the manifest the index lists", f.blob(t, deviceA, arm64.repo, arm64.lay2, nil), arm64.lay2)
	for _, req := range up.Requests() {
		for _, part := range []string{"sha512", "latest", "other"} {
			if strings.Contains(req.Path, part) {
				t.Errorf("the upstream was asked for %s, which no SHA-256 digest of the index names", req.Path)
			}
		}
	}
	if r := f.manifest(t, deviceA, arm64.repo, odd[0]); r.status != http.StatusForbidden {
		t.Errorf("the manifest of the index's other digest: status %d, want 403", r.status)
	}
}

func TestKeepsAnUpstreamsTokenForItsLifetimeLessTenSeconds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		expiresIn int
		kept      time.Duration
	}{
		{"a token of 300 s", 300, 290 * time.Second},
		{"a token whose realm names no lifetime", 0, 50 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := registrytest.Start(t, registrytest.Options{Bearer: &registrytest.Bearer{Service: "registry.test", Credential: &upstreamCredential, ExpiresIn: tc.expiresIn}})
			apps := []app{addApp(up, "acme/app", "one"), addApp(up, "acme/app", "two"), addApp(up, "acme/app", "three")}
			var mu sync.Mutex
			passed := time.Duration(0)
			f := startFront(t, func(o *registry.Options) {
				withUpstreams(t, map[string]registrytest.Credential{up.Host: upstreamCredential}, up)(o)
				o.Now = func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					return time.Now().Add(passed)
				}
			})
			f.tell(t, map[string][]string{deviceA: {apps[0].image(), apps[1].image(), apps[2].image()}})
			fetch := func(a app, after time.Duration) {
				t.Helper()
				mu.Lock()
				passed = after
				mu.Unlock()
				header := basic(deviceA, passwordOf(f.signingKey, deviceA, time.Now().Add(time.Hour)))
				if r := f.request(t, http.MethodGet, "/v2/"+a.repo+"/manifests/"+a.digest, header); r.status != http.StatusOK {
					t.Fatalf("the manifest after %s: status %d; log: %s", after, r.status, f.log)
				}
			}

			fetch(apps[0], 0)
			fetch(apps[1], tc.kept-2*time.Second)
			if got := len(up.TokenRequests()); got != 1 {
				t.Errorf("the realm was asked %d times while the token counted, want once", got)
			}
			fetch(apps[2], tc.kept+2*time.Second)
			if got := len(up.TokenRequests()); got != 2 {
				t.Errorf("the realm was asked %d times once the token no longer counted, want twice", got)
			}
		})
	}
}

func TestFetchesAnImageOfDockerIOFromItsRegistryHost(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{Names: []string{"registry-1.docker.io"}})
	body := registrytest.Manifest(digest("1"), digest("2"))
	image := up.AddManifest("library/app", registrytest.ManifestType, body)
	f := startFront(t, func(o *registry.Options) {
		withUpstreams(t, nil, up)(o)
		o.UpstreamDial = map[string]string{"registry-1.docker.io": up.Host}
	})
	f.tell(t, map[string][]string{deviceA: {"docker.io/library/app@" + image}})

	r := f.manifest(t, deviceA, "docker.io/library/app", image)

	if r.status != http.StatusOK || !bytes.Equal(r.body, body) {
		t.Errorf("status %d with %d bytes, want 200 with the manifest; log: %s", r.status, len(r.body), f.log)
	}
}

func TestKeepsNoMoreThan64MiBOfManifestsInMemory(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	// 24 manifests of 3 MiB each, 72 MiB together: more than the front
	// keeps, in far fewer manifests than it keeps by their number.
	var digests, images []string
	for i := range 24 {
		body := bytes.Repeat([]byte{byte('a' + i)}, 3<<20)
		digests = append(digests, up.AddManifest("acme/app", registrytest.ManifestType, body))
		images = append(images, up.Host+"/acme/app@"+digests[i])
	}
	f := frontOf(t, up)
	f.tell(t, map[string][]string{deviceA: images})
	fetch := func(digest string) {
		t.Helper()
		if r := f.manifest(t, deviceA, up.Host+"/acme/app", digest); r.status != http.StatusOK || registrytest.Digest(r.body) != digest {
			t.Fatalf("the manifest %s: status %d with %d bytes, want 200 with the manifest", digest, r.status, len(r.body))
		}
	}
	asked := func(digest string) int { return len(up.RequestsFor("/manifests/" + digest)) }

	for _, digest := range digests {
		fetch(digest)
	}
	last := digests[len(digests)-1]
	fetch(last)
	if got := asked(last); got != 1 {
		t.Errorf("the upstream was asked %d times for the manifest used last, want once: it is kept", got)
	}
	fetch(digests[0])
	if got := asked(digests[0]); got != 2 {
		t.Errorf("the upstream was asked %d times for the manifest used longest ago, want twice: 72 MiB of manifests are not all kept", got)
	}
}
