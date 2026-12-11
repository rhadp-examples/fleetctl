// Package kubetest holds what the tests of a fake Kubernetes API share: the
// service account directory a client of the fake reads, and the fake's JSON
// and Status answers. Only tests import it.
package kubetest

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// ServiceAccountDir writes a service account directory for the fake API srv,
// as a pod finds one: token, the PEM of srv's certificate as ca.crt, and
// namespace with a trailing newline. It returns the directory, which the
// test removes when it ends.
func ServiceAccountDir(t testing.TB, srv *httptest.Server, namespace, token string) string {
	t.Helper()
	dir := t.TempDir()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	for name, content := range map[string][]byte{
		"token":     []byte(token),
		"ca.crt":    caPEM,
		"namespace": []byte(namespace + "\n"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// WriteJSON answers with code and v as JSON.
func WriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteStatus answers with code and a Kubernetes Status object of failure
// with reason and message.
func WriteStatus(w http.ResponseWriter, code int, reason, message string) {
	WriteJSON(w, code, map[string]any{
		"kind": "Status", "apiVersion": "v1", "status": "Failure",
		"message": message, "reason": reason, "code": code,
	})
}
