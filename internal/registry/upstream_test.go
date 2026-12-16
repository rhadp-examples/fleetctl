package registry_test

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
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
