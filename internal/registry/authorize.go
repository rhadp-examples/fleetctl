package registry

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// isDigest says whether reference is sha256: and 64 lowercase hexadecimal
// characters. Everything else a manifest can be asked by is a tag to the
// front, which serves none.
func isDigest(reference string) bool {
	hash, ok := strings.CutPrefix(reference, "sha256:")
	return ok && len(hash) == 64 && isHex(hash)
}

// denied is the refusal of what the device's desired state does not name.
func denied() *failure {
	return &failure{status: http.StatusForbidden, code: codeDenied, reason: reasonNotInState,
		message: "the device's desired state does not name the image"}
}

// notReady is the answer for a device no shard has named yet: the front
// does not know what it may pull, which is not that it may pull nothing.
func notReady() *failure {
	return &failure{status: http.StatusServiceUnavailable, code: codeUnavailable, reason: reasonNotReady,
		message: "the device's images were not read yet"}
}

// held returns the verified manifest digest of the repository repo,
// <upstream host>/<path>, when the front has it in memory.
func (f *Front) held(repo, digest string) (*manifest, bool) {
	return f.manifests.get(repo + "@" + digest)
}

// load returns the verified manifest digest of the repository repo, from
// memory or from the upstream.
func (f *Front) load(ctx context.Context, repo, digest string) (*manifest, *failure) {
	if m, ok := f.held(repo, digest); ok {
		return m, nil
	}
	host, path, _ := strings.Cut(repo, "/")
	m, failed := f.upstream.fetchManifest(ctx, host, path, digest)
	if failed != nil {
		return nil, failed
	}
	f.manifests.put(repo+"@"+digest, m)
	return m, nil
}

// own returns the digests of the images of set in the repository repo, in
// ascending order.
func own(set []string, repo string) []string {
	var digests []string
	for _, image := range set {
		if digest, ok := strings.CutPrefix(image, repo+"@"); ok {
			digests = append(digests, digest)
		}
	}
	slices.Sort(digests)
	return digests
}

// listing looks, among the manifests digests of the repository repo, for
// one whose manifest names wanted through names: first in those the front
// holds in memory, then in the others, fetched in order. It ends at the
// first that names it and at the first fetch that fails, with that failure;
// a manifest the upstream does not have names nothing.
func (f *Front) listing(ctx context.Context, repo string, digests []string, wanted string, names func(*manifest) []string) (bool, *failure) {
	var missing []string
	for _, digest := range digests {
		m, ok := f.held(repo, digest)
		if !ok {
			missing = append(missing, digest)
		} else if slices.Contains(names(m), wanted) {
			return true, nil
		}
	}
	for _, digest := range missing {
		m, failed := f.load(ctx, repo, digest)
		switch {
		case failed != nil && failed.reason == reasonNotFound:
		case failed != nil:
			return false, failed
		case slices.Contains(names(m), wanted):
			return true, nil
		}
	}
	return false, nil
}

// lists are the manifests an index lists.
func lists(m *manifest) []string { return m.lists }

// mayFetch decides whether a device whose image set is set may have the
// manifest digest of the repository repo: the set names it there, or an
// index of the set in that repository lists it. The upstream is asked for
// manifests of the device's own set alone, never for the digest asked for.
func (f *Front) mayFetch(ctx context.Context, set []string, repo, digest string) *failure {
	if host, path, ok := strings.Cut(repo, "/"); !ok || host == "" || path == "" {
		return denied()
	}
	digests := own(set, repo)
	if len(digests) == 0 {
		return denied()
	}
	if slices.Contains(digests, digest) {
		return nil
	}
	listed, failed := f.listing(ctx, repo, digests, digest, lists)
	if failed != nil {
		return failed
	}
	if !listed {
		return denied()
	}
	return nil
}

