package bootstrap_test

import (
	"bytes"
	"context"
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

	"github.com/rhadp/fleetctl/internal/bootstrap"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/kube"
	"github.com/rhadp/fleetctl/internal/kube/kubetest"
)

// The fake API's namespace and service account token.
const (
	namespace           = "fleet-test"
	serviceAccountToken = "sa-token-of-the-job"
)

// secretsPath is where the fake API keeps the namespace's Secrets.
const secretsPath = "/api/v1/namespaces/" + namespace + "/secrets"

// fakeAPI is a Kubernetes API that stores the Secrets of one namespace and
// records the requests it gets. Its POSTs can be made to fail.
type fakeAPI struct {
	srv *httptest.Server

	mu       sync.Mutex
	secrets  map[string]map[string]any
	requests []string
	// postStatus, when not 0, is what every POST is answered.
	postStatus int
	// hangPost makes every POST wait until the client gives up.
	hangPost bool
	// loseAnswer makes every POST store the Secret and then wait until the
	// client gives up, as an answer lost on its way does.
	loseAnswer bool
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	api := &fakeAPI{secrets: map[string]map[string]any{}}
	api.srv = httptest.NewTLSServer(http.HandlerFunc(api.serve))
	t.Cleanup(api.srv.Close)
	return api
}

func (a *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.requests = append(a.requests, r.Method+" "+r.URL.Path)
	postStatus, hang, lose := a.postStatus, a.hangPost, a.loseAnswer
	a.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer "+serviceAccountToken {
		kubetest.WriteStatus(w, http.StatusUnauthorized, "Unauthorized", "Unauthorized")
		return
	}
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, secretsPath+"/"):
		a.mu.Lock()
		secret, ok := a.secrets[strings.TrimPrefix(r.URL.Path, secretsPath+"/")]
		a.mu.Unlock()
		if !ok {
			kubetest.WriteStatus(w, http.StatusNotFound, "NotFound", `secrets "`+strings.TrimPrefix(r.URL.Path, secretsPath+"/")+`" not found`)
			return
		}
		kubetest.WriteJSON(w, http.StatusOK, secret)
	case r.Method == http.MethodPost && r.URL.Path == secretsPath:
		if hang {
			// The server sees the client go only once the body was read.
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		if postStatus != 0 {
			kubetest.WriteStatus(w, postStatus, "Forbidden", `secrets is forbidden: User "system:serviceaccount:`+namespace+`:fleetd-bootstrap" cannot create resource "secrets"`)
			return
		}
		var secret map[string]any
		if err := json.NewDecoder(r.Body).Decode(&secret); err != nil {
			kubetest.WriteStatus(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		name, _ := secret["metadata"].(map[string]any)["name"].(string)
		a.mu.Lock()
		defer a.mu.Unlock()
		if _, ok := a.secrets[name]; ok {
			kubetest.WriteStatus(w, http.StatusConflict, "AlreadyExists", `secrets "`+name+`" already exists`)
			return
		}
		a.secrets[name] = secret
		if lose {
			a.mu.Unlock()
			<-r.Context().Done()
			a.mu.Lock()
			return
		}
		kubetest.WriteJSON(w, http.StatusCreated, secret)
	default:
		kubetest.WriteStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method+" "+r.URL.Path)
	}
}

// writes are the requests that would change something at the API.
func (a *fakeAPI) writes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, r := range a.requests {
		if !strings.HasPrefix(r, http.MethodGet+" ") {
			out = append(out, r)
		}
	}
	return out
}

func (a *fakeAPI) forgetRequests() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests = nil
}

func (a *fakeAPI) deleteSecret(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.secrets, name)
}

func (a *fakeAPI) setFailure(postStatus int, hang bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.postStatus, a.hangPost = postStatus, hang
}

func (a *fakeAPI) setLoseAnswer(lose bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.loseAnswer = lose
}

// adminToken is the token in the Secret fleetd-admin-token, and fails the
// test unless the Secret holds exactly the key admin-token.
func (a *fakeAPI) adminToken(t *testing.T) string {
	t.Helper()
	a.mu.Lock()
	secret, ok := a.secrets[bootstrap.SecretName]
	a.mu.Unlock()
	if !ok {
		t.Fatalf("no Secret %s at the API", bootstrap.SecretName)
	}
	data, _ := secret["data"].(map[string]any)
	if len(data) != 1 {
		t.Fatalf("Secret data = %v, want exactly the key %s", data, bootstrap.SecretKey)
	}
	encoded, _ := data[bootstrap.SecretKey].(string)
	token, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(token) == 0 {
		t.Fatalf("Secret key %s = %q: not a base64 token (%v)", bootstrap.SecretKey, encoded, err)
	}
	return string(token)
}

