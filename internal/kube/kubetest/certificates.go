package kubetest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// certificatesToken is the token of the service account a Certificates fake
// writes, and the only one it answers.
const certificatesToken = "token-of-the-fake-certificates"

// certificateGeneration is the generation of every Certificate a Certificates
// fake holds.
const certificateGeneration = 3

// Condition is one condition of a Certificate's status, as a client wrote
// it.
type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	LastTransitionTime string `json:"lastTransitionTime"`
	ObservedGeneration int64  `json:"observedGeneration"`
}

// StatusUpdate is one update of a Certificate's status a Certificates fake
// received: a PUT on the Certificate's subresource status.
type StatusUpdate struct {
	// At is when it arrived, by the clock the fake was made with.
	At time.Time
	// Code is the HTTP status it was answered with.
	Code int
	// Conditions are the conditions of the status it carried.
	Conditions []Condition
}

// Condition returns the condition of the type typ the update carried, and
// whether it carried one.
func (u StatusUpdate) Condition(typ string) (Condition, bool) {
	for _, c := range u.Conditions {
		if c.Type == typ {
			return c, true
		}
	}
	return Condition{}, false
}

// Certificates is a fake Kubernetes API that holds cert-manager Certificates
// of one namespace and plays cert-manager for them: a Certificate whose
// status is updated with the condition Issuing "True" is issued anew at
// once, unless the fake holds that back. It answers a read of a Certificate
// and an update of its status, with the token of its service account, and
// nothing else, but for the Routes added to it (AddRoute). It is safe for
// concurrent use.
type Certificates struct {
	// Host is the fake's host:port and Dir its service account directory:
	// what a client is configured with.
	Host string
	Dir  string
	// Generation is the generation of every Certificate the fake holds.
	Generation int64

	namespace string
	now       func() time.Time

	mu      sync.Mutex
	objects map[string]map[string]any
	// refuse is how many more status updates of each Certificate are
	// answered 503, and hold says that an accepted one issues nothing.
	refuse     map[string]int
	hold       bool
	reads      map[string]int
	updates    map[string][]StatusUpdate
	unexpected []string
	// routes are the Routes added to the fake, each with what fills it, how
	// often it was read and the updates it received.
	routes map[string]*route
}

// NewCertificates starts a fake API with the Certificates names in
// namespace, each issued two days ago and Ready. now is the clock the fake
// notes the arrival of a status update by, time.Now when nil: a test gives
// it the clock it moves. The fake stops when the test ends.
func NewCertificates(t testing.TB, namespace string, now func() time.Time, names ...string) *Certificates {
	t.Helper()
	if now == nil {
		now = time.Now
	}
	c := &Certificates{
		Generation: certificateGeneration, namespace: namespace, now: now,
		objects: map[string]map[string]any{}, refuse: map[string]int{},
		reads: map[string]int{}, updates: map[string][]StatusUpdate{},
		routes: map[string]*route{},
	}
	issued := time.Now().Add(-48 * time.Hour).UTC()
	for _, name := range names {
		c.objects[name] = map[string]any{
			"apiVersion": "cert-manager.io/v1",
			"kind":       "Certificate",
			"metadata": map[string]any{
				"name": name, "namespace": namespace, "generation": certificateGeneration, "resourceVersion": "1",
			},
			"spec": map[string]any{"secretName": name + "-tls", "commonName": name},
			"status": map[string]any{
				"conditions": []any{map[string]any{
					"type": "Ready", "status": "True", "reason": "Ready",
					"message":            "Certificate is up to date and has not expired",
					"lastTransitionTime": issued.Format(time.RFC3339), "observedGeneration": certificateGeneration,
				}},
				"notBefore":   issued.Format(time.RFC3339),
				"notAfter":    issued.Add(90 * 24 * time.Hour).Format(time.RFC3339),
				"renewalTime": issued.Add(60 * 24 * time.Hour).Format(time.RFC3339),
				"revision":    1,
			},
		}
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(c.serve))
	t.Cleanup(srv.Close)
	c.Host = strings.TrimPrefix(srv.URL, "https://")
	c.Dir = ServiceAccountDir(t, srv, namespace, certificatesToken)
	return c
}

// Refuse has the fake answer the next n status updates of each Certificate
// with 503, as an API that cannot be reached answers.
func (c *Certificates) Refuse(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name := range c.objects {
		c.refuse[name] = n
	}
}

// Hold says whether the fake holds issuing back: while it does, it accepts a
// status update and issues nothing for it, as a cert-manager that does not
// issue.
func (c *Certificates) Hold(hold bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = hold
}

// Updates returns the status updates of the Certificate name so far, in the
// order they arrived.
func (c *Certificates) Updates(name string) []StatusUpdate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.updates[name])
}

// Reads is how often the Certificate name was read so far.
func (c *Certificates) Reads(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads[name]
}

// Unexpected returns every request so far that was neither a read of a
// Certificate nor an update of its status, nor a read or an update of a Route
// added to the fake, with the service account's token, each as its method and
// path.
func (c *Certificates) Unexpected() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.unexpected)
}

