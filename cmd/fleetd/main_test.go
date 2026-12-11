package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/bootstrap"
	"github.com/txsvc/fleetctl/internal/kube"
	"github.com/txsvc/fleetctl/internal/kube/kubetest"
)

// The fake API's namespace and service account token.
const (
	testNamespace           = "fleet-test"
	testServiceAccountToken = "sa-token-of-the-job"
)

// testSecretsPath is where the fake API keeps the namespace's Secrets.
const testSecretsPath = "/api/v1/namespaces/" + testNamespace + "/secrets"

// secretsAPI is a Kubernetes API that stores the Secrets of one namespace.
// Its POSTs can be made to fail.
type secretsAPI struct {
	srv *httptest.Server

	mu      sync.Mutex
	secrets map[string]map[string]any
	// postStatus, when not 0, is what every POST is answered.
	postStatus int
	// hangPost makes every POST wait until the client gives up.
	hangPost bool
}

func newSecretsAPI(t *testing.T) *secretsAPI {
	t.Helper()
	api := &secretsAPI{secrets: map[string]map[string]any{}}
	api.srv = httptest.NewTLSServer(http.HandlerFunc(api.serve))
	t.Cleanup(api.srv.Close)
	return api
}

func (a *secretsAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer "+testServiceAccountToken {
		kubetest.WriteStatus(w, http.StatusUnauthorized, "Unauthorized", "Unauthorized")
		return
	}
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, testSecretsPath+"/"):
		name := strings.TrimPrefix(r.URL.Path, testSecretsPath+"/")
		secret, ok := a.secrets[name]
		if !ok {
			kubetest.WriteStatus(w, http.StatusNotFound, "NotFound", `secrets "`+name+`" not found`)
			return
		}
		kubetest.WriteJSON(w, http.StatusOK, secret)
	case r.Method == http.MethodPost && r.URL.Path == testSecretsPath:
		if a.hangPost {
			// The server sees the client go only once the body was read.
			_, _ = io.Copy(io.Discard, r.Body)
			a.mu.Unlock()
			<-r.Context().Done()
			a.mu.Lock()
			return
		}
		if a.postStatus != 0 {
			kubetest.WriteStatus(w, a.postStatus, "Forbidden", `secrets is forbidden: User "system:serviceaccount:`+testNamespace+`:fleetd-bootstrap" cannot create resource "secrets"`)
			return
		}
		var secret map[string]any
		if err := json.NewDecoder(r.Body).Decode(&secret); err != nil {
			kubetest.WriteStatus(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		name, _ := secret["metadata"].(map[string]any)["name"].(string)
		a.secrets[name] = secret
		kubetest.WriteJSON(w, http.StatusCreated, secret)
	default:
		kubetest.WriteStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method+" "+r.URL.Path)
	}
}

func (a *secretsAPI) setFailure(postStatus int, hang bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.postStatus, a.hangPost = postStatus, hang
}

func (a *secretsAPI) deleteSecret(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.secrets, name)
}

// adminToken is the token in the Secret fleetd-admin-token, "" without one.
func (a *secretsAPI) adminToken(t *testing.T) string {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	secret, ok := a.secrets[bootstrap.SecretName]
	if !ok {
		return ""
	}
	data, _ := secret["data"].(map[string]any)
	encoded, _ := data[bootstrap.SecretKey].(string)
	token, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(token) == 0 {
		t.Fatalf("Secret key %s = %q: not a base64 token (%v)", bootstrap.SecretKey, encoded, err)
	}
	return string(token)
}

// bootstrapJob is what a run of `fleetd bootstrap` finds in its pod: the
// volume, a fake Kubernetes API and the service account for it.
type bootstrapJob struct {
	volume string
	api    *secretsAPI
}

func (j *bootstrapJob) tokenFile() string { return filepath.Join(j.volume, "admin_token") }

// newBootstrapJob makes an empty volume and a fake API, sets ADMIN_EMAIL, and
// has `fleetd bootstrap` reach that API, each request bounded to timeout.
func newBootstrapJob(t *testing.T, timeout time.Duration) *bootstrapJob {
	t.Helper()
	api := newSecretsAPI(t)
	volume := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", volume)
	t.Setenv("FLEETD_DB", "")
	t.Setenv("ADMIN_EMAIL", "admin@example.invalid")
	pod := bootstrapKube
	t.Cleanup(func() { bootstrapKube = pod })
	bootstrapKube = kube.Config{
		ServiceAccountDir: kubetest.ServiceAccountDir(t, api.srv, testNamespace, testServiceAccountToken),
		Host:              strings.TrimPrefix(api.srv.URL, "https://"),
		Timeout:           timeout,
	}
	return &bootstrapJob{volume: volume, api: api}
}

// run runs the command `fleetd bootstrap` once, as main does, and returns
// its exit code and what it wrote to stdout and stderr.
func (j *bootstrapJob) run(t *testing.T, args ...string) (exit int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	args = append([]string{"bootstrap", "--db", filepath.Join(j.volume, "fleetd.db")}, args...)
	exit = run(args, &out, &errOut)
	return exit, out.String(), errOut.String()
}

