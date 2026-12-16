package registry_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/registry"
	"github.com/rhadp/fleetctl/internal/registry/registrytest"
)

// withUpstreams makes a front trust the CAs of the test registries ups and
// hold the credentials given, by upstream host.
func withUpstreams(t *testing.T, credentials map[string]registrytest.Credential, ups ...*registrytest.Registry) func(*registry.Options) {
	t.Helper()
	return func(o *registry.Options) {
		dir := t.TempDir()
		var cas []byte
		for _, up := range ups {
			cas = append(cas, up.CAPEM()...)
		}
		if len(cas) > 0 {
			o.UpstreamCAFile = write(t, dir, "upstream-ca.crt", cas)
		}
		type entry struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		registries := map[string]entry{}
		for host, c := range credentials {
			registries[host] = entry{c.Username, c.Password}
		}
		file, err := json.Marshal(map[string]any{"registries": registries})
		if err != nil {
			t.Fatal(err)
		}
		o.UpstreamCredentialsFile = filepath.Join(dir, "credentials.json")
		if err := os.WriteFile(o.UpstreamCredentialsFile, file, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// frontOf starts a front that fetches from the test registries ups, without
// credentials for them.
func frontOf(t *testing.T, ups ...*registrytest.Registry) *testFront {
	t.Helper()
	return startFront(t, withUpstreams(t, nil, ups...))
}

// tell delivers the front a list of the devices given and the shards that
// name each with its images.
func (f *testFront) tell(t *testing.T, devices map[string][]string) {
	t.Helper()
	var dids []string
	shards := map[string]map[string][]string{}
	for did, images := range devices {
		dids = append(dids, did)
		if shards[did[:3]] == nil {
			shards[did[:3]] = map[string][]string{}
		}
		if images == nil {
			images = []string{}
		}
		shards[did[:3]][did] = images
	}
	sort.Strings(dids)
	f.Deliver("fleet/broker", list(t, "", dids...))
	for name, devices := range shards {
		f.Deliver("registry/images/"+name, shard(t, devices))
	}
}

// as is the header of a request with a pull credential of did that the
// front's signing key made.
func (f *testFront) as(did string) http.Header {
	return basic(did, passwordOf(f.signingKey, did, time.Now().Add(time.Hour)))
}

// manifest asks the front, as did, for the manifest reference of the
// repository repo, <upstream host>/<path>.
func (f *testFront) manifest(t *testing.T, did, repo, reference string) response {
	t.Helper()
	return f.request(t, http.MethodGet, "/v2/"+repo+"/manifests/"+reference, f.as(did))
}

// requestLines are the front's log lines of requests under /v2/.
func (f *testFront) requestLines(t *testing.T) []map[string]any {
	t.Helper()
	return f.log.with(t, map[string]any{"event": "request"})
}

// lastRequest is the log line of the last request under /v2/.
func (f *testFront) lastRequest(t *testing.T) map[string]any {
	t.Helper()
	lines := f.requestLines(t)
	if len(lines) == 0 {
		t.Fatalf("the log holds no line of a request: %s", f.log)
	}
	return lines[len(lines)-1]
}

// expectRefused checks that r is the refusal status with the error code,
// and that the request's log line names the reason.
func (f *testFront) expectRefused(t *testing.T, r response, status int, code, reason string) {
	t.Helper()
	if r.status != status {
		t.Errorf("status %d, want %d; body %s", r.status, status, r.body)
	}
	if got := errorCode(t, r); got != code {
		t.Errorf("error code %q, want %q", got, code)
	}
	if line := f.lastRequest(t); line["reason"] != reason || line["status"] != float64(status) {
		t.Errorf("the request's log line has the status %v and the reason %v, want %d and %s", line["status"], line["reason"], status, reason)
	}
}

// app is an image of the test registry up: a manifest with a config and two
// layers in the repository acme/app. repo is the repository as the image's
// reference names it, <upstream host>/<path>, and path the one a device asks
// the front for.
type app struct {
	repo, path           string
	manifest             []byte
	digest               string
	config, layer1, lay2 string
}

// addApp stores an image in the repository path of up; seed makes its
// content different from another's.
func addApp(up *registrytest.Registry, path, seed string) app {
	a := app{repo: up.Host + "/" + path, path: path}
	a.config = up.AddBlob(path, []byte("config of "+seed))
	a.layer1 = up.AddBlob(path, []byte("first layer of "+seed))
	a.lay2 = up.AddBlob(path, []byte("second layer of "+seed))
	a.manifest = registrytest.Manifest(a.config, a.layer1, a.lay2)
	a.digest = up.AddManifest(path, registrytest.ManifestType, a.manifest)
	return a
}

// image is the reference of the image, as a shard names it.
func (a app) image() string { return a.repo + "@" + a.digest }

func TestServesAManifestOfTheDevicesImageSetAndNoLongerOneThatLeftIt(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	first, second := addApp(up, "acme/app", "one"), addApp(up, "acme/app", "two")
	f := frontOf(t, up)
	f.tell(t, map[string][]string{deviceA: {first.image()}})

	r := f.manifest(t, deviceA, first.path, first.digest)
	if r.status != http.StatusOK || string(r.body) != string(first.manifest) {
		t.Fatalf("GET of a manifest of the set: status %d, body %q; want 200 with the upstream's manifest", r.status, r.body)
	}
	if got := r.header.Get("Content-Type"); got != registrytest.ManifestType {
		t.Errorf("Content-Type %q, want the upstream's, %q", got, registrytest.ManifestType)
	}
	if got := r.header.Get("Docker-Content-Digest"); got != first.digest {
		t.Errorf("Docker-Content-Digest %q, want %q", got, first.digest)
	}
	head := f.request(t, http.MethodHead, "/v2/"+first.path+"/manifests/"+first.digest, f.as(deviceA))
	if head.status != http.StatusOK || len(head.body) != 0 || head.header.Get("Docker-Content-Digest") != first.digest ||
		head.header.Get("Content-Length") != r.header.Get("Content-Length") {
		t.Errorf("HEAD of the manifest: status %d, %d bytes of body, headers %v; want 200 with the headers alone", head.status, len(head.body), head.header)
	}
	// The verified manifest is served from memory from then on.
	if asked := up.RequestsFor("/manifests/" + first.digest); len(asked) != 1 {
		t.Errorf("the upstream was asked for the manifest %d times, want once", len(asked))
	}

	f.tell(t, map[string][]string{deviceA: {second.image()}})
	if r := f.manifest(t, deviceA, second.path, second.digest); r.status != http.StatusOK || string(r.body) != string(second.manifest) {
		t.Errorf("GET of the manifest of the new set: status %d, want 200 with it", r.status)
	}
	f.expectRefused(t, f.manifest(t, deviceA, first.path, first.digest), http.StatusForbidden, "DENIED", "not-in-desired-state")
}

func TestRefusesAManifestOutsideTheDevicesImageSetWithoutAskingTheUpstreamForIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// ask returns the repository and the digest that are asked for.
		ask func(up *registrytest.Registry, own, others app) (repo, digest string)
		// own says that the upstream may be asked for the manifest of the
		// device's own image; otherwise it may be asked for nothing.
		own bool
	}{
		{"a digest nothing names, in the repository of its image", func(*registrytest.Registry, app, app) (string, string) {
			return "", digest("9")
		}, true},
		{"a digest of another device's set, in the repository of its image", func(_ *registrytest.Registry, _, others app) (string, string) {
			return "", others.digest
		}, true},
		{"the digest of its image under another path", func(*registrytest.Registry, app, app) (string, string) {
			return "", ""
		}, false},
		{"a path no set names", func(_ *registrytest.Registry, own, _ app) (string, string) {
			return "acme/none", own.digest
		}, false},
		{"the path of another device's image", func(_ *registrytest.Registry, _, others app) (string, string) {
			return "acme/theirs", others.digest
		}, false},
		// The upstream host is no part of the path the front serves.
		{"its image with its registry before the path", func(_ *registrytest.Registry, own, _ app) (string, string) {
			return own.repo, own.digest
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := registrytest.Start(t, registrytest.Options{})
			own, others := addApp(up, "acme/app", "own"), addApp(up, "acme/app", "others")
			up.AddManifest("acme/other", registrytest.ManifestType, own.manifest)
			up.AddManifest("acme/theirs", registrytest.ManifestType, others.manifest)
			f := frontOf(t, up)
			f.tell(t, map[string][]string{deviceA: {own.image()}, deviceB: {others.image(), up.Host + "/acme/theirs@" + others.digest}})
			repo, asked := tc.ask(up, own, others)
			switch {
			case repo == "" && asked == "":
				repo, asked = "acme/other", own.digest
			case repo == "":
				repo = own.path
			}

			r := f.manifest(t, deviceA, repo, asked)

			f.expectRefused(t, r, http.StatusForbidden, "DENIED", "not-in-desired-state")
			for _, req := range up.Requests() {
				if !tc.own || !strings.HasSuffix(req.Path, "/acme/app/manifests/"+own.digest) {
					t.Errorf("the upstream was asked %s %s", req.Method, req.Path)
				}
			}
		})
	}
}

func TestRefusesAManifestByTagWithoutAskingTheUpstream(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	own := addApp(up, "acme/app", "own")
	f := frontOf(t, up)
	f.tell(t, map[string][]string{deviceA: {own.image()}})

	for _, reference := range []string{"latest", "sha256:abc", "sha512:" + strings.Repeat("a", 128), strings.ToUpper(own.digest)} {
		r := f.manifest(t, deviceA, own.path, reference)
		f.expectRefused(t, r, http.StatusForbidden, "DENIED", "tag")
		if line := f.lastRequest(t); line["digest"] != reference || line["repository"] != own.path {
			t.Errorf("the request's log line names the repository %v and the digest %v, want the path asked for, %s, and %s", line["repository"], line["digest"], own.path, reference)
		}
	}
	if asked := up.Requests(); len(asked) != 0 {
		t.Errorf("the upstream was asked %d times, want never: %v", len(asked), asked)
	}
}

// multiArch stores an index of two images in the repository acme/os of up.
func multiArch(up *registrytest.Registry) (index string, arm64, amd64 app) {
	arm64, amd64 = addApp(up, "acme/os", "arm64"), addApp(up, "acme/os", "amd64")
	index = up.AddManifest("acme/os", registrytest.IndexType, registrytest.Index(arm64.digest, amd64.digest))
	return index, arm64, amd64
}

func TestServesAManifestAnIndexOfTheDevicesImageSetLists(t *testing.T) {
	t.Run("without having served the index before", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		index, arm64, amd64 := multiArch(up)
		notListed := addApp(up, "acme/os", "another")
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/os@" + index}})

		for _, listed := range []app{arm64, amd64} {
			if r := f.manifest(t, deviceA, listed.path, listed.digest); r.status != http.StatusOK || string(r.body) != string(listed.manifest) {
				t.Errorf("GET of a manifest the index lists: status %d, body %q; want 200 with it", r.status, r.body)
			}
		}
		f.expectRefused(t, f.manifest(t, deviceA, notListed.path, notListed.digest), http.StatusForbidden, "DENIED", "not-in-desired-state")
		if asked := up.RequestsFor("/manifests/" + notListed.digest); len(asked) != 0 {
			t.Errorf("the upstream was asked for the manifest the index does not list")
		}
		// Another repository of the same upstream gives no right to it.
		f.expectRefused(t, f.manifest(t, deviceA, "acme/app", arm64.digest), http.StatusForbidden, "DENIED", "not-in-desired-state")
	})
	t.Run("when the upstream fails for the index", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		index, arm64, _ := multiArch(up)
		up.Respond("acme/os", index, registrytest.Status(http.StatusInternalServerError, "broken"))
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/os@" + index}})

		f.expectRefused(t, f.manifest(t, deviceA, arm64.path, arm64.digest), http.StatusBadGateway, "UPSTREAM", "upstream")
		if line := f.lastRequest(t); line["detail"] != "500" {
			t.Errorf("the request's log line has the detail %v, want 500", line["detail"])
		}
	})
	t.Run("when the upstream limits the rate for the index", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		index, arm64, _ := multiArch(up)
		up.Respond("acme/os", index, registrytest.Status(http.StatusTooManyRequests, "slow down"))
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/os@" + index}})

		f.expectRefused(t, f.manifest(t, deviceA, arm64.path, arm64.digest), http.StatusTooManyRequests, "TOOMANYREQUESTS", "rate-limited")
	})
	t.Run("when the upstream does not have the index", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		index, arm64, _ := multiArch(up)
		up.Respond("acme/os", index, registrytest.Status(http.StatusNotFound, "gone"))
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/os@" + index}})

		f.expectRefused(t, f.manifest(t, deviceA, arm64.path, arm64.digest), http.StatusForbidden, "DENIED", "not-in-desired-state")
	})
}

