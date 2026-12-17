package kubetest

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
)

// route is a Route a Certificates fake holds: the object, what fills its
// certificate and key, and what was asked of it.
type route struct {
	object  map[string]any
	fill    func() (cert, key string)
	reads   int
	updates []RouteUpdate
}

// RouteUpdate is one update of a Route a Certificates fake received: a PUT on
// the Route.
type RouteUpdate struct {
	// Code is the HTTP status it was answered with.
	Code int
	// Spec is the Route's spec as it was sent.
	Spec map[string]any
}

// TLS returns the spec's tls the update carried, nil when it carried none.
func (u RouteUpdate) TLS() map[string]any {
	tls, _ := u.Spec["tls"].(map[string]any)
	return tls
}

// AddRoute adds the Route name of the fake's namespace, for the host
// <name>.apps.example.com and edge-terminated, with the certificate and key
// fill returns, and has the fake play cert-manager's openshift-routes
// controller for it: when an update leaves the Route without a certificate
// or a key, the fake fills both anew from fill at once, as the controller
// fills a Route from the Secret of the Route's Certificate. The fake answers
// a read and an update of the Route.
func (c *Certificates) AddRoute(name string, fill func() (cert, key string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cert, key := fill()
	c.routes[name] = &route{fill: fill, object: map[string]any{
		"apiVersion": "route.openshift.io/v1",
		"kind":       "Route",
		"metadata":   map[string]any{"name": name, "namespace": c.namespace, "resourceVersion": "1"},
		"spec": map[string]any{
			"host": name + ".apps.example.com",
			"to":   map[string]any{"kind": "Service", "name": name},
			"tls":  map[string]any{"termination": "edge", "certificate": cert, "key": key},
		},
	}}
}

// RouteCertificate returns the certificate the Route name holds now, as PEM.
func (c *Certificates) RouteCertificate(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	tls, _ := c.routes[name].object["spec"].(map[string]any)["tls"].(map[string]any)
	cert, _ := tls["certificate"].(string)
	return cert
}

// RouteReads is how often the Route name was read so far.
func (c *Certificates) RouteReads(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.routes[name].reads
}

// RouteUpdates returns the updates of the Route name so far, in the order
// they arrived.
func (c *Certificates) RouteUpdates(name string) []RouteUpdate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.routes[name].updates)
}

// serveRoute answers a request for the Route name, which the fake holds; the
// caller holds the lock.
func (c *Certificates) serveRoute(w http.ResponseWriter, r *http.Request, name string) {
	rt := c.routes[name]
	switch r.Method {
	case http.MethodGet:
		rt.reads++
		WriteJSON(w, http.StatusOK, rt.object)
	case http.MethodPut:
		c.updateRoute(w, r, rt)
	default:
		c.unexpected = append(c.unexpected, r.Method+" "+r.URL.Path)
		WriteStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "the fake takes a GET and a PUT of a Route")
	}
}

// updateRoute takes the spec of a PUT on the Route rt, as the API does: an
// object of another resource version than the one held is a conflict. A
// spec left without a certificate or a key is filled anew.
func (c *Certificates) updateRoute(w http.ResponseWriter, r *http.Request, rt *route) {
	raw, _ := io.ReadAll(r.Body)
	var sent struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Spec map[string]any `json:"spec"`
	}
	update := RouteUpdate{}
	answer := func(code int, reason, message string) {
		update.Code = code
		rt.updates = append(rt.updates, update)
		if code == http.StatusOK {
			WriteJSON(w, code, rt.object)
			return
		}
		WriteStatus(w, code, reason, message)
	}
	if json.Unmarshal(raw, &sent) != nil || sent.Spec == nil || r.Header.Get("Content-Type") != "application/json" {
		answer(http.StatusBadRequest, "BadRequest", "the body is no Route with a spec, sent as application/json")
		return
	}
	update.Spec = sent.Spec
	metadata := rt.object["metadata"].(map[string]any)
	held := metadata["resourceVersion"].(string)
	if sent.Metadata.ResourceVersion != held {
		answer(http.StatusConflict, "Conflict", "the object has been modified; please apply your changes to the latest version and try again")
		return
	}
	version, _ := strconv.Atoi(held)
	metadata["resourceVersion"] = strconv.Itoa(version + 1)
	// The spec is kept as a copy of its own, so the update keeps what was
	// sent.
	var spec map[string]any
	_ = json.Unmarshal(raw, &struct {
		Spec *map[string]any `json:"spec"`
	}{&spec})
	if tls, _ := spec["tls"].(map[string]any); tls != nil && (tls["certificate"] == nil || tls["certificate"] == "" || tls["key"] == nil || tls["key"] == "") {
		tls["certificate"], tls["key"] = rt.fill()
	}
	rt.object["spec"] = spec
	answer(http.StatusOK, "", "")
}
