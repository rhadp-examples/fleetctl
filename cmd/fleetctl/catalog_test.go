package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/txsvc/fleetctl/internal/testutil"
)

// recordedRequest is one request a test server received.
type recordedRequest struct {
	Method string
	Path   string
	Query  url.Values
	Body   []byte
}

// requestRecorder records the requests a test server receives; the test
// servers embed it.
type requestRecorder struct {
	mu       sync.Mutex
	requests []recordedRequest
}

// record records r, with its body read in full.
func (rec *requestRecorder) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.requests = append(rec.requests, recordedRequest{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Body: body,
	})
}

// received returns the requests recorded so far.
func (rec *requestRecorder) received() []recordedRequest {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]recordedRequest(nil), rec.requests...)
}

// authorized reports whether r carries the test API key as its bearer
// token, and answers 401 unauthenticated when it does not.
func authorized(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer "+testAPIKey {
		writeError(w, http.StatusUnauthorized, "invalid credential", "unauthenticated")
		return false
	}
	return true
}

// catalogServer stands in for the fleet service's catalog over HTTPS: it
// answers every request with one status and body and records each request.
type catalogServer struct {
	requestRecorder
	status int
	answer string
}

func (s *catalogServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.record(r)
	if !authorized(w, r) {
		return
	}
	if s.answer == "" {
		w.WriteHeader(s.status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(s.status)
	_, _ = io.WriteString(w, s.answer)
}

// startCatalogServer starts a catalog test server that answers every request
// with status and answer (no body when answer is empty), and returns it with
// the flags that point fleetctl at it.
func startCatalogServer(t *testing.T, status int, answer string) (*catalogServer, []string) {
	t.Helper()
	ca := newTestCA(t)
	s := &catalogServer{status: status, answer: answer}
	srv := startTLSServer(t, ca, s)
	return s, connFlags(srv, ca)
}

// sameJSON reports whether a and b hold the same JSON value.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

// writeFile writes content to a file named name in a fresh temporary
// directory and returns its path.
func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

const (
	deviceTypeFile = `{"name":"demo-a","os_image_repository":"ghcr.io/example/demo-os","architecture":"aarch64"}`
	releaseFile    = `{"name":"r1","device_type":"demo-a","os_image_digest":"sha256:0000000000000000000000000000000000000000000000000000000000000000","apps":[]}`
)

func TestCreateSendsTheFilesObjectAndPrintsTheAnswer(t *testing.T) {
	t.Parallel()
	answer := `{"name":"demo-a","created_at":"2026-12-11T00:00:00Z","answered":"by the test server"}`
	tests := []struct {
		name     string
		args     func(t *testing.T) []string
		stdin    string
		wantPath string
		wantBody string
	}{
		{
			name: "device-type create from a file",
			args: func(t *testing.T) []string {
				return []string{"device-type", "create", writeFile(t, "demo-a.json", deviceTypeFile)}
			},
			wantPath: "/api/v1/device-types",
			wantBody: deviceTypeFile,
		},
		{
			name: "release create from a file",
			args: func(t *testing.T) []string {
				return []string{"release", "create", writeFile(t, "r1.json", releaseFile)}
			},
			wantPath: "/api/v1/releases",
			wantBody: releaseFile,
		},
		{
			name:     "release create from stdin",
			args:     func(t *testing.T) []string { return []string{"release", "create", "-"} },
			stdin:    "\n" + releaseFile + "\n",
			wantPath: "/api/v1/releases",
			wantBody: releaseFile,
		},
		{
			name:     "device-type create from stdin",
			args:     func(t *testing.T) []string { return []string{"device-type", "create", "-"} },
			stdin:    deviceTypeFile,
			wantPath: "/api/v1/device-types",
			wantBody: deviceTypeFile,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, flags := startCatalogServer(t, http.StatusCreated, answer)
			env := testutil.FleetctlEnv(t.TempDir())
			stdout, stderr, exit := testutil.Run(t, fleetctlBin, env, strings.NewReader(tt.stdin), runTimeout,
				append(tt.args(t), flags...)...)
			if exit != 0 {
				t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			if !sameJSON(t, []byte(stdout), []byte(answer)) {
				t.Errorf("stdout = %s, want the server's answer %s", stdout, answer)
			}
			reqs := s.received()
			if len(reqs) != 1 {
				t.Fatalf("test server got %d requests, want 1", len(reqs))
			}
			if reqs[0].Method != http.MethodPost || reqs[0].Path != tt.wantPath {
				t.Errorf("request = %s %s, want POST %s", reqs[0].Method, reqs[0].Path, tt.wantPath)
			}
			if !sameJSON(t, reqs[0].Body, []byte(tt.wantBody)) {
				t.Errorf("request body = %s, want %s", reqs[0].Body, tt.wantBody)
			}
		})
	}
}

func TestCreateWithAnUnreadableFileSendsNoRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// file returns the argument of create and the name its message must hold.
		file func(t *testing.T) (arg, named string)
	}{
		{"a path that does not exist", func(t *testing.T) (string, string) {
			p := filepath.Join(t.TempDir(), "missing.json")
			return p, p
		}},
		{"an empty file", func(t *testing.T) (string, string) {
			p := writeFile(t, "empty.json", "")
			return p, p
		}},
		{"a file holding only blanks", func(t *testing.T) (string, string) {
			p := writeFile(t, "blank.json", " \n\t\n")
			return p, p
		}},
		{"a file holding an array", func(t *testing.T) (string, string) {
			p := writeFile(t, "array.json", "[1,2]")
			return p, p
		}},
		{"a file holding text", func(t *testing.T) (string, string) {
			p := writeFile(t, "text.json", "name: r1\n")
			return p, p
		}},
		{"a file holding two objects", func(t *testing.T) (string, string) {
			p := writeFile(t, "two.json", releaseFile+releaseFile)
			return p, p
		}},
		{"a directory", func(t *testing.T) (string, string) {
			p := t.TempDir()
			return p, p
		}},
		{"'-' with stdin closed", func(t *testing.T) (string, string) { return "-", "stdin" }},
	}
	for _, command := range []string{"release", "device-type"} {
		for _, tt := range tests {
			t.Run(command+" create "+tt.name, func(t *testing.T) {
				t.Parallel()
				s, flags := startCatalogServer(t, http.StatusCreated, `{}`)
				arg, named := tt.file(t)
				stdout, stderr, exit := runFleetctl(t, nil, append([]string{command, "create", arg}, flags...)...)
				if exit != 2 {
					t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
				}
				var env errorEnvelope
				testutil.DecodeOneJSON(t, stdout, &env)
				if env.Error == nil {
					t.Fatalf("stdout is not an error envelope: %s", stdout)
				}
				if env.Error.ErrorType != "unreadable-file" || env.Error.Code != 2 {
					t.Errorf("error = {code %d, error_type %q}, want {code 2, error_type \"unreadable-file\"}",
						env.Error.Code, env.Error.ErrorType)
				}
				if !strings.Contains(env.Error.Message, named) {
					t.Errorf("message %q does not name %s", env.Error.Message, named)
				}
				if n := len(s.received()); n != 0 {
					t.Errorf("test server got %d requests, want 0", n)
				}
			})
		}
	}
}