func TestAnswersNotReadyForADeviceNoShardNamesYet(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	own := addApp(up, "acme/app", "own")
	f := frontOf(t, up)
	notReady := func(when string) {
		t.Helper()
		r := f.manifest(t, deviceA, own.path, own.digest)
		f.expectRefused(t, r, http.StatusServiceUnavailable, "UNAVAILABLE", "not-ready")
		if got := r.header.Get("Retry-After"); got != "10" {
			t.Errorf("%s: Retry-After %q, want 10", when, got)
		}
	}

	f.Deliver("fleet/broker", list(t, "", deviceA))
	notReady("before any shard")
	// Not ready comes before the reference is looked at.
	f.expectRefused(t, f.manifest(t, deviceA, own.path, "latest"), http.StatusServiceUnavailable, "UNAVAILABLE", "not-ready")

	other := "abc00000000000000000000000000009"
	f.Deliver("registry/images/abc", shard(t, map[string][]string{other: {}}))
	notReady("after its shard without it")

	f.Deliver("registry/images/abc", shard(t, map[string][]string{other: {}, deviceA: {own.image()}}))
	if r := f.manifest(t, deviceA, own.path, own.digest); r.status != http.StatusOK {
		t.Errorf("after its shard names it: status %d, want 200; body %s", r.status, r.body)
	}
}

