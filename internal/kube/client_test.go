package kube_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/kube"
	"github.com/txsvc/fleetctl/internal/pki"
)

// serviceAccountToken is the token of the service account the tests write.
const serviceAccountToken = "sa-token-of-the-test"

// serviceAccount writes a service account directory for srv: its token, the
// PEM of srv's certificate as ca.crt and namespace, and returns the
// directory.
func serviceAccount(t *testing.T, srv *httptest.Server, namespace string) string {
	t.Helper()
	dir := t.TempDir()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	for name, content := range map[string][]byte{
		"token":     []byte(serviceAccountToken),
		"ca.crt":    caPEM,
		"namespace": []byte(namespace + "\n"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// hostOf is the host:port srv listens on.
func hostOf(srv *httptest.Server) string {
	return strings.TrimPrefix(srv.URL, "https://")
}

// writeStatus answers with a Kubernetes Status object.
func writeStatus(w http.ResponseWriter, code int, reason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind": "Status", "apiVersion": "v1", "status": "Failure",
		"message": message, "reason": reason, "code": code,
	})
}

// request is one request a fake API received.
type request struct {
	method, path, auth, contentType string
	body                            map[string]any
}

func TestClientSendsJSONRequestsWithTheServiceAccountTokenAndDecodesTheAnswer(t *testing.T) {
	got := make(chan request, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := request{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type")}
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			if err := json.Unmarshal(raw, &req.body); err != nil {
				t.Errorf("body %q: %v", raw, err)
			}
		}
		got <- req
		w.Header().Set("Content-Type", "application/json")
		status := http.StatusOK
		if r.Method == http.MethodPost {
			status = http.StatusCreated
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"metadata":{"name":"answered"}}`)
	}))
	defer srv.Close()
	c := kube.New(kube.Config{ServiceAccountDir: serviceAccount(t, srv, "fleet"), Host: hostOf(srv)})

	type object struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	const path = "/api/v1/namespaces/fleet/secrets"
	for _, tc := range []struct {
		method string
		call   func(out *object) error
	}{
		{http.MethodGet, func(out *object) error { return c.Get(context.Background(), path+"/one", out) }},
		{http.MethodPost, func(out *object) error {
			return c.Post(context.Background(), path, map[string]any{"kind": "Secret"}, out)
		}},
		{http.MethodDelete, func(*object) error { return c.Delete(context.Background(), path+"/one") }},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var out object
			if err := tc.call(&out); err != nil {
				t.Fatalf("%s: %v", tc.method, err)
			}
			req := <-got
			if req.method != tc.method {
				t.Errorf("method = %s, want %s", req.method, tc.method)
			}
			if req.auth != "Bearer "+serviceAccountToken {
				t.Errorf("Authorization = %q, want the service account's token as bearer", req.auth)
			}
			if tc.method == http.MethodPost {
				if req.path != path {
					t.Errorf("path = %s, want %s", req.path, path)
				}
				if req.contentType != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", req.contentType)
				}
				if req.body["kind"] != "Secret" {
					t.Errorf("body = %v, want the object posted", req.body)
				}
			}
			if tc.method != http.MethodDelete && out.Metadata.Name != "answered" {
				t.Errorf("decoded answer = %+v, want the API's object", out)
			}
		})
	}
}

func TestClientReadsTheNamespaceOfItsServiceAccount(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	c := kube.New(kube.Config{ServiceAccountDir: serviceAccount(t, srv, "fleet-ns"), Host: hostOf(srv)})
	ns, err := c.Namespace()
	if err != nil {
		t.Fatal(err)
	}
	if ns != "fleet-ns" {
		t.Errorf("Namespace() = %q, want fleet-ns", ns)
	}
}

func TestClientReportsAnAnswerThatIsNotASuccessWithItsStatusAndMessage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		handler      http.HandlerFunc
		code         int
		reason       string
		message      string
		wantNotFound bool
	}{
		{
			name: "forbidden",
			handler: func(w http.ResponseWriter, r *http.Request) {
				writeStatus(w, http.StatusForbidden, "Forbidden", `secrets is forbidden: User "system:serviceaccount:fleet:x" cannot create resource "secrets"`)
			},
			code: 403, reason: "Forbidden", message: "secrets is forbidden",
		},
		{
			name: "not found",
			handler: func(w http.ResponseWriter, r *http.Request) {
				writeStatus(w, http.StatusNotFound, "NotFound", `secrets "one" not found`)
			},
			code: 404, reason: "NotFound", message: `secrets "one" not found`, wantNotFound: true,
		},
		{
			name: "not a Status",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "upstream connect error", http.StatusBadGateway)
			},
			code: 502, message: "upstream connect error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(tc.handler)
			defer srv.Close()
			c := kube.New(kube.Config{ServiceAccountDir: serviceAccount(t, srv, "fleet"), Host: hostOf(srv)})

			err := c.Get(context.Background(), "/api/v1/namespaces/fleet/secrets/one", nil)
			var apiErr *kube.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error = %v, want a *kube.APIError", err)
			}
			if apiErr.StatusCode != tc.code || apiErr.Reason != tc.reason || !strings.Contains(apiErr.Message, tc.message) {
				t.Errorf("APIError = %+v, want code %d, reason %q, message with %q", apiErr, tc.code, tc.reason, tc.message)
			}
			if apiErr.Method != http.MethodGet || apiErr.Path != "/api/v1/namespaces/fleet/secrets/one" {
				t.Errorf("APIError names %s %s, want the request", apiErr.Method, apiErr.Path)
			}
			for _, want := range []string{"GET", "/api/v1/namespaces/fleet/secrets/one", http.StatusText(tc.code), tc.message} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
			if got := kube.IsNotFound(err); got != tc.wantNotFound {
				t.Errorf("IsNotFound = %v, want %v", got, tc.wantNotFound)
			}
		})
	}
}

func TestClientGivesUpOnAnAPIThatDoesNotAnswerWithinItsTimeout(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server sees the client go only once the body was read.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := kube.New(kube.Config{ServiceAccountDir: serviceAccount(t, srv, "fleet"), Host: hostOf(srv), Timeout: 100 * time.Millisecond})

	start := time.Now()
	err := c.Post(context.Background(), "/api/v1/namespaces/fleet/secrets", map[string]any{}, nil)
	if err == nil {
		t.Fatal("Post succeeded against an API that does not answer")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Post returned after %s, want about its 100ms timeout", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "did not answer within 100ms") {
		t.Errorf("error = %v, want one that says the API did not answer within 100ms", err)
	}
}

func TestClientReadsTheServiceAccountAtEachRequest(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	dir := serviceAccount(t, srv, "fleet")
	tokenFile := filepath.Join(dir, "token")
	if err := os.Remove(tokenFile); err != nil {
		t.Fatal(err)
	}
	c := kube.New(kube.Config{ServiceAccountDir: dir, Host: hostOf(srv)})

	err := c.Get(context.Background(), "/api/v1/namespaces/fleet/secrets/one", nil)
	if err == nil || !strings.Contains(err.Error(), tokenFile) {
		t.Fatalf("error = %v, want one naming the missing %s", err, tokenFile)
	}

	if err := os.WriteFile(tokenFile, []byte(serviceAccountToken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), "/api/v1/namespaces/fleet/secrets/one", nil); err != nil {
		t.Errorf("Get after the token file appeared: %v", err)
	}
}

func TestClientRefusesAnAPIWhoseCertificateIsNotUnderTheServiceAccountCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the request reached an API the client must not trust")
	}))
	defer srv.Close()
	dir := serviceAccount(t, srv, "fleet")
	// The service account's CA is another one than the API's.
	other, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), other.CertPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	c := kube.New(kube.Config{ServiceAccountDir: dir, Host: hostOf(srv)})

	err = c.Get(context.Background(), "/api/v1/namespaces/fleet/secrets/one", nil)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("error = %v, want a certificate error", err)
	}
}

func TestClientTakesTheAPIAddressFromThePodsEnvironment(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	dir := serviceAccount(t, srv, "fleet")
	host, port, _ := strings.Cut(hostOf(srv), ":")

	t.Run("set", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", host)
		t.Setenv("KUBERNETES_SERVICE_PORT", port)
		if err := kube.New(kube.Config{ServiceAccountDir: dir}).Get(context.Background(), "/api", nil); err != nil {
			t.Errorf("Get: %v", err)
		}
	})
	t.Run("unset", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		err := kube.New(kube.Config{ServiceAccountDir: dir}).Get(context.Background(), "/api", nil)
		if err == nil || !strings.Contains(err.Error(), "KUBERNETES_SERVICE_HOST") {
			t.Errorf("error = %v, want one naming KUBERNETES_SERVICE_HOST", err)
		}
	})
}