func TestDeleteNeedsConfirm(t *testing.T) {
	t.Parallel()
	tests := []struct {
		command  []string
		wantPath string
	}{
		{[]string{"device-type", "delete", "demo-a"}, "/api/v1/device-types/demo-a"},
		{[]string{"release", "delete", "r1"}, "/api/v1/releases/r1"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.command, " ")+" without --confirm", func(t *testing.T) {
			t.Parallel()
			s, flags := startCatalogServer(t, http.StatusNoContent, "")
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.command, flags...)...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.ErrorType != "confirm-required" || env.Error.Code != 2 {
				t.Errorf("error = {code %d, error_type %q}, want {code 2, error_type \"confirm-required\"}",
					env.Error.Code, env.Error.ErrorType)
			}
			if n := len(s.received()); n != 0 {
				t.Errorf("test server got %d requests, want 0", n)
			}
		})
		t.Run(strings.Join(tt.command, " ")+" --confirm", func(t *testing.T) {
			t.Parallel()
			s, flags := startCatalogServer(t, http.StatusNoContent, "")
			stdout, stderr, exit := runFleetctl(t, nil, append(append(tt.command, "--confirm"), flags...)...)
			if exit != 0 {
				t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var got map[string]any
			testutil.DecodeOneJSON(t, stdout, &got)
			if got == nil || len(got) != 0 {
				t.Errorf("stdout = %s, want {}", stdout)
			}
			reqs := s.received()
			if len(reqs) != 1 {
				t.Fatalf("test server got %d requests, want 1", len(reqs))
			}
			if reqs[0].Method != http.MethodDelete || reqs[0].Path != tt.wantPath {
				t.Errorf("request = %s %s, want DELETE %s", reqs[0].Method, reqs[0].Path, tt.wantPath)
			}
		})
	}
}