// volume is the directory a run of `fleetd bootstrap` works in, as the Job's
// volume: the database and apikit's configuration directory.
type volume struct {
	dir  string
	api  *fakeAPI
	log  *bytes.Buffer
	opts bootstrap.Options
}

func (v *volume) dbPath() string    { return filepath.Join(v.dir, "fleetd.db") }
func (v *volume) tokenFile() string { return filepath.Join(v.dir, "admin_token") }

// newVolume makes an empty volume, a fake API with a service account for
// it, and the options of a run on both with ADMIN_EMAIL set.
func newVolume(t *testing.T) *volume {
	t.Helper()
	api := newFakeAPI(t)
	sa := kubetest.ServiceAccountDir(t, api.srv, namespace, serviceAccountToken)
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("FLEETD_DB", "")
	t.Setenv("ADMIN_EMAIL", "admin@example.invalid")
	v := &volume{dir: dir, api: api, log: &bytes.Buffer{}}
	v.opts = bootstrap.Options{
		DBPath: v.dbPath(),
		Kube: kube.Config{
			ServiceAccountDir: sa,
			Host:              strings.TrimPrefix(api.srv.URL, "https://"),
			Timeout:           time.Second,
		},
		Log: v.log,
	}
	return v
}

// run runs `fleetd bootstrap` on the volume once.
func (v *volume) run(t *testing.T) error {
	t.Helper()
	return bootstrap.Run(context.Background(), v.opts)
}

// files maps every file on the volume to its content.
func (v *volume) files(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(v.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		out[path] = raw
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// assertNoFileHolds fails the test when a file on the volume contains token.
func (v *volume) assertNoFileHolds(t *testing.T, token string) {
	t.Helper()
	for path, raw := range v.files(t) {
		if bytes.Contains(raw, []byte(token)) {
			t.Errorf("%s holds the admin token", path)
		}
	}
}

// assertAuthenticatesAsAdmin starts the fleet service on the volume's
// database and creates a user with token, which only the admin may.
func (v *volume) assertAuthenticatesAsAdmin(t *testing.T, token string) {
	t.Helper()
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Dir: v.dir, AdminToken: token})
	svc.CreateLocalUser(t, "made-by-the-admin")
	svc.Stop(t)
}

func TestBootstrapDoesTheFirstStartAndPublishesTheAdminTokenAsASecret(t *testing.T) {
	v := newVolume(t)

	if err := v.run(t); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	if got, want := v.api.writes(), []string{"POST " + secretsPath}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("writes at the API = %v, want %v", got, want)
	}
	token := v.api.adminToken(t)
	v.assertNoFileHolds(t, token)
	if _, err := os.Stat(v.tokenFile()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the token file %s is still there: %v", v.tokenFile(), err)
	}
	if strings.Contains(v.log.String(), token) {
		t.Errorf("the output shows the admin token: %s", v.log)
	}
	v.assertAuthenticatesAsAdmin(t, token)
}

func TestBootstrapDoesNothingWhenTheSecretExists(t *testing.T) {
	v := newVolume(t)
	if err := v.run(t); err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}
	token := v.api.adminToken(t)
	before := v.files(t)
	v.api.forgetRequests()

	for i := range 2 {
		if err := v.run(t); err != nil {
			t.Fatalf("bootstrap %d with the Secret present: %v", i+1, err)
		}
	}

	if w := v.api.writes(); len(w) != 0 {
		t.Errorf("writes at the API = %v, want none", w)
	}
	if got := v.api.adminToken(t); got != token {
		t.Error("the Secret's token changed")
	}
	after := v.files(t)
	if len(after) != len(before) {
		t.Errorf("files on the volume: %d before, %d after", len(before), len(after))
	}
	for path, raw := range before {
		if !bytes.Equal(after[path], raw) {
			t.Errorf("%s changed", path)
		}
	}
}

func TestBootstrapRefusesToMakeASecondTokenWhenTheSecretIsMissingAfterTheFirstStart(t *testing.T) {
	v := newVolume(t)
	if err := v.run(t); err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}
	token := v.api.adminToken(t)
	v.api.deleteSecret(bootstrap.SecretName)
	before := v.files(t)
	v.api.forgetRequests()

	err := v.run(t)
	if err == nil {
		t.Fatal("bootstrap succeeded on a started database without the Secret")
	}
	for _, want := range []string{"first start", bootstrap.SecretName, "missing"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	if w := v.api.writes(); len(w) != 0 {
		t.Errorf("writes at the API = %v, want none", w)
	}
	after := v.files(t)
	if len(after) != len(before) {
		t.Errorf("files on the volume: %d before, %d after", len(before), len(after))
	}
	for path, raw := range before {
		if !bytes.Equal(after[path], raw) {
			t.Errorf("%s changed", path)
		}
	}
	v.assertAuthenticatesAsAdmin(t, token)
}