// Status returns the status of the Certificate name as the fake holds it
// now.
func (c *Certificates) Status(t testing.TB, name string) map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	object, ok := c.objects[name]
	if !ok {
		t.Fatalf("the fake API holds no Certificate %s", name)
	}
	raw, err := json.Marshal(object["status"])
	if err != nil {
		t.Fatal(err)
	}
	var status map[string]any
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	return status
}

// serve answers one request.
func (c *Certificates) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if name, ok := strings.CutPrefix(r.URL.Path, "/apis/route.openshift.io/v1/namespaces/"+c.namespace+"/routes/"); ok &&
		c.routes[name] != nil && r.Header.Get("Authorization") == "Bearer "+certificatesToken {
		c.serveRoute(w, r, name)
		return
	}
	collection := "/apis/cert-manager.io/v1/namespaces/" + c.namespace + "/certificates/"
	rest, ok := strings.CutPrefix(r.URL.Path, collection)
	name, status := strings.TrimSuffix(rest, "/status"), strings.HasSuffix(rest, "/status")
	object := c.objects[name]
	switch {
	case r.Header.Get("Authorization") != "Bearer "+certificatesToken:
		c.unexpected = append(c.unexpected, r.Method+" "+r.URL.Path+" without the service account's token")
		WriteStatus(w, http.StatusUnauthorized, "Unauthorized", "Unauthorized")
	case !ok || strings.Contains(name, "/"):
		c.unexpected = append(c.unexpected, r.Method+" "+r.URL.Path)
		WriteStatus(w, http.StatusNotFound, "NotFound", "the fake holds Certificates of "+c.namespace+" alone")
	case object == nil:
		c.unexpected = append(c.unexpected, r.Method+" "+r.URL.Path)
		WriteStatus(w, http.StatusNotFound, "NotFound", fmt.Sprintf("certificates.cert-manager.io %q not found", name))
	case r.Method == http.MethodGet && !status:
		c.reads[name]++
		WriteJSON(w, http.StatusOK, object)
	case r.Method == http.MethodPut && status:
		c.update(w, r, name, object)
	default:
		c.unexpected = append(c.unexpected, r.Method+" "+r.URL.Path)
		WriteStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "the fake takes a GET of a Certificate and a PUT of its status")
	}
}

// update takes the status of a PUT on the Certificate name, as the API does:
// whatever else the object carries is ignored, and an object of another
// resource version than the one held is a conflict.
func (c *Certificates) update(w http.ResponseWriter, r *http.Request, name string, object map[string]any) {
	update := StatusUpdate{At: c.now()}
	answer := func(code int, reason, message string) {
		update.Code = code
		c.updates[name] = append(c.updates[name], update)
		if code == http.StatusOK {
			WriteJSON(w, code, object)
			return
		}
		WriteStatus(w, code, reason, message)
	}
	raw, _ := io.ReadAll(r.Body)
	var sent struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Status map[string]any `json:"status"`
	}
	var conditions struct {
		Status struct {
			Conditions []Condition `json:"conditions"`
		} `json:"status"`
	}
	if json.Unmarshal(raw, &sent) != nil || json.Unmarshal(raw, &conditions) != nil || sent.Status == nil ||
		r.Header.Get("Content-Type") != "application/json" {
		answer(http.StatusBadRequest, "BadRequest", "the body is no Certificate with a status, sent as application/json")
		return
	}
	update.Conditions = conditions.Status.Conditions
	if c.refuse[name] > 0 {
		c.refuse[name]--
		answer(http.StatusServiceUnavailable, "ServiceUnavailable", "the fake refuses this update")
		return
	}
	metadata := object["metadata"].(map[string]any)
	held := metadata["resourceVersion"].(string)
	if sent.Metadata.ResourceVersion != held {
		answer(http.StatusConflict, "Conflict", "the object has been modified; please apply your changes to the latest version and try again")
		return
	}
	version, _ := strconv.Atoi(held)
	metadata["resourceVersion"] = strconv.Itoa(version + 1)
	object["status"] = sent.Status
	answer(http.StatusOK, "", "")
	if issuing, ok := update.Condition("Issuing"); ok && issuing.Status == "True" && !c.hold {
		c.issue(object)
	}
}

// issue does what cert-manager does for a Certificate it was asked to issue
// anew: the certificate is from now, the revision one more, and the
// condition Issuing is "False".
func (c *Certificates) issue(object map[string]any) {
	now := time.Now().UTC()
	status := object["status"].(map[string]any)
	status["notBefore"] = now.Format(time.RFC3339)
	status["notAfter"] = now.Add(90 * 24 * time.Hour).Format(time.RFC3339)
	status["renewalTime"] = now.Add(60 * 24 * time.Hour).Format(time.RFC3339)
	revision, _ := status["revision"].(float64)
	status["revision"] = revision + 1
	conditions, _ := status["conditions"].([]any)
	for _, raw := range conditions {
		if condition, ok := raw.(map[string]any); ok && condition["type"] == "Issuing" {
			condition["status"], condition["reason"] = "False", "Issued"
			condition["message"] = "The certificate has been successfully issued"
			condition["lastTransitionTime"] = now.Format(time.RFC3339)
		}
	}
}