// blob asks the front, as did, for the blob digest of the repository repo,
// with the headers of extra beside the credential.
func (f *testFront) blob(t *testing.T, did, repo, digest string, extra http.Header) response {
	t.Helper()
	header := f.as(did)
	for name, values := range extra {
		header[name] = values
	}
	return f.request(t, http.MethodGet, "/v2/"+repo+"/blobs/"+digest, header)
}

// expectBlob checks that r is the whole blob of the digest.
func expectBlob(t *testing.T, what string, r response, digest string) {
	t.Helper()
	if r.status != http.StatusOK || r.readErr != nil || registrytest.Digest(r.body) != digest {
		t.Errorf("%s: status %d with %d bytes (%v), want 200 with the blob %s", what, r.status, len(r.body), r.readErr, digest)
	}
	if got := r.header.Get("Docker-Content-Digest"); r.status == http.StatusOK && got != digest {
		t.Errorf("%s: Docker-Content-Digest %q, want %q", what, got, digest)
	}
}

func TestServesTheConfigAndTheLayersOfAManifestTheDeviceMayFetch(t *testing.T) {
	t.Run("of an image of its set, without having served the manifest", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		own := addApp(up, "acme/app", "own")
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {own.image()}})

		for what, blob := range map[string]string{"the config": own.config, "the first layer": own.layer1, "the second layer": own.lay2} {
			expectBlob(t, what, f.blob(t, deviceA, own.path, blob, nil), blob)
		}
		head := f.request(t, http.MethodHead, "/v2/"+own.path+"/blobs/"+own.layer1, f.as(deviceA))
		if head.status != http.StatusOK || len(head.body) != 0 || head.header.Get("Content-Length") == "" {
			t.Errorf("HEAD of a layer: status %d with %d bytes and Content-Length %q, want 200 with the headers alone", head.status, len(head.body), head.header.Get("Content-Length"))
		}
	})
	t.Run("of an image an index of its set lists", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		index, arm64, amd64 := multiArch(up)
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {up.Host + "/acme/os@" + index}})

		expectBlob(t, "a layer of the first image of the index", f.blob(t, deviceA, arm64.path, arm64.lay2, nil), arm64.lay2)
		expectBlob(t, "the config of the second image of the index", f.blob(t, deviceA, amd64.path, amd64.config, nil), amd64.config)
	})
	t.Run("when the upstream fails for its manifest", func(t *testing.T) {
		up := registrytest.Start(t, registrytest.Options{})
		own := addApp(up, "acme/app", "own")
		up.Respond("acme/app", own.digest, registrytest.Status(http.StatusInternalServerError, "broken"))
		f := frontOf(t, up)
		f.tell(t, map[string][]string{deviceA: {own.image()}})

		f.expectRefused(t, f.blob(t, deviceA, own.path, own.layer1, nil), http.StatusBadGateway, "UPSTREAM", "upstream")
		if asked := up.BlobRequests(); len(asked) != 0 {
			t.Errorf("the upstream was asked for a blob: %+v", asked)
		}
	})
}