func TestBootstrapStartsNothingWithoutAnAdminEmail(t *testing.T) {
	v := newVolume(t)
	t.Setenv("ADMIN_EMAIL", "")

	err := v.run(t)
	if err == nil || !strings.Contains(err.Error(), "ADMIN_EMAIL") {
		t.Fatalf("error = %v, want one naming ADMIN_EMAIL", err)
	}
	if w := v.api.writes(); len(w) != 0 {
		t.Errorf("writes at the API = %v, want none", w)
	}
	if files := v.files(t); len(files) != 0 {
		t.Errorf("files on the volume = %v, want none: no database and no token", files)
	}
}

func TestBootstrapKeepsTheTokenWhenTheSecretCannotBeStoredAndPublishesItOnTheNextRun(t *testing.T) {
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
			v := newVolume(t)
			v.opts.Kube.Timeout = 200 * time.Millisecond
			v.api.setFailure(tc.postStatus, tc.hang)

			err := v.run(t)
			if err == nil {
				t.Fatal("bootstrap succeeded although the Secret was not stored")
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), bootstrap.SecretName) {
				t.Errorf("error %q does not name the failure (%q) and the Secret", err, tc.want)
			}
			info, statErr := os.Stat(v.tokenFile())
			if statErr != nil {
				t.Fatalf("the token file is gone after the failure: %v", statErr)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Errorf("the token file's mode = %v, want 0600", perm)
			}
			raw, readErr := os.ReadFile(v.tokenFile())
			if readErr != nil || len(raw) == 0 {
				t.Fatalf("reading the token file: %v (%d bytes)", readErr, len(raw))
			}
			kept := string(raw)
			if strings.Contains(err.Error(), kept) || strings.Contains(v.log.String(), kept) {
				t.Error("the error or the output shows the admin token")
			}

			v.api.setFailure(0, false)
			if err := v.run(t); err != nil {
				t.Fatalf("bootstrap with the API working: %v", err)
			}
			token := v.api.adminToken(t)
			if token != kept {
				t.Error("the Secret holds another token than the one the first run made")
			}
			v.assertNoFileHolds(t, token)
			v.assertAuthenticatesAsAdmin(t, token)
		})
	}
}

func TestBootstrapRemovesTheTokenFileWhenTheSecretAlreadyHoldsItsToken(t *testing.T) {
	v := newVolume(t)
	v.opts.Kube.Timeout = 200 * time.Millisecond
	v.api.setLoseAnswer(true)

	if err := v.run(t); err == nil {
		t.Fatal("bootstrap succeeded although the API's answer was lost")
	}
	token := v.api.adminToken(t)
	if _, err := os.Stat(v.tokenFile()); err != nil {
		t.Fatalf("the token file is gone although the run did not learn that the Secret was stored: %v", err)
	}

	v.api.setLoseAnswer(false)
	v.api.forgetRequests()
	if err := v.run(t); err != nil {
		t.Fatalf("bootstrap with the Secret stored and the token file left: %v", err)
	}

	if w := v.api.writes(); len(w) != 0 {
		t.Errorf("writes at the API = %v, want none", w)
	}
	if got := v.api.adminToken(t); got != token {
		t.Error("the Secret's token changed")
	}
	if _, err := os.Stat(v.tokenFile()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the token file %s is still there: %v", v.tokenFile(), err)
	}
	v.assertNoFileHolds(t, token)
	if strings.Contains(v.log.String(), token) {
		t.Errorf("the output shows the admin token: %s", v.log)
	}
	v.assertAuthenticatesAsAdmin(t, token)
}

func TestBootstrapFailsWhenTheTokenFileAndTheSecretDisagree(t *testing.T) {
	v := newVolume(t)
	if err := v.run(t); err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}
	token := v.api.adminToken(t)
	const other = "a-token-the-secret-does-not-hold"
	if err := os.WriteFile(v.tokenFile(), []byte(other+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := v.files(t)
	v.api.forgetRequests()

	err := v.run(t)
	if err == nil {
		t.Fatal("bootstrap succeeded although the token file and the Secret disagree")
	}
	for _, want := range []string{v.tokenFile(), bootstrap.SecretName, "disagree"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	for _, secret := range []string{token, other} {
		if strings.Contains(err.Error(), secret) || strings.Contains(v.log.String(), secret) {
			t.Error("the error or the output shows a token")
		}
	}
	if w := v.api.writes(); len(w) != 0 {
		t.Errorf("writes at the API = %v, want none", w)
	}
	if got := v.api.adminToken(t); got != token {
		t.Error("the Secret's token changed")
	}
	after := v.files(t)
	if len(after) != len(before) {
		t.Errorf("files on the volume: %d before, %d after", len(before), len(after))
	}
	for path, raw := range before {
		if !bytes.Equal(after[path], raw) {
			t.Errorf("%s changed", path)
		}
	}
}