// assertFailed fails the test unless a run ended with exit code 1 and an
// error on stderr, after the command's name, that says every one of want.
func assertFailed(t *testing.T, exit int, stderr string, want ...string) {
	t.Helper()
	if exit != 1 {
		t.Errorf("exit code = %d, want 1; stderr: %s", exit, stderr)
	}
	if !strings.Contains(stderr, "fleetd bootstrap: ") {
		t.Errorf("stderr %q does not name the command", stderr)
	}
	for _, w := range want {
		if !strings.Contains(stderr, w) {
			t.Errorf("stderr %q does not say %q", stderr, w)
		}
	}
}

func TestBootstrapCommandExitsZeroOnceTheSecretHoldsTheAdminToken(t *testing.T) {
	j := newBootstrapJob(t, time.Second)

	exit, stdout, stderr := j.run(t)

	if exit != 0 {
		t.Fatalf("exit code = %d, want 0; stderr: %s", exit, stderr)
	}
	token := j.api.adminToken(t)
	if token == "" {
		t.Fatalf("no Secret %s at the API after exit 0", bootstrap.SecretName)
	}
	if strings.Contains(stdout+stderr, token) {
		t.Errorf("the output shows the admin token: %s%s", stdout, stderr)
	}
}

func TestBootstrapCommandExitsZeroWhenTheSecretExists(t *testing.T) {
	j := newBootstrapJob(t, time.Second)
	if exit, _, stderr := j.run(t); exit != 0 {
		t.Fatalf("first bootstrap: exit code = %d; stderr: %s", exit, stderr)
	}
	token := j.api.adminToken(t)

	for i := range 2 {
		exit, stdout, stderr := j.run(t)
		if exit != 0 {
			t.Errorf("bootstrap %d with the Secret present: exit code = %d, want 0; stderr: %s", i+1, exit, stderr)
		}
		if !strings.Contains(stderr, "nothing to do") {
			t.Errorf("bootstrap %d with the Secret present: stderr %q does not say that there was nothing to do", i+1, stderr)
		}
		if strings.Contains(stdout+stderr, token) {
			t.Errorf("the output shows the admin token: %s%s", stdout, stderr)
		}
	}
	if got := j.api.adminToken(t); got != token {
		t.Error("the Secret's token changed")
	}
}

func TestBootstrapCommandExitsOneAndSaysTheSecretIsMissingAfterTheFirstStart(t *testing.T) {
	j := newBootstrapJob(t, time.Second)
	if exit, _, stderr := j.run(t); exit != 0 {
		t.Fatalf("first bootstrap: exit code = %d; stderr: %s", exit, stderr)
	}
	j.api.deleteSecret(bootstrap.SecretName)

	exit, _, stderr := j.run(t)

	assertFailed(t, exit, stderr, "first start", bootstrap.SecretName, "missing")
	if j.api.adminToken(t) != "" {
		t.Error("a Secret was written")
	}
}

func TestBootstrapCommandExitsOneAndNamesAdminEmailWithoutOne(t *testing.T) {
	j := newBootstrapJob(t, time.Second)
	t.Setenv("ADMIN_EMAIL", "")

	exit, _, stderr := j.run(t)

	assertFailed(t, exit, stderr, "ADMIN_EMAIL")
	if j.api.adminToken(t) != "" {
		t.Error("a Secret was written")
	}
}

func TestBootstrapCommandExitsOneWhenTheSecretCannotBeStoredAndZeroOnTheNextRun(t *testing.T) {
	for _, tc := range []struct {
		name       string
		postStatus int
		hang       bool
		want       string
	}{
		{name: "the API answers 403", postStatus: http.StatusForbidden, want: "403"},
		{name: "the API does not answer", hang: true, want: "did not answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newBootstrapJob(t, 200*time.Millisecond)
			j.api.setFailure(tc.postStatus, tc.hang)

			exit, stdout, stderr := j.run(t)

			assertFailed(t, exit, stderr, tc.want, bootstrap.SecretName)
			raw, err := os.ReadFile(j.tokenFile())
			if err != nil || len(bytes.TrimSpace(raw)) == 0 {
				t.Fatalf("the token file after the failure: %v (%d bytes)", err, len(raw))
			}
			kept := strings.TrimSpace(string(raw))
			if strings.Contains(stdout+stderr, kept) {
				t.Errorf("the output shows the admin token: %s%s", stdout, stderr)
			}

			j.api.setFailure(0, false)
			exit, stdout, stderr = j.run(t)
			if exit != 0 {
				t.Fatalf("bootstrap with the API working: exit code = %d, want 0; stderr: %s", exit, stderr)
			}
			if got := j.api.adminToken(t); got != kept {
				t.Error("the Secret does not hold the token the first run made")
			}
			if strings.Contains(stdout+stderr, kept) {
				t.Errorf("the output shows the admin token: %s%s", stdout, stderr)
			}
			if _, err := os.Stat(j.tokenFile()); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the token file %s is still there: %v", j.tokenFile(), err)
			}
		})
	}
}

func TestBootstrapCommandExitsTwoOnAMisusedFlag(t *testing.T) {
	j := newBootstrapJob(t, time.Second)

	for _, args := range [][]string{{"--no-such-flag"}, {"stray"}} {
		exit, _, stderr := j.run(t, args...)
		if exit != 2 {
			t.Errorf("fleetd bootstrap %v: exit code = %d, want 2; stderr: %s", args, exit, stderr)
		}
		if stderr == "" {
			t.Errorf("fleetd bootstrap %v: nothing on stderr", args)
		}
	}
	if j.api.adminToken(t) != "" {
		t.Error("a Secret was written")
	}
}