// twoRegistries starts two test registries and returns them with the one
// whose host is first in byte order first.
func twoRegistries(t *testing.T) (first, second *registrytest.Registry) {
	t.Helper()
	first, second = registrytest.Start(t, registrytest.Options{}), registrytest.Start(t, registrytest.Options{})
	if second.Host < first.Host {
		first, second = second, first
	}
	return first, second
}

// askedFor is the requests of up whose path ends in /<digest>.
func askedFor(up *registrytest.Registry, digest string) []registrytest.Request {
	return up.RequestsFor("/" + digest)
}

func TestServesAPathTwoRegistriesOfTheDevicesImageSetHoldFromTheRegistryThatNamesTheDigest(t *testing.T) {
	t.Run("a manifest and its blobs, from the registry whose entry names it", func(t *testing.T) {
		first, second := twoRegistries(t)
		onFirst, onSecond := addApp(first, "acme/app", "first"), addApp(second, "acme/app", "second")
		f := frontOf(t, first, second)
		f.tell(t, map[string][]string{deviceA: {onFirst.image(), onSecond.image()}})

		for _, tc := range []struct {
			name      string
			a         app
			from, not *registrytest.Registry
		}{
			{"the first registry's image", onFirst, first, second},
			{"the second registry's image", onSecond, second, first},
		} {
			if r := f.manifest(t, deviceA, "acme/app", tc.a.digest); r.status != http.StatusOK || !bytes.Equal(r.body, tc.a.manifest) {
				t.Errorf("%s: status %d, want 200 with its manifest", tc.name, r.status)
			}
			for _, b := range []string{tc.a.config, tc.a.layer1, tc.a.lay2} {
				expectBlob(t, tc.name+": the blob "+b, f.blob(t, deviceA, "acme/app", b, nil), b)
				if len(askedFor(tc.from, b)) == 0 || len(askedFor(tc.not, b)) != 0 {
					t.Errorf("%s: the blob %s was asked of the other registry, or not of its own", tc.name, b)
				}
			}
			if len(askedFor(tc.not, tc.a.digest)) != 0 {
				t.Errorf("%s: the other registry was asked for its manifest", tc.name)
			}
		}
	})
	t.Run("an image both registries hold, from the first in byte order", func(t *testing.T) {
		first, second := twoRegistries(t)
		inFirst, inSecond := addApp(first, "acme/app", "both"), addApp(second, "acme/app", "both")
		f := frontOf(t, first, second)
		f.tell(t, map[string][]string{deviceA: {inFirst.image(), inSecond.image()}})

		if r := f.manifest(t, deviceA, "acme/app", inFirst.digest); r.status != http.StatusOK {
			t.Errorf("status %d, want 200", r.status)
		}
		expectBlob(t, "its layer", f.blob(t, deviceA, "acme/app", inFirst.layer1, nil), inFirst.layer1)
		if asked := second.Requests(); len(asked) != 0 {
			t.Errorf("the registry second in byte order was asked: %v", asked)
		}
		if len(askedFor(first, inFirst.digest)) == 0 || len(askedFor(first, inFirst.layer1)) == 0 {
			t.Error("the registry first in byte order was not asked")
		}
	})
	t.Run("a registry that fails does not keep another from serving what it names", func(t *testing.T) {
		first, second := twoRegistries(t)
		onFirst, onSecond := addApp(first, "acme/app", "first"), addApp(second, "acme/app", "second")
		first.Respond("acme/app", onFirst.digest, registrytest.Status(http.StatusInternalServerError, "broken"))
		f := frontOf(t, first, second)
		f.tell(t, map[string][]string{deviceA: {onFirst.image(), onSecond.image()}})

		if r := f.manifest(t, deviceA, "acme/app", onSecond.digest); r.status != http.StatusOK || !bytes.Equal(r.body, onSecond.manifest) {
			t.Errorf("the second registry's manifest: status %d, want 200 with it; body %s", r.status, r.body)
		}
		if line := f.lastRequest(t); line["repository"] != onSecond.repo {
			t.Errorf("the request's log line names the repository %v, want %s", line["repository"], onSecond.repo)
		}
		expectBlob(t, "the second registry's layer", f.blob(t, deviceA, "acme/app", onSecond.layer1, nil), onSecond.layer1)
	})
	t.Run("the failure of the first in byte order, without asking the other", func(t *testing.T) {
		first, second := twoRegistries(t)
		inFirst, inSecond := addApp(first, "acme/app", "both"), addApp(second, "acme/app", "both")
		first.Respond("acme/app", inFirst.digest, registrytest.Status(http.StatusInternalServerError, "broken"))
		f := frontOf(t, first, second)
		f.tell(t, map[string][]string{deviceA: {inFirst.image(), inSecond.image()}})

		r := f.manifest(t, deviceA, "acme/app", inFirst.digest)

		f.expectRefused(t, r, http.StatusBadGateway, "UPSTREAM", "upstream")
		if line := f.lastRequest(t); line["detail"] != "500" {
			t.Errorf("the request's log line has the detail %v, want 500", line["detail"])
		}
		if asked := second.Requests(); len(asked) != 0 {
			t.Errorf("the other registry was asked: %v", asked)
		}
	})
}