// serveManifest answers a GET or HEAD of a manifest for the device did.
func (f *Front) serveManifest(w http.ResponseWriter, r *http.Request, req v2Request, did string) {
	set, known := f.data.images(did)
	var m *manifest
	failed := func() *failure {
		if !known {
			return notReady()
		}
		if !isDigest(req.reference) {
			return &failure{status: http.StatusForbidden, code: codeDenied, reason: reasonTag,
				message: "the front serves manifests by digest alone"}
		}
		if failed := f.mayFetch(r.Context(), set, req.name, req.reference); failed != nil {
			return failed
		}
		var failed *failure
		m, failed = f.load(r.Context(), req.name, req.reference)
		return failed
	}()
	if failed != nil {
		f.fail(w, req, did, failed)
		return
	}
	if m.mediaType != "" {
		w.Header().Set("Content-Type", m.mediaType)
	}
	w.Header().Set("Docker-Content-Digest", req.reference)
	w.Header().Set("Content-Length", itoa(len(m.body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(m.body)
	}
	f.logRequest(req, answer{status: http.StatusOK, did: did})
}

// blobs are the config and the layers an image manifest names.
func blobs(m *manifest) []string { return m.blobs }

// mayFetchBlob decides whether a device whose image set is set may have
// the blob digest of the repository repo: it is the config or a layer of a
// manifest the device may fetch there, one of its set or one an index of
// its set lists. The upstream is asked for manifests alone.
func (f *Front) mayFetchBlob(ctx context.Context, set []string, repo, digest string) *failure {
	if host, path, ok := strings.Cut(repo, "/"); !ok || host == "" || path == "" {
		return denied()
	}
	digests := own(set, repo)
	if len(digests) == 0 {
		return denied()
	}
	named, failed := f.listing(ctx, repo, digests, digest, blobs)
	if failed != nil || named {
		return failed
	}
	// Not of an image of the set itself: of one an index of the set lists.
	var listed []string
	for _, index := range digests {
		m, failed := f.load(ctx, repo, index)
		switch {
		case failed != nil && failed.reason == reasonNotFound:
		case failed != nil:
			return failed
		default:
			listed = append(listed, m.lists...)
		}
	}
	slices.Sort(listed)
	named, failed = f.listing(ctx, repo, slices.Compact(listed), digest, blobs)
	if failed != nil {
		return failed
	}
	if !named {
		return denied()
	}
	return nil
}

// serveBlob answers a GET or HEAD of a blob for the device did: the blob
// is passed on from the upstream as it comes, a range of it when the
// request asks for one.
func (f *Front) serveBlob(w http.ResponseWriter, r *http.Request, req v2Request, did string) {
	ctx, stop := context.WithCancelCause(r.Context())
	defer stop(nil)
	set, known := f.data.images(did)
	var resp *http.Response
	failed := func() *failure {
		if !known {
			return notReady()
		}
		if !isDigest(req.reference) {
			return denied()
		}
		if failed := f.mayFetchBlob(ctx, set, req.name, req.reference); failed != nil {
			return failed
		}
		header := http.Header{}
		for _, name := range []string{"Range", "If-Range"} {
			if values := r.Header.Values(name); len(values) > 0 {
				header[name] = values
			}
		}
		host, path, _ := strings.Cut(req.name, "/")
		var failed *failure
		if resp, failed = f.upstream.fetch(ctx, r.Method, host, path, "blobs/"+req.reference, header); failed != nil {
			return failed
		}
		switch resp.StatusCode {
		case http.StatusOK, http.StatusPartialContent:
			return nil
		case http.StatusNotFound:
			failed = &failure{status: http.StatusNotFound, code: codeBlobUnknown, reason: reasonNotFound,
				message: "the upstream registry does not have the blob"}
		case http.StatusRequestedRangeNotSatisfiable:
			if size := resp.Header.Get("Content-Range"); size != "" {
				w.Header().Set("Content-Range", size)
			}
			failed = &failure{status: http.StatusRequestedRangeNotSatisfiable, code: codeRangeInvalid, reason: reasonRange,
				message: "the blob has no such range"}
		default:
			failed = statusFailed(resp)
		}
		discard(resp)
		return failed
	}()
	if failed != nil {
		f.fail(w, req, did, failed)
		return
	}
	defer resp.Body.Close()
	for _, name := range []string{"Content-Type", "Content-Range", "Accept-Ranges"} {
		if value := resp.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	if resp.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	w.Header().Set("Docker-Content-Digest", req.reference)
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		f.logRequest(req, answer{status: resp.StatusCode, did: did})
		return
	}
	complete, reason, detail := passOn(ctx, stop, w, resp.Body, f.idle)
	f.logRequest(req, answer{status: resp.StatusCode, did: did, reason: reason, detail: detail})
	if !complete {
		// The connection is closed, so that the device sees fewer bytes
		// than were announced and not a blob that ends early.
		panic(http.ErrAbortHandler)
	}
}