func TestCatalogCommandsSendOneRequestAndPrintTheAnswer(t *testing.T) {
	t.Parallel()
	object := `{"name":"demo-a","answered":"by the test server"}`
	list := `{"items":[{"name":"a"},{"name":"b"}],"next_cursor":"next"}`
	tests := []struct {
		name       string
		args       []string
		status     int
		answer     string
		wantMethod string
		wantPath   string
		wantQuery  url.Values
		wantBody   string // "" for a request without a body
		wantOut    string
	}{
		{"device-type list", []string{"device-type", "list"},
			http.StatusOK, list, http.MethodGet, "/api/v1/device-types", url.Values{}, "", list},
		{"device-type list with limit and cursor", []string{"device-type", "list", "--limit", "5", "--cursor", "abc"},
			http.StatusOK, list, http.MethodGet, "/api/v1/device-types", url.Values{"limit": {"5"}, "cursor": {"abc"}}, "", list},
		{"device-type show", []string{"device-type", "show", "demo-a"},
			http.StatusOK, object, http.MethodGet, "/api/v1/device-types/demo-a", url.Values{}, "", object},
		{"device-type set a default release", []string{"device-type", "set", "demo-a", "--default-release", "r1"},
			http.StatusOK, object, http.MethodPatch, "/api/v1/device-types/demo-a", url.Values{}, `{"default_release":"r1"}`, object},
		{"device-type set no default release", []string{"device-type", "set", "demo-a", "--default-release", "none"},
			http.StatusOK, object, http.MethodPatch, "/api/v1/device-types/demo-a", url.Values{}, `{"default_release":null}`, object},
		{"device-type delete", []string{"device-type", "delete", "demo-a", "--confirm"},
			http.StatusNoContent, "", http.MethodDelete, "/api/v1/device-types/demo-a", url.Values{}, "", `{}`},
		{"release list", []string{"release", "list"},
			http.StatusOK, list, http.MethodGet, "/api/v1/releases", url.Values{}, "", list},
		{"release list with type, limit and cursor", []string{"release", "list", "--type", "demo-a", "--limit", "2", "--cursor", "c"},
			http.StatusOK, list, http.MethodGet, "/api/v1/releases", url.Values{"type": {"demo-a"}, "limit": {"2"}, "cursor": {"c"}}, "", list},
		{"release show", []string{"release", "show", "r1"},
			http.StatusOK, object, http.MethodGet, "/api/v1/releases/r1", url.Values{}, "", object},
		{"release delete", []string{"release", "delete", "r1", "--confirm"},
			http.StatusNoContent, "", http.MethodDelete, "/api/v1/releases/r1", url.Values{}, "", `{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, flags := startCatalogServer(t, tt.status, tt.answer)
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.args, flags...)...)
			if exit != 0 {
				t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var v any
			testutil.DecodeOneJSON(t, stdout, &v)
			if !sameJSON(t, []byte(stdout), []byte(tt.wantOut)) {
				t.Errorf("stdout = %s, want %s", stdout, tt.wantOut)
			}
			reqs := s.received()
			if len(reqs) != 1 {
				t.Fatalf("test server got %d requests, want 1", len(reqs))
			}
			r := reqs[0]
			if r.Method != tt.wantMethod || r.Path != tt.wantPath {
				t.Errorf("request = %s %s, want %s %s", r.Method, r.Path, tt.wantMethod, tt.wantPath)
			}
			if r.Query.Encode() != tt.wantQuery.Encode() {
				t.Errorf("query = %q, want %q", r.Query.Encode(), tt.wantQuery.Encode())
			}
			if tt.wantBody == "" {
				if len(r.Body) != 0 {
					t.Errorf("request body = %s, want none", r.Body)
				}
			} else if !sameJSON(t, r.Body, []byte(tt.wantBody)) {
				t.Errorf("request body = %s, want %s", r.Body, tt.wantBody)
			}
		})
	}
}

func TestCatalogRefusalIsPrintedUnchanged(t *testing.T) {
	t.Parallel()
	tests := []struct {
		args      func(t *testing.T) []string
		status    int
		errorType string
	}{
		{func(*testing.T) []string { return []string{"release", "show", "r9"} }, http.StatusNotFound, "unknown-release"},
		{func(*testing.T) []string { return []string{"release", "delete", "r1", "--confirm"} }, http.StatusConflict, "in-use"},
		{func(t *testing.T) []string {
			return []string{"release", "create", writeFile(t, "r1.json", releaseFile)}
		}, http.StatusConflict, "not-pinned"},
		{func(*testing.T) []string { return []string{"device-type", "show", "nope"} }, http.StatusNotFound, "unknown-device-type"},
		{func(t *testing.T) []string {
			return []string{"device-type", "create", writeFile(t, "demo-a.json", deviceTypeFile)}
		}, http.StatusConflict, "already-exists"},
		{func(*testing.T) []string { return []string{"device-type", "set", "demo-a", "--default-release", "r2"} }, http.StatusConflict, "type-mismatch"},
		{func(*testing.T) []string { return []string{"release", "list", "--cursor", "bad"} }, http.StatusBadRequest, "invalid-request"},
	}
	for _, tt := range tests {
		t.Run(tt.errorType, func(t *testing.T) {
			t.Parallel()
			message := "refused by the test server: " + tt.errorType
			answer, err := json.Marshal(map[string]any{"error": map[string]any{
				"code": tt.status, "message": message, "error_type": tt.errorType,
			}})
			if err != nil {
				t.Fatal(err)
			}
			s, flags := startCatalogServer(t, tt.status, string(answer))
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.args(t), flags...)...)
			if exit != 1 {
				t.Errorf("exit = %d, want 1; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.Code != tt.status || env.Error.ErrorType != tt.errorType || env.Error.Message != message {
				t.Errorf("error = {%d, %q, %q}, want the server's {%d, %q, %q}",
					env.Error.Code, env.Error.ErrorType, env.Error.Message, tt.status, tt.errorType, message)
			}
			if n := len(s.received()); n != 1 {
				t.Errorf("test server got %d requests, want 1", n)
			}
		})
	}
}

func TestCatalogCommandsReportAnUnreachableService(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	commands := [][]string{
		{"device-type", "list"},
		{"device-type", "show", "demo-a"},
		{"device-type", "set", "demo-a", "--default-release", "none"},
		{"device-type", "delete", "demo-a", "--confirm"},
		{"release", "list"},
		{"release", "show", "r1"},
		{"release", "delete", "r1", "--confirm"},
	}
	for _, command := range commands {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			t.Parallel()
			endpoint := closedPortURL(t)
			args := append(command, "--endpoint-url", endpoint, "--api-key", testAPIKey, "--ca-file", ca.pemFile)
			stdout, stderr, exit := runFleetctl(t, nil, args...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil || env.Error.ErrorType != "unreachable" {
				t.Errorf("stdout = %s, want an envelope with error_type unreachable", stdout)
			}
		})
	}
}