func TestServesEachDeviceAPathFromTheRegistryOfItsOwnImageSet(t *testing.T) {
	first, second := twoRegistries(t)
	ofA, ofB := addApp(first, "acme/app", "a"), addApp(second, "acme/app", "b")
	f := frontOf(t, first, second)
	f.tell(t, map[string][]string{deviceA: {ofA.image()}, deviceB: {ofB.image()}})

	for _, tc := range []struct {
		did        string
		own, other app
		from       *registrytest.Registry
	}{
		{deviceA, ofA, ofB, first},
		{deviceB, ofB, ofA, second},
	} {
		before := len(askedFor(tc.from, tc.own.digest))
		if r := f.manifest(t, tc.did, "acme/app", tc.own.digest); r.status != http.StatusOK || !bytes.Equal(r.body, tc.own.manifest) {
			t.Errorf("%s: status %d for its own image, want 200 with its manifest", tc.did, r.status)
		}
		if len(askedFor(tc.from, tc.own.digest)) == before {
			t.Errorf("%s: its image was not asked of the registry of its set", tc.did)
		}
		f.expectRefused(t, f.manifest(t, tc.did, "acme/app", tc.other.digest), http.StatusForbidden, "DENIED", "not-in-desired-state")
	}
}

func TestRefusesABlobNoManifestOfTheDeviceNamesWithoutFetchingIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// ask returns the repository and the digest that are asked for.
		ask func(up *registrytest.Registry, own, others app) (repo, digest string)
	}{
		{"a digest no manifest names", func(up *registrytest.Registry, own, _ app) (string, string) {
			return own.path, up.AddBlob("acme/app", []byte("named by nothing"))
		}},
		{"a layer of another device's image", func(_ *registrytest.Registry, own, others app) (string, string) {
			return own.path, others.layer1
		}},
		{"a layer of its image under another path", func(up *registrytest.Registry, own, _ app) (string, string) {
			up.AddBlob("acme/other", []byte("first layer of own"))
			return "acme/other", own.layer1
		}},
		{"a layer of its image with its registry before the path", func(_ *registrytest.Registry, own, _ app) (string, string) {
			return own.repo, own.layer1
		}},
		{"the digest of its manifest", func(_ *registrytest.Registry, own, _ app) (string, string) {
			return own.path, own.digest
		}},
		{"what is no digest", func(_ *registrytest.Registry, own, _ app) (string, string) {
			return own.path, "latest"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := registrytest.Start(t, registrytest.Options{})
			own, others := addApp(up, "acme/app", "own"), addApp(up, "acme/app", "others")
			f := frontOf(t, up)
			f.tell(t, map[string][]string{deviceA: {own.image()}, deviceB: {others.image()}})
			repo, asked := tc.ask(up, own, others)

			r := f.blob(t, deviceA, repo, asked, nil)

			f.expectRefused(t, r, http.StatusForbidden, "DENIED", "not-in-desired-state")
			if blobs := up.BlobRequests(); len(blobs) != 0 {
				t.Errorf("the upstream was asked for a blob: %+v", blobs)
			}
		})
	}
}

