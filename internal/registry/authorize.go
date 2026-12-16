package registry

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/rhadp/fleetctl/internal/catalog"
)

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

// held returns the verified manifest digest of the upstream repository repo,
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

// holder is an upstream repository, <upstream host>/<path>, of a device's
// image set, with the digests the set names in it.
type holder struct {
	repo    string
	digests []string
}

// holders returns the upstream repositories of the images of set whose
// path is path, in ascending byte order, each with its digests in
// ascending order. A device asks the front for an image by its path alone;
// its set says which upstream holds it.
func holders(set []string, path string) []holder {
	var found []holder
	for _, image := range set {
		repo, digest, _ := strings.Cut(image, "@")
		if _, p, ok := strings.Cut(repo, "/"); !ok || p != path {
			continue
		}
		i := slices.IndexFunc(found, func(h holder) bool { return h.repo == repo })
		if i < 0 {
			i = len(found)
			found = append(found, holder{repo: repo})
		}
		found[i].digests = append(found[i].digests, digest)
	}
	slices.SortFunc(found, func(a, b holder) int { return strings.Compare(a.repo, b.repo) })
	for _, h := range found {
		slices.Sort(h.digests)
	}
	return found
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
// manifest digest of the path, and returns the upstream repository to fetch
// it from: the first, in byte order, of the set's repositories of that path
// that names the digest or holds an index that lists it. The upstream is
// asked for manifests of the device's own set alone, never for the digest
// asked for. A repository whose manifests cannot be read is passed over,
// and its failure is the answer only when no other qualifies.
func (f *Front) mayFetch(ctx context.Context, set []string, path, digest string) (string, *failure) {
	return firstHolding(set, path, func(h holder) (bool, *failure) {
		if slices.Contains(h.digests, digest) {
			return true, nil
		}
		return f.listing(ctx, h.repo, h.digests, digest, lists)
	})
}

// firstHolding returns the first, in byte order, of the repositories of set
// whose path is path that holds what it is asked for: what holds says.
// Without one it returns the first failure of holds, with its repository,
// and otherwise the refusal of what the set does not name.
func firstHolding(set []string, path string, holds func(holder) (bool, *failure)) (string, *failure) {
	var failedRepo string
	var failed *failure
	for _, h := range holders(set, path) {
		held, err := holds(h)
		switch {
		case held:
			return h.repo, nil
		case err != nil && failed == nil:
			failedRepo, failed = h.repo, err
		}
	}
	if failed != nil {
		return failedRepo, failed
	}
	return "", denied()
}

// serveManifest answers a GET or HEAD of a manifest for the device did.
func (f *Front) serveManifest(w http.ResponseWriter, r *http.Request, req v2Request, did string) {
	set, known := f.data.images(did)
	var m *manifest
	failed := func() *failure {
		if !known {
			return notReady()
		}
		if !catalog.ValidDigest(req.reference) {
			return &failure{status: http.StatusForbidden, code: codeDenied, reason: reasonTag,
				message: "the front serves manifests by digest alone"}
		}
		var failed *failure
		if req.upstream, failed = f.mayFetch(r.Context(), set, req.name, req.reference); failed != nil {
			return failed
		}
		m, failed = f.load(r.Context(), req.upstream, req.reference)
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
	w.Header().Set("Content-Length", strconv.Itoa(len(m.body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(m.body)
	}
	f.logRequest(req, answer{status: http.StatusOK, did: did})
}

// blobs are the config and the layers an image manifest names.
func blobs(m *manifest) []string { return m.blobs }

// mayFetchBlob decides whether a device whose image set is set may have
// the blob digest of the path, and returns the upstream repository to fetch
// it from: the first, in byte order, of the set's repositories of that path
// where it is the config or a layer of a manifest the device may fetch, one
// of its set or one an index of its set lists. The upstream is asked for
// manifests alone; a repository whose manifests cannot be read is passed
// over, as mayFetch does.
func (f *Front) mayFetchBlob(ctx context.Context, set []string, path, digest string) (string, *failure) {
	return firstHolding(set, path, func(h holder) (bool, *failure) {
		return f.names(ctx, h.repo, h.digests, digest)
	})
}

// names says whether a manifest the digests of the repository repo name,
// or one an index of them lists, names the blob digest.
func (f *Front) names(ctx context.Context, repo string, digests []string, digest string) (bool, *failure) {
	named, failed := f.listing(ctx, repo, digests, digest, blobs)
	if failed != nil || named {
		return named, failed
	}
	// Not of an image of the set itself: of one an index of the set lists.
	var listed []string
	for _, index := range digests {
		m, failed := f.load(ctx, repo, index)
		switch {
		case failed != nil && failed.reason == reasonNotFound:
		case failed != nil:
			return false, failed
		default:
			listed = append(listed, m.lists...)
		}
	}
	slices.Sort(listed)
	return f.listing(ctx, repo, slices.Compact(listed), digest, blobs)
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
		if !catalog.ValidDigest(req.reference) {
			return denied()
		}
		var failed *failure
		if req.upstream, failed = f.mayFetchBlob(ctx, set, req.name, req.reference); failed != nil {
			return failed
		}
		header := http.Header{}
		for _, name := range []string{"Range", "If-Range"} {
			if values := r.Header.Values(name); len(values) > 0 {
				header[name] = values
			}
		}
		host, path, _ := strings.Cut(req.upstream, "/")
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