func TestWritesOneLogLineForEachRequestUnderV2(t *testing.T) {
	up := registrytest.Start(t, registrytest.Options{})
	own, others := addApp(up, "acme/app", "own"), addApp(up, "acme/app", "others")
	f := frontOf(t, up)
	f.tell(t, map[string][]string{deviceA: {own.image()}})

	f.request(t, http.MethodGet, "/v2/", f.as(deviceA))
	f.manifest(t, deviceA, own.path, own.digest)
	f.blob(t, deviceA, own.path, own.layer1, nil)
	f.manifest(t, deviceA, own.path, others.digest)
	f.request(t, http.MethodGet, "/v2/"+own.path+"/manifests/"+own.digest, nil)
	f.request(t, http.MethodGet, "/v2/"+own.path+"/blobs/"+own.layer1, basic(deviceA, "x"))
	f.manifest(t, deviceA, own.path, "latest")
	f.get(t, "/healthz")

	// A request the front served names the upstream repository the path
	// was found in; one it did not, the path as it was asked for.
	want := []map[string]any{
		{"kind": "ping", "status": 200.0, "did": deviceA},
		{"kind": "manifest", "status": 200.0, "did": deviceA, "repository": own.repo, "digest": own.digest},
		{"kind": "blob", "status": 200.0, "did": deviceA, "repository": own.repo, "digest": own.layer1},
		{"kind": "manifest", "status": 403.0, "did": deviceA, "repository": own.path, "digest": others.digest, "reason": "not-in-desired-state"},
		{"kind": "manifest", "status": 401.0, "repository": own.path, "digest": own.digest, "reason": "no-credential"},
		{"kind": "blob", "status": 401.0, "did": deviceA, "repository": own.path, "digest": own.layer1, "reason": "bad-credential"},
		{"kind": "manifest", "status": 403.0, "did": deviceA, "repository": own.path, "digest": "latest", "reason": "tag"},
	}
	lines := f.requestLines(t)
	if len(lines) != len(want) {
		t.Fatalf("the log holds %d lines of requests, want %d: %s", len(lines), len(want), f.log)
	}
	for i, line := range lines {
		if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(line["time"])); err != nil {
			t.Errorf("line %d has the time %v: %v", i, line["time"], err)
		}
		for _, field := range []string{"kind", "status", "did", "repository", "digest", "reason", "detail"} {
			if got, expected := line[field], want[i][field]; got != expected {
				t.Errorf("line %d has the %s %v, want %v: %v", i, field, got, expected, line)
			}
		}
	}
}
