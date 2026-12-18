package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/testutil"
	"github.com/sirupsen/logrus"
)

// The DIDs of the devices the fleet and device tests name.
const (
	did1 = "0123456789abcdef0123456789abcdef"
	did2 = "fedcba9876543210fedcba9876543210"
	did3 = "00000000000000000000000000000003"
)

const fleetFile = `{"name":"f1","device_type":"demo-a","selector":{"region":"eu"}}`

// oneRequestCase is a command that sends one request to a test server
// answering status and answer: the request it must send and what it must
// print.
type oneRequestCase struct {
	name       string
	args       func(t *testing.T) []string
	status     int
	answer     string
	wantMethod string
	wantPath   string
	wantQuery  url.Values
	wantBody   string // "" for a request without a body
	wantOut    string
}

// check runs the command of tt against its test server and fails the test
// unless it exits 0, prints wantOut and sends exactly the one request tt
// names.
func (tt oneRequestCase) check(t *testing.T) {
	t.Helper()
	s, flags := startCatalogServer(t, tt.status, tt.answer)
	stdout, stderr, exit := runFleetctl(t, nil, append(tt.args(t), flags...)...)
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
}

func TestFleetAndDeviceCommandsSendOneRequestAndPrintTheAnswer(t *testing.T) {
	t.Parallel()
	object := `{"name":"f1","answered":"by the test server"}`
	list := `{"items":[{"name":"a"},{"name":"b"}],"next_cursor":"next"}`
	tests := []oneRequestCase{
		{"fleet create", func(t *testing.T) []string {
			return []string{"fleet", "create", writeFile(t, "f1.json", fleetFile)}
		}, http.StatusCreated, object, http.MethodPost, "/api/v1/fleets", url.Values{}, fleetFile, object},
		{"fleet list", args("fleet", "list"),
			http.StatusOK, list, http.MethodGet, "/api/v1/fleets", url.Values{}, "", list},
		{"fleet list with limit and cursor", args("fleet", "list", "--limit", "5", "--cursor", "abc"),
			http.StatusOK, list, http.MethodGet, "/api/v1/fleets", url.Values{"limit": {"5"}, "cursor": {"abc"}}, "", list},
		{"fleet show", args("fleet", "show", "f1"),
			http.StatusOK, object, http.MethodGet, "/api/v1/fleets/f1", url.Values{}, "", object},
		{"fleet set a release", args("fleet", "set", "f1", "--release", "r2"),
			http.StatusOK, object, http.MethodPatch, "/api/v1/fleets/f1", url.Values{}, `{"release":"r2"}`, object},
		{"fleet set no release", args("fleet", "set", "f1", "--release", "none"),
			http.StatusOK, object, http.MethodPatch, "/api/v1/fleets/f1", url.Values{}, `{"release":null}`, object},
		{"fleet set the update mode", args("fleet", "set", "f1", "--update-mode", "safe"),
			http.StatusOK, object, http.MethodPatch, "/api/v1/fleets/f1", url.Values{}, `{"update_mode":"safe"}`, object},
		{"fleet set a selector of two pairs", args("fleet", "set", "f1", "--selector", "a=b", "--selector", "c=d"),
			http.StatusOK, object, http.MethodPatch, "/api/v1/fleets/f1", url.Values{}, `{"selector":{"a":"b","c":"d"}}`, object},
		{"fleet set no selector", args("fleet", "set", "f1", "--no-selector"),
			http.StatusOK, object, http.MethodPatch, "/api/v1/fleets/f1", url.Values{}, `{"selector":{}}`, object},
		{"fleet set values", args("fleet", "set", "f1", "--value", "interval=30", "--value", "url=https://x/?a=b"),
			http.StatusOK, object, http.MethodPatch, "/api/v1/fleets/f1", url.Values{}, `{"config_values":{"interval":"30","url":"https://x/?a=b"}}`, object},
		{"fleet set no values", args("fleet", "set", "f1", "--no-values"),
			http.StatusOK, object, http.MethodPatch, "/api/v1/fleets/f1", url.Values{}, `{"config_values":{}}`, object},
		{"fleet set every part", args("fleet", "set", "f1", "--release", "r1", "--update-mode", "automatic", "--selector", "a=b", "--no-values"),
			http.StatusOK, object, http.MethodPatch, "/api/v1/fleets/f1", url.Values{},
			`{"release":"r1","update_mode":"automatic","selector":{"a":"b"},"config_values":{}}`, object},
		{"fleet delete", args("fleet", "delete", "f1", "--confirm"),
			http.StatusNoContent, "", http.MethodDelete, "/api/v1/fleets/f1", url.Values{}, "", `{}`},
		{"device list", args("device", "list"),
			http.StatusOK, list, http.MethodGet, "/api/v1/devices", url.Values{}, "", list},
		{"device list with every filter", args("device", "list", "--fleet", "f1", "--type", "demo-a",
			"--label", "a=b", "--label", "c=d", "--state", "enrolled", "--limit", "2", "--cursor", "c"),
			http.StatusOK, list, http.MethodGet, "/api/v1/devices", url.Values{
				"fleet": {"f1"}, "type": {"demo-a"}, "label": {"a=b", "c=d"}, "state": {"enrolled"},
				"limit": {"2"}, "cursor": {"c"},
			}, "", list},
		{"device list by labels and state", args("device", "list", "--label", "a=b", "--label", "c=d", "--state", "enrolled"),
			http.StatusOK, list, http.MethodGet, "/api/v1/devices", url.Values{"label": {"a=b", "c=d"}, "state": {"enrolled"}}, "", list},
		{"device show", args("device", "show", did1),
			http.StatusOK, object, http.MethodGet, "/api/v1/devices/" + did1, url.Values{}, "", object},
		{"device label sets and removes", args("device", "label", did1, "a=b", "c-"),
			http.StatusOK, object, http.MethodPatch, "/api/v1/devices/" + did1 + "/labels", url.Values{}, `{"a":"b","c":null}`, object},
		{"device label with an empty value and a dash in a value", args("device", "label", did1, "a=", "zone=eu-1"),
			http.StatusOK, object, http.MethodPatch, "/api/v1/devices/" + did1 + "/labels", url.Values{}, `{"a":"","zone":"eu-1"}`, object},
		{"device override set both parts", args("device", "override", "set", did1, "--release", "r2", "--update-mode", "safe"),
			http.StatusOK, object, http.MethodPut, "/api/v1/devices/" + did1 + "/override", url.Values{}, `{"release":"r2","update_mode":"safe"}`, object},
		{"device override set the release", args("device", "override", "set", did1, "--release", "r2"),
			http.StatusOK, object, http.MethodPut, "/api/v1/devices/" + did1 + "/override", url.Values{}, `{"release":"r2"}`, object},
		{"device override set the update mode", args("device", "override", "set", did1, "--update-mode", "safe"),
			http.StatusOK, object, http.MethodPut, "/api/v1/devices/" + did1 + "/override", url.Values{}, `{"update_mode":"safe"}`, object},
		{"device override clear", args("device", "override", "clear", did1),
			http.StatusOK, object, http.MethodDelete, "/api/v1/devices/" + did1 + "/override", url.Values{}, "", object},
		{"device delete", args("device", "delete", did1, "--confirm"),
			http.StatusNoContent, "", http.MethodDelete, "/api/v1/devices/" + did1, url.Values{}, "", `{}`},
		{"fleet metrics enable with an interval", args("fleet", "metrics", "enable", "f1", "--interval", "5"),
			http.StatusOK, object, http.MethodPut, "/api/v1/fleets/f1/metrics", url.Values{}, `{"enabled":true,"interval_seconds":5}`, object},
		{"fleet metrics enable with the longest interval", args("fleet", "metrics", "enable", "f1", "--interval", "10"),
			http.StatusOK, object, http.MethodPut, "/api/v1/fleets/f1/metrics", url.Values{}, `{"enabled":true,"interval_seconds":10}`, object},
		{"fleet metrics enable with an interval written with a leading zero", args("fleet", "metrics", "enable", "f1", "--interval", "010"),
			http.StatusOK, object, http.MethodPut, "/api/v1/fleets/f1/metrics", url.Values{}, `{"enabled":true,"interval_seconds":10}`, object},
		{"fleet metrics enable without an interval", args("fleet", "metrics", "enable", "f1"),
			http.StatusOK, object, http.MethodPut, "/api/v1/fleets/f1/metrics", url.Values{}, `{"enabled":true}`, object},
		{"fleet metrics disable", args("fleet", "metrics", "disable", "f1"),
			http.StatusOK, object, http.MethodPut, "/api/v1/fleets/f1/metrics", url.Values{}, `{"enabled":false}`, object},
		{"device metrics enable with an interval", args("device", "metrics", "enable", did1, "--interval", "2"),
			http.StatusOK, object, http.MethodPut, "/api/v1/devices/" + did1 + "/metrics", url.Values{}, `{"enabled":true,"interval_seconds":2}`, object},
		{"device metrics enable with the shortest interval", args("device", "metrics", "enable", did1, "--interval", "1"),
			http.StatusOK, object, http.MethodPut, "/api/v1/devices/" + did1 + "/metrics", url.Values{}, `{"enabled":true,"interval_seconds":1}`, object},
		{"device metrics enable without an interval", args("device", "metrics", "enable", did1),
			http.StatusOK, object, http.MethodPut, "/api/v1/devices/" + did1 + "/metrics", url.Values{}, `{"enabled":true}`, object},
		{"device metrics disable", args("device", "metrics", "disable", did1),
			http.StatusOK, object, http.MethodPut, "/api/v1/devices/" + did1 + "/metrics", url.Values{}, `{"enabled":false}`, object},
		{"device metrics clear", args("device", "metrics", "clear", did1),
			http.StatusOK, object, http.MethodDelete, "/api/v1/devices/" + did1 + "/metrics", url.Values{}, "", object},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.check(t)
		})
	}
}

// args returns a function that returns the fixed arguments a.
func args(a ...string) func(*testing.T) []string {
	return func(*testing.T) []string { return a }
}

func TestFleetAndDeviceCommandsThatCannotBeSentSendNoRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		args      func(t *testing.T) []string
		errorType string
		named     string // what the message must name
	}{
		{"fleet create of a missing file", func(t *testing.T) []string {
			return []string{"fleet", "create", filepath.Join(t.TempDir(), "missing.json")}
		}, "unreadable-file", "missing.json"},
		{"fleet create of a file holding an array", func(t *testing.T) []string {
			return []string{"fleet", "create", writeFile(t, "array.json", "[1,2]")}
		}, "unreadable-file", "array.json"},
		{"fleet create of a file holding two objects", func(t *testing.T) []string {
			return []string{"fleet", "create", writeFile(t, "two.json", fleetFile+fleetFile)}
		}, "unreadable-file", "two.json"},
		{"fleet delete without --confirm", args("fleet", "delete", "f1"), "confirm-required", "f1"},
		{"device delete without --confirm", args("device", "delete", did1), "confirm-required", did1},
		{"fleet set without a change", args("fleet", "set", "f1"), "usage", "--release"},
		{"fleet set with only --wait", args("fleet", "set", "f1", "--wait", "10"), "usage", "--release"},
		{"fleet set with --selector and --no-selector", args("fleet", "set", "f1", "--selector", "a=b", "--no-selector"), "usage", "--no-selector"},
		{"fleet set with --value and --no-values", args("fleet", "set", "f1", "--value", "a=b", "--no-values"), "usage", "--no-values"},
		{"fleet set with a selector that is not a pair", args("fleet", "set", "f1", "--selector", "region"), "usage", `"region"`},
		{"fleet set with a value that has no key", args("fleet", "set", "f1", "--value", "=30"), "usage", `"=30"`},
		{"device label with a bare word", args("device", "label", did1, "a=b", "zone"), "usage", `"zone"`},
		{"device label with no key", args("device", "label", did1, "=b"), "usage", `"=b"`},
		{"device label with a lone dash", args("device", "label", did1, "-"), "usage", `"-"`},
		{"device label without a label", args("device", "label", did1), "usage", "k=v"},
		{"device override set with neither flag", args("device", "override", "set", did1), "usage", "--release"},
		{"fleet metrics enable with the interval 0", args("fleet", "metrics", "enable", "f1", "--interval", "0"), "usage", "--interval 0"},
		{"fleet metrics enable with the interval 11", args("fleet", "metrics", "enable", "f1", "--interval", "11"), "usage", "--interval 11"},
		{"fleet metrics enable with a fraction of an interval", args("fleet", "metrics", "enable", "f1", "--interval", "2.5"), "usage", `"2.5" for "--interval"`},
		{"fleet metrics enable with an interval that is no number", args("fleet", "metrics", "enable", "f1", "--interval", "x"), "usage", `"x" for "--interval"`},
		{"fleet metrics enable with a hexadecimal interval", args("fleet", "metrics", "enable", "f1", "--interval", "0x5"), "usage", `"0x5" for "--interval"`},
		{"device metrics enable with a negative interval", args("device", "metrics", "enable", did1, "--interval", "-1"), "usage", "--interval -1"},
		{"fleet metrics disable with an interval", args("fleet", "metrics", "disable", "f1", "--interval", "5"), "usage", "fleet metrics disable takes no --interval"},
		{"device metrics disable with an interval", args("device", "metrics", "disable", did1, "--interval", "5"), "usage", "device metrics disable takes no --interval"},
		{"device metrics clear with an interval", args("device", "metrics", "clear", did1, "--interval", "5"), "usage", "device metrics clear takes no --interval"},
		{"fleet metrics enable without a fleet", args("fleet", "metrics", "enable"), "usage", "<fleet>"},
		{"fleet metrics disable with two fleets", args("fleet", "metrics", "disable", "f1", "f2"), "usage", "<fleet>"},
		{"device metrics enable with an extra argument", args("device", "metrics", "enable", did1, "extra"), "usage", "<did>"},
		{"device metrics clear without a DID", args("device", "metrics", "clear"), "usage", "<did>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, flags := startCatalogServer(t, http.StatusOK, `{}`)
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.args(t), flags...)...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.ErrorType != tt.errorType || env.Error.Code != 2 {
				t.Errorf("error = {code %d, error_type %q, message %q}, want {code 2, error_type %q}",
					env.Error.Code, env.Error.ErrorType, env.Error.Message, tt.errorType)
			}
			if !strings.Contains(env.Error.Message, tt.named) {
				t.Errorf("message %q does not name %s", env.Error.Message, tt.named)
			}
			if n := len(s.received()); n != 0 {
				t.Errorf("test server got %d requests, want 0", n)
			}
		})
	}
}

func TestFleetAndDeviceMetricsCommandsPrintARefusalOfTheFleetServiceAsItCameAndExitOne(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		path string
	}{
		{"fleet metrics enable of an unknown fleet", []string{"fleet", "metrics", "enable", "f9", "--interval", "5"}, "/api/v1/fleets/f9/metrics"},
		{"fleet metrics disable of an unknown fleet", []string{"fleet", "metrics", "disable", "f9"}, "/api/v1/fleets/f9/metrics"},
		{"device metrics enable of an unknown device", []string{"device", "metrics", "enable", did3}, "/api/v1/devices/" + did3 + "/metrics"},
		{"device metrics disable of an unknown device", []string{"device", "metrics", "disable", did3}, "/api/v1/devices/" + did3 + "/metrics"},
		{"device metrics clear of an unknown device", []string{"device", "metrics", "clear", did3}, "/api/v1/devices/" + did3 + "/metrics"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			message := "refused by the test server: no such object"
			answer, err := json.Marshal(map[string]any{"error": map[string]any{
				"code": http.StatusNotFound, "message": message, "error_type": "not-found",
			}})
			if err != nil {
				t.Fatal(err)
			}
			s, flags := startCatalogServer(t, http.StatusNotFound, string(answer))
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.args, flags...)...)
			if exit != 1 {
				t.Errorf("exit = %d, want 1; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.Code != http.StatusNotFound || env.Error.ErrorType != "not-found" || env.Error.Message != message {
				t.Errorf("error = {%d, %q, %q}, want the server's {404, \"not-found\", %q}",
					env.Error.Code, env.Error.ErrorType, env.Error.Message, message)
			}
			if reqs := s.received(); len(reqs) != 1 || reqs[0].Path != tt.path {
				t.Errorf("test server got %+v, want one request to %s", reqs, tt.path)
			}
		})
	}
}

func TestFleetSetWithAWaitThatIsNotOneToThreeThousandSixHundredSecondsSendsNoRequest(t *testing.T) {
	t.Parallel()
	for _, wait := range []string{"0", "3601", "-5", "soon", "1.5"} {
		t.Run("--wait "+wait, func(t *testing.T) {
			t.Parallel()
			s, flags := startCatalogServer(t, http.StatusOK, `{}`)
			stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "set", "f1", "--release", "r2", "--wait", wait}, flags...)...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.ErrorType != "usage" || env.Error.Code != 2 {
				t.Errorf("error = {code %d, error_type %q}, want {code 2, error_type \"usage\"}", env.Error.Code, env.Error.ErrorType)
			}
			if !strings.Contains(env.Error.Message, "--wait") {
				t.Errorf("message %q does not name --wait", env.Error.Message)
			}
			if n := len(s.received()); n != 0 {
				t.Errorf("test server got %d requests, want 0", n)
			}
		})
	}
}

// waitServer stands in for the fleet service while fleet set or a metrics
// command waits: it answers the fleet's change, and the change of the metrics
// of f1, with the fleet object carrying change, the change of a device's
// metrics with the device carrying change, the device list with what devices
// returns for each pass over the list, and a device with what device returns
// for each time it is read.
type waitServer struct {
	requestRecorder
	// change is the change number the answer to a change carries.
	change int
	// devices answers the device list request with cursor (the first page for
	// ""), in the pass-th pass over the list, counting from 1.
	devices func(pass int, cursor string) string
	// device answers the pass-th read of one device, counting from 1.
	device func(pass int) string
	// hang makes the device list never answer, until the request is given up.
	hang bool
	// drop, unless nil, says of the read-th read of the devices (a page of the
	// list or one device), counting from 1, whether to close the connection
	// without an answer, as a fleet service that cannot be reached does.
	drop func(read int) bool
	// fail, unless nil, gives the status to refuse the read-th read of the
	// devices with, 0 to answer it.
	fail func(read int) int
	// passesMu guards passes, the passes over the device list so far, and
	// reads, the reads of the devices so far.
	passesMu sync.Mutex
	passes   int
	reads    int
}

// dropOrFail answers a read of the devices as s.drop and s.fail say, and
// reports whether it did.
func (s *waitServer) dropOrFail(w http.ResponseWriter) bool {
	s.passesMu.Lock()
	s.reads++
	read := s.reads
	s.passesMu.Unlock()
	if s.drop != nil && s.drop(read) {
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = conn.Close()
		}
		return true
	}
	if s.fail != nil {
		if status := s.fail(read); status != 0 {
			writeError(w, status, "the test server refuses this read", "internal")
			return true
		}
	}
	return false
}

func (s *waitServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.record(r)
	if !authorized(w, r) {
		return
	}
	did, metrics := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/devices/"), "/metrics")
	switch {
	case (r.Method == http.MethodPatch && r.URL.Path == "/api/v1/fleets/f1") ||
		(r.Method == http.MethodPut && r.URL.Path == "/api/v1/fleets/f1/metrics"):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, fleetObject(s.change))
	case (r.Method == http.MethodPut || r.Method == http.MethodDelete) && metrics && strings.HasPrefix(r.URL.Path, "/api/v1/devices/"):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, deviceObject(did, s.change, "r2"))
	case r.Method == http.MethodGet && s.device != nil && strings.HasPrefix(r.URL.Path, "/api/v1/devices/") && !strings.Contains(did, "/"):
		if s.dropOrFail(w) {
			return
		}
		s.passesMu.Lock()
		s.passes++
		pass := s.passes
		s.passesMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, s.device(pass))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/devices":
		if s.hang {
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Second):
			}
			return
		}
		if s.dropOrFail(w) {
			return
		}
		cursor := r.URL.Query().Get("cursor")
		s.passesMu.Lock()
		if cursor == "" {
			s.passes++
		}
		pass := s.passes
		s.passesMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, s.devices(pass, cursor))
	default:
		writeError(w, http.StatusNotFound, "not served by the wait test server", "not-found")
	}
}

// startWaitServer starts s over HTTPS and returns the flags that point
// fleetctl at it.
func startWaitServer(t *testing.T, s *waitServer) []string {
	t.Helper()
	ca := newTestCA(t)
	return connFlags(startTLSServer(t, ca, s), ca)
}

// fleetObject is the fleet f1 as the fleet service answers it, with change.
func fleetObject(change int) string {
	return fmt.Sprintf(`{"name":"f1","device_type":"demo-a","selector":{"region":"eu"},"release":"r2",`+
		`"update_mode":"automatic","config_values":{},"change":%d,"created_at":"2026-12-11T00:00:00Z"}`, change)
}

// deviceObject is a device of fleet f1 whose desired state holds release
// (none for "") as worked out under change.
func deviceObject(did string, change int, release string) string {
	desiredRelease := "null"
	if release != "" {
		desiredRelease = fmt.Sprintf("%q", release)
	}
	return fmt.Sprintf(`{"did":%q,"device_type":"demo-a","labels":{"region":"eu"},"state":"enrolled","fleet":"f1",`+
		`"override":null,"conditions":[],"desired":{"release":%s,"update_mode":"automatic","apps":[],"change":%d},`+
		`"change":%d,"created_at":"2026-12-11T00:00:00Z"}`, did, desiredRelease, change, change)
}

// devicePage is one page of the device list holding devices, followed by the
// page at next unless next is "".
func devicePage(next string, devices ...string) string {
	page := `{"items":[` + strings.Join(devices, ",") + `]`
	if next != "" {
		page += fmt.Sprintf(`,"next_cursor":%q`, next)
	}
	return page + "}"
}

// waitOutput is what fleet set --wait prints: the fleet on success, the error
// envelope on a timeout, and the devices in both.
type waitOutput struct {
	Fleet *struct {
		Name   string `json:"name"`
		Change int    `json:"change"`
	} `json:"fleet"`
	Error *struct {
		Code      int    `json:"code"`
		Message   string `json:"message"`
		ErrorType string `json:"error_type"`
	} `json:"error"`
	Devices []waitDevice `json:"devices"`
}

// waitDevice is one device of fleet set --wait's output.
type waitDevice struct {
	DID            string       `json:"did"`
	State          string       `json:"state"`
	DesiredRelease *string      `json:"desired_release"`
	Done           bool         `json:"done"`
	Updates        []waitUpdate `json:"updates"`
}

// waitUpdate is one app's update in a device of fleet set --wait's output.
type waitUpdate struct {
	Target string  `json:"target"`
	State  string  `json:"state"`
	Reason *string `json:"reason"`
}

// reportingDevice is deviceObject for a device in state whose last report is
// actual, a JSON value: null for a device that never reported.
func reportingDevice(did string, change int, release, state, actual string) string {
	device := strings.Replace(deviceObject(did, change, release), `"state":"enrolled"`, fmt.Sprintf(`"state":%q`, state), 1)
	return strings.TrimSuffix(device, "}") + `,"actual":` + actual + `,"last_seen":null}`
}

// printedDevices decodes the devices of fleet set --wait's output, and fails
// the test when one of them lacks a key or has no list of updates.
func printedDevices(t *testing.T, stdout string) []waitDevice {
	t.Helper()
	var raw struct {
		Devices []map[string]json.RawMessage `json:"devices"`
	}
	testutil.DecodeOneJSON(t, stdout, &raw)
	for _, d := range raw.Devices {
		for _, key := range []string{"did", "state", "desired_release", "done", "updates"} {
			if _, ok := d[key]; !ok {
				t.Errorf("the device %s is printed without %q", d["did"], key)
			}
		}
		if updates := string(d["updates"]); !strings.HasPrefix(updates, "[") {
			t.Errorf("the device %s is printed with the updates %s, want a list", d["did"], updates)
		}
	}
	var out waitOutput
	testutil.DecodeOneJSON(t, stdout, &out)
	return out.Devices
}

func TestFleetSetWaitsUntilEveryMemberHasReachedTheChange(t *testing.T) {
	t.Parallel()
	// Two devices on two pages: the first pass shows one of them behind the
	// change, the second shows both at it or past it.
	s := &waitServer{change: 7, devices: func(pass int, cursor string) string {
		first, second := deviceObject(did1, 7, "r2"), deviceObject(did2, 6, "r1")
		if pass >= 2 {
			second = deviceObject(did2, 8, "r2")
		}
		if cursor == "" {
			return devicePage("p2", first)
		}
		return devicePage("", second)
	}}
	flags := startWaitServer(t, s)
	stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "set", "f1", "--release", "r2", "--wait", "30"}, flags...)...)
	if exit != 0 {
		t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
	}
	var out waitOutput
	testutil.DecodeOneJSON(t, stdout, &out)
	if out.Error != nil || out.Fleet == nil || out.Fleet.Name != "f1" || out.Fleet.Change != 7 {
		t.Fatalf("stdout = %s, want the fleet the change was answered with and no error", stdout)
	}
	var printed struct {
		Fleet json.RawMessage `json:"fleet"`
	}
	testutil.DecodeOneJSON(t, stdout, &printed)
	if !sameJSON(t, printed.Fleet, []byte(fleetObject(7))) {
		t.Errorf("fleet = %s, want the answer %s", printed.Fleet, fleetObject(7))
	}
	r2 := "r2"
	want := []waitDevice{
		{DID: did1, State: "enrolled", DesiredRelease: &r2, Done: true},
		{DID: did2, State: "enrolled", DesiredRelease: &r2, Done: true},
	}
	if !sameDevices(out.Devices, want) {
		t.Errorf("devices = %s, want both done on r2", stdout)
	}

	reqs := s.received()
	if len(reqs) < 5 {
		t.Fatalf("test server got %d requests, want the change and two passes of two pages", len(reqs))
	}
	if reqs[0].Method != http.MethodPatch || !sameJSON(t, reqs[0].Body, []byte(`{"release":"r2"}`)) {
		t.Errorf("first request = %s %s %s, want PATCH with the release alone", reqs[0].Method, reqs[0].Path, reqs[0].Body)
	}
	for _, r := range reqs[1:] {
		if r.Method != http.MethodGet || r.Path != "/api/v1/devices" || r.Query.Get("fleet") != "f1" {
			t.Errorf("request = %s %s?%s, want GET /api/v1/devices of fleet f1", r.Method, r.Path, r.Query.Encode())
		}
	}
	if c := reqs[2].Query.Get("cursor"); c != "p2" {
		t.Errorf("second page asked with cursor %q, want p2", c)
	}
}

func TestFleetSetWaitForAFleetWithoutMembersReturnsAtOnce(t *testing.T) {
	t.Parallel()
	s := &waitServer{change: 3, devices: func(int, string) string { return devicePage("") }}
	flags := startWaitServer(t, s)
	start := time.Now()
	stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "set", "f1", "--release", "r2", "--wait", "60"}, flags...)...)
	elapsed := time.Since(start)
	if exit != 0 {
		t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
	}
	if elapsed > 5*time.Second {
		t.Errorf("returned after %s, want at once", elapsed)
	}
	var out waitOutput
	testutil.DecodeOneJSON(t, stdout, &out)
	if out.Fleet == nil || out.Fleet.Name != "f1" {
		t.Errorf("stdout = %s, want the fleet", stdout)
	}
	var raw struct {
		Devices json.RawMessage `json:"devices"`
	}
	testutil.DecodeOneJSON(t, stdout, &raw)
	if string(raw.Devices) != "[]" {
		t.Errorf("devices = %s, want []", raw.Devices)
	}
	if n := len(s.received()); n != 2 {
		t.Errorf("test server got %d requests, want the change and one device list", n)
	}
}

func TestFleetSetWaitThatRunsOutPrintsTheDevicesReachedAndExitsOne(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		srv  *waitServer
		want []waitDevice
	}{
		{"a device that never reaches the change", &waitServer{change: 9, devices: func(int, string) string {
			return devicePage("", deviceObject(did1, 9, "r2"), deviceObject(did3, 4, "r1"))
		}}, []waitDevice{
			{DID: did1, State: "enrolled", DesiredRelease: ptr("r2"), Done: true},
			{DID: did3, State: "enrolled", DesiredRelease: ptr("r1"), Done: false},
		}},
		{"a device list that never answers", &waitServer{change: 9, hang: true}, []waitDevice{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			flags := startWaitServer(t, tt.srv)
			start := time.Now()
			stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "set", "f1", "--release", "r2", "--wait", "2"}, flags...)...)
			elapsed := time.Since(start)
			if exit != 1 {
				t.Errorf("exit = %d, want 1; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			if elapsed < 2*time.Second || elapsed > 4*time.Second {
				t.Errorf("returned after %s, want 2 to 4 s", elapsed)
			}
			var out waitOutput
			testutil.DecodeOneJSON(t, stdout, &out)
			if out.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if out.Error.Code != 1 || out.Error.ErrorType != "timeout" || out.Error.Message == "" {
				t.Errorf("error = {code %d, error_type %q, message %q}, want {code 1, error_type \"timeout\"} with a message",
					out.Error.Code, out.Error.ErrorType, out.Error.Message)
			}
			if out.Fleet != nil {
				t.Errorf("stdout = %s, want no fleet beside the error", stdout)
			}
			var raw struct {
				Devices json.RawMessage `json:"devices"`
			}
			testutil.DecodeOneJSON(t, stdout, &raw)
			if raw.Devices == nil || string(raw.Devices) == "null" {
				t.Fatalf("stdout = %s, want devices beside the error", stdout)
			}
			if !sameDevices(out.Devices, tt.want) {
				t.Errorf("devices = %+v, want %+v", out.Devices, tt.want)
			}
			if reqs := tt.srv.received(); len(reqs) == 0 || reqs[0].Method != http.MethodPatch {
				t.Errorf("the change was not sent first: %+v", reqs)
			}
		})
	}
}

func TestFleetSetWaitGoesOnWhileTheFleetServiceCannotBeReached(t *testing.T) {
	t.Parallel()
	// The first reads of the device list get no answer, as when the route's
	// load balancer refuses connections for a while; then the list answers
	// with the member at the change.
	s := &waitServer{change: 5,
		drop:    func(read int) bool { return read <= 3 },
		devices: func(int, string) string { return devicePage("", deviceObject(did1, 5, "r2")) }}
	flags := startWaitServer(t, s)
	stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "set", "f1", "--release", "r2", "--wait", "30"}, flags...)...)
	if exit != 0 {
		t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
	}
	var out waitOutput
	testutil.DecodeOneJSON(t, stdout, &out)
	if out.Error != nil || out.Fleet == nil || out.Fleet.Change != 5 {
		t.Fatalf("stdout = %s, want the fleet and no error", stdout)
	}
	want := []waitDevice{{DID: did1, State: "enrolled", DesiredRelease: ptr("r2"), Done: true}}
	if !sameDevices(out.Devices, want) {
		t.Errorf("devices = %+v, want %+v", out.Devices, want)
	}
	s.passesMu.Lock()
	reads := s.reads
	s.passesMu.Unlock()
	if reads < 4 {
		t.Errorf("the device list was read %d times, want the 3 that got no answer and one more", reads)
	}
}

func TestFleetSetWaitThatRunsOutWhileTheFleetServiceCannotBeReachedSaysSoAndExitsOne(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		drop func(read int) bool
		want []waitDevice
	}{
		{"never reached after the change", func(int) bool { return true }, []waitDevice{}},
		{"reached once, then no more", func(read int) bool { return read > 1 },
			[]waitDevice{{DID: did3, State: "enrolled", DesiredRelease: ptr("r1"), Done: false}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := &waitServer{change: 9, drop: tt.drop,
				devices: func(int, string) string { return devicePage("", deviceObject(did3, 4, "r1")) }}
			flags := startWaitServer(t, s)
			start := time.Now()
			stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "set", "f1", "--release", "r2", "--wait", "2"}, flags...)...)
			elapsed := time.Since(start)
			if exit != 1 || elapsed < 2*time.Second || elapsed > 4*time.Second {
				t.Errorf("exit = %d after %s, want 1 after 2 to 4 s; stdout: %s stderr: %s", exit, elapsed, stdout, stderr)
			}
			var out waitOutput
			testutil.DecodeOneJSON(t, stdout, &out)
			if out.Error == nil || out.Error.Code != 1 || out.Error.ErrorType != "timeout" {
				t.Fatalf("stdout = %s, want the timeout envelope with the code 1", stdout)
			}
			for _, part := range []string{"cannot reach the fleet service at https://", "the change stays accepted"} {
				if !strings.Contains(out.Error.Message, part) {
					t.Errorf("message %q does not say %q", out.Error.Message, part)
				}
			}
			if !sameDevices(out.Devices, tt.want) {
				t.Errorf("devices = %+v, want %+v", out.Devices, tt.want)
			}
		})
	}
}

func TestFleetSetWaitEndsAtOnceOnAnyOtherFailureOfARead(t *testing.T) {
	t.Parallel()
	s := &waitServer{change: 9, fail: func(read int) int { return http.StatusInternalServerError },
		devices: func(int, string) string { return devicePage("", deviceObject(did3, 4, "r1")) }}
	flags := startWaitServer(t, s)
	start := time.Now()
	stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "set", "f1", "--release", "r2", "--wait", "30"}, flags...)...)
	if elapsed := time.Since(start); exit != 1 || elapsed > 5*time.Second {
		t.Errorf("exit = %d after %s, want 1 at once; stdout: %s stderr: %s", exit, elapsed, stdout, stderr)
	}
	var out waitOutput
	testutil.DecodeOneJSON(t, stdout, &out)
	if out.Error == nil || out.Error.Code != http.StatusInternalServerError {
		t.Errorf("stdout = %s, want the refusal of the read", stdout)
	}
}

func TestADeviceMetricsWaitGoesOnWhileTheFleetServiceCannotBeReached(t *testing.T) {
	t.Parallel()
	active := testutil.InventoryQMMetrics("active", 5, "")
	s := &waitServer{change: 9, drop: func(read int) bool { return read <= 2 },
		device: func(int) string { return reportingMetrics(did1, "online", 9, 9, active) }}
	flags := startWaitServer(t, s)
	stdout, stderr, exit := runFleetctl(t, nil, append([]string{"device", "metrics", "enable", did1, "--wait", "30"}, flags...)...)
	if exit != 0 {
		t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
	}
	out := printedMetricsWait(t, stdout)
	if out.Error != nil || len(out.Devices) != 1 || !out.Devices[0].Done {
		t.Errorf("stdout = %s, want the device done and no error", stdout)
	}
}

func TestFleetSetWaitGoesOnWhileADevicesReportLagsTheChangeOrAnAppIsOnItsWay(t *testing.T) {
	t.Parallel()
	updated := waitUpdate{Target: "ticker", State: "updated"}
	tests := []struct {
		name   string
		device string
		want   waitDevice
	}{
		{"a report that names an earlier change than the desired state's",
			reportingDevice(did1, 9, "r2", "online", testutil.InventoryReport("d", 8, testutil.InventoryApp("ticker", "updated", ""))),
			waitDevice{DID: did1, State: "online", DesiredRelease: ptr("r2"), Updates: []waitUpdate{updated}}},
		{"a report that names no change",
			reportingDevice(did1, 9, "r2", "online", `{"did":"d","qm":"running"}`),
			waitDevice{DID: did1, State: "online", DesiredRelease: ptr("r2"), Updates: []waitUpdate{}}},
		{"an app that is activating",
			reportingDevice(did1, 9, "r2", "online", testutil.InventoryReport("d", 9, testutil.InventoryApp("ticker", "updated", ""), testutil.InventoryApp("ticker-extra", "activating", ""))),
			waitDevice{DID: did1, State: "online", DesiredRelease: ptr("r2"), Updates: []waitUpdate{updated, {Target: "ticker-extra", State: "activating"}}}},
		{"an app that is staging",
			reportingDevice(did1, 10, "r2", "online", testutil.InventoryReport("d", 10, testutil.InventoryApp("ticker-extra", "staging", ""))),
			waitDevice{DID: did1, State: "online", DesiredRelease: ptr("r2"), Updates: []waitUpdate{{Target: "ticker-extra", State: "staging"}}}},
		{"an app in a state the wait does not know",
			reportingDevice(did1, 9, "r2", "online", testutil.InventoryReport("d", 9, testutil.InventoryApp("ticker-extra", "verifying", ""))),
			waitDevice{DID: did1, State: "online", DesiredRelease: ptr("r2"), Updates: []waitUpdate{{Target: "ticker-extra", State: "verifying"}}}},
		{"an OS update that is staging",
			reportingDevice(did1, 9, "r2", "online", testutil.InventoryReportWithOS("d", 9, testutil.InventoryOSUpdate("staging", ""), testutil.InventoryApp("ticker", "updated", ""))),
			waitDevice{DID: did1, State: "online", DesiredRelease: ptr("r2"), Updates: []waitUpdate{{Target: "os", State: "staging"}, updated}}},
		{"an OS update that is activating",
			reportingDevice(did1, 9, "r2", "online", testutil.InventoryReportWithOS("d", 9, testutil.InventoryOSUpdate("activating", ""), testutil.InventoryApp("ticker", "updated", ""))),
			waitDevice{DID: did1, State: "online", DesiredRelease: ptr("r2"), Updates: []waitUpdate{{Target: "os", State: "activating"}, updated}}},
		{"an OS update that is ready and not held",
			reportingDevice(did1, 9, "r2", "online", testutil.InventoryReportWithOS("d", 9, testutil.InventoryOSUpdate("ready-to-activate", ""))),
			waitDevice{DID: did1, State: "online", DesiredRelease: ptr("r2"), Updates: []waitUpdate{{Target: "os", State: "ready-to-activate"}}}},
		{"an OS update in a state only an app rests in",
			reportingDevice(did1, 9, "r2", "online", testutil.InventoryReportWithOS("d", 9, testutil.InventoryOSUpdate("blocked", "os-too-old"))),
			waitDevice{DID: did1, State: "online", DesiredRelease: ptr("r2"), Updates: []waitUpdate{{Target: "os", State: "blocked", Reason: ptr("os-too-old")}}}},
		{"an OS update that rests beside an app that is on its way",
			reportingDevice(did1, 9, "r2", "online", testutil.InventoryReportWithOS("d", 9, testutil.InventoryOSUpdate("updated", ""), testutil.InventoryApp("ticker", "staging", ""))),
			waitDevice{DID: did1, State: "online", DesiredRelease: ptr("r2"), Updates: []waitUpdate{{Target: "os", State: "updated"}, {Target: "ticker", State: "staging"}}}},
		{"an offline device whose last report names an OS update that is activating",
			reportingDevice(did1, 9, "r2", "offline", testutil.InventoryReportWithOS("d", 9, testutil.InventoryOSUpdate("activating", ""), testutil.InventoryApp("ticker", "updated", ""))),
			waitDevice{DID: did1, State: "offline", DesiredRelease: ptr("r2"), Updates: []waitUpdate{{Target: "os", State: "activating"}, updated}}},
		{"an offline device that was activating an OS image when it last reported, for an earlier change",
			reportingDevice(did1, 9, "r2", "offline", testutil.InventoryReportWithOS("d", 5, testutil.InventoryOSUpdate("activating", ""))),
			waitDevice{DID: did1, State: "offline", DesiredRelease: ptr("r2"), Updates: []waitUpdate{{Target: "os", State: "activating"}}}},
		{"an offline device whose desired state is not worked out under the change yet",
			reportingDevice(did1, 8, "r1", "offline", testutil.InventoryReport("d", 8, testutil.InventoryApp("ticker", "updated", ""))),
			waitDevice{DID: did1, State: "offline", DesiredRelease: ptr("r1"), Updates: []waitUpdate{updated}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// A second device that rests, so that the first alone holds the
			// wait.
			resting := reportingDevice(did2, 9, "r2", "online", testutil.InventoryReport("d", 9, testutil.InventoryApp("ticker", "updated", "")))
			s := &waitServer{change: 9, devices: func(int, string) string { return devicePage("", tt.device, resting) }}
			flags := startWaitServer(t, s)
			start := time.Now()
			stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "set", "f1", "--release", "r2", "--wait", "2"}, flags...)...)
			if elapsed := time.Since(start); exit != 1 || elapsed < 2*time.Second || elapsed > 4*time.Second {
				t.Fatalf("exit = %d after %s, want 1 after 2 to 4 s; stdout: %s stderr: %s", exit, elapsed, stdout, stderr)
			}
			var out waitOutput
			testutil.DecodeOneJSON(t, stdout, &out)
			if out.Error == nil || out.Error.Code != 1 || out.Error.ErrorType != "timeout" || out.Fleet != nil {
				t.Errorf("stdout = %s, want the timeout envelope with the code 1", stdout)
			}
			want := []waitDevice{tt.want, {DID: did2, State: "online", DesiredRelease: ptr("r2"), Done: true, Updates: []waitUpdate{updated}}}
			if got := printedDevices(t, stdout); !reflect.DeepEqual(got, want) {
				t.Errorf("devices = %s, want %+v", stdout, want)
			}
		})
	}
}

func TestFleetSetWaitEndsOnceEveryDeviceRestsAndPrintsEachAppsUpdate(t *testing.T) {
	t.Parallel()
	// The first pass shows one device with an app on its way; from the
	// second on every device rests, each in its own way.
	s := &waitServer{change: 7, devices: func(pass int, _ string) string {
		first := reportingDevice(did1, 7, "r2", "online", testutil.InventoryReport("d", 7,
			testutil.InventoryApp("gateway", "activating", ""), testutil.InventoryApp("ticker", "", "")))
		if pass >= 2 {
			first = reportingDevice(did1, 7, "r2", "online", testutil.InventoryReport("d", 8,
				testutil.InventoryApp("gateway", "updated", ""),
				testutil.InventoryApp("ticker", "", ""),
				testutil.InventoryApp("ticker-extra", "rolled-back", "health-check-failed"),
				testutil.InventoryApp("logger", "failed", "pull-failed"),
				testutil.InventoryApp("maps", "blocked", "os-too-old"),
				testutil.InventoryApp("radio", "awaiting-approval", ""),
				testutil.InventoryApp("nav", "denied", "")))
		}
		return devicePage("", first,
			// Away: its last report, of an earlier change, is all there is.
			reportingDevice(did2, 7, "r2", "offline", testutil.InventoryReport("d", 5, testutil.InventoryApp("gateway", "activating", ""))),
			// Never reported.
			reportingDevice(did3, 7, "r2", "enrolled", "null"))
	}}
	flags := startWaitServer(t, s)
	stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "set", "f1", "--release", "r2", "--wait", "30"}, flags...)...)
	if exit != 0 {
		t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
	}
	var out waitOutput
	testutil.DecodeOneJSON(t, stdout, &out)
	if out.Error != nil || out.Fleet == nil || out.Fleet.Change != 7 {
		t.Errorf("stdout = %s, want the fleet the change was answered with and no error", stdout)
	}
	want := []waitDevice{
		{DID: did1, State: "online", DesiredRelease: ptr("r2"), Done: true, Updates: []waitUpdate{
			{Target: "gateway", State: "updated"},
			{Target: "ticker-extra", State: "rolled-back", Reason: ptr("health-check-failed")},
			{Target: "logger", State: "failed", Reason: ptr("pull-failed")},
			{Target: "maps", State: "blocked", Reason: ptr("os-too-old")},
			{Target: "radio", State: "awaiting-approval"},
			{Target: "nav", State: "denied"},
		}},
		{DID: did2, State: "offline", DesiredRelease: ptr("r2"), Done: true, Updates: []waitUpdate{{Target: "gateway", State: "activating"}}},
		{DID: did3, State: "enrolled", DesiredRelease: ptr("r2"), Done: true, Updates: []waitUpdate{}},
	}
	if got := printedDevices(t, stdout); !reflect.DeepEqual(got, want) {
		t.Errorf("devices = %s, want %+v", stdout, want)
	}
	s.passesMu.Lock()
	passes := s.passes
	s.passesMu.Unlock()
	if passes != 2 {
		t.Errorf("the wait listed the devices %d times, want twice: once with an app activating, once with every device at rest", passes)
	}
}

func TestFleetSetWaitEndsOnAnOSUpdateThatRestsAndPrintsItAsTheTargetOS(t *testing.T) {
	t.Parallel()
	updated := waitUpdate{Target: "ticker", State: "updated"}
	tests := []struct {
		name          string
		state, reason string
		want          []waitUpdate
	}{
		{"no OS update", "", "", []waitUpdate{updated}},
		{"updated", "updated", "", []waitUpdate{{Target: "os", State: "updated"}, updated}},
		{"rolled-back", "rolled-back", "boot-failed", []waitUpdate{{Target: "os", State: "rolled-back", Reason: ptr("boot-failed")}, updated}},
		{"failed", "failed", "type-mismatch", []waitUpdate{{Target: "os", State: "failed", Reason: ptr("type-mismatch")}, updated}},
		{"awaiting-approval", "awaiting-approval", "", []waitUpdate{{Target: "os", State: "awaiting-approval"}, updated}},
		{"denied", "denied", "", []waitUpdate{{Target: "os", State: "denied"}, updated}},
		{"RolledBack of an earlier agent", "RolledBack", "boot-failed", []waitUpdate{{Target: "os", State: "rolled-back", Reason: ptr("boot-failed")}, updated}},
		{"AwaitingApproval of an earlier agent", "AwaitingApproval", "", []waitUpdate{{Target: "os", State: "awaiting-approval"}, updated}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// The first pass shows the OS image being staged; from the second
			// on the OS update is as the case says, and the app rests.
			s := &waitServer{change: 9, devices: func(pass int, _ string) string {
				os := testutil.InventoryOSUpdate("staging", "")
				if pass >= 2 {
					os = testutil.InventoryOSUpdate(tt.state, tt.reason)
				}
				return devicePage("", reportingDevice(did1, 9, "r2", "online",
					testutil.InventoryReportWithOS("d", 9, os, testutil.InventoryApp("ticker", "updated", ""))))
			}}
			flags := startWaitServer(t, s)
			stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "set", "f1", "--release", "r2", "--wait", "30"}, flags...)...)
			if exit != 0 {
				t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			want := []waitDevice{{DID: did1, State: "online", DesiredRelease: ptr("r2"), Done: true, Updates: tt.want}}
			if got := printedDevices(t, stdout); !reflect.DeepEqual(got, want) {
				t.Errorf("devices = %s, want %+v", stdout, want)
			}
			s.passesMu.Lock()
			passes := s.passes
			s.passesMu.Unlock()
			if passes != 2 {
				t.Errorf("the wait listed the devices %d times, want twice: once with the OS image staging, once with the device at rest", passes)
			}
		})
	}
}

func TestFleetSetReturnsAfterTheOneRequestWhenItNeedNotWait(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		args     []string
		wantBody string
	}{
		{"without --wait", []string{"fleet", "set", "f1", "--release", "r2"}, `{"release":"r2"}`},
		{"with --wait and no release", []string{"fleet", "set", "f1", "--update-mode", "safe", "--wait", "60"}, `{"update_mode":"safe"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// A device list that would never reach the change: asking for it
			// would make the command wait.
			s := &waitServer{change: 5, devices: func(int, string) string {
				return devicePage("", deviceObject(did1, 1, "r1"))
			}}
			flags := startWaitServer(t, s)
			start := time.Now()
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.args, flags...)...)
			elapsed := time.Since(start)
			if exit != 0 {
				t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			if elapsed >= 5*time.Second {
				t.Errorf("returned after %s, want under 5 s", elapsed)
			}
			if !sameJSON(t, []byte(stdout), []byte(fleetObject(5))) {
				t.Errorf("stdout = %s, want the fleet object %s", stdout, fleetObject(5))
			}
			reqs := s.received()
			if len(reqs) != 1 {
				t.Fatalf("test server got %d requests, want 1: %+v", len(reqs), reqs)
			}
			if reqs[0].Method != http.MethodPatch || !sameJSON(t, reqs[0].Body, []byte(tt.wantBody)) {
				t.Errorf("request = %s %s %s, want PATCH %s", reqs[0].Method, reqs[0].Path, reqs[0].Body, tt.wantBody)
			}
		})
	}
}

// metricsWaitOutput is what a metrics command with --wait prints: the fleet
// or the device the change was answered with on success, the error envelope
// on a timeout, and the devices in both.
type metricsWaitOutput struct {
	Fleet  json.RawMessage `json:"fleet"`
	Device json.RawMessage `json:"device"`
	Error  *struct {
		Code      int    `json:"code"`
		Message   string `json:"message"`
		ErrorType string `json:"error_type"`
	} `json:"error"`
	Devices []metricsWaitDevice `json:"devices"`
}

// metricsWaitDevice is one device of a metrics command's wait: its state,
// whether the wait is done with it, and the entry of the metrics collection
// in QM of its last report, null when there is none.
type metricsWaitDevice struct {
	DID     string          `json:"did"`
	State   string          `json:"state"`
	Done    bool            `json:"done"`
	Metrics json.RawMessage `json:"metrics"`
}

// printedMetricsWait decodes what a metrics command with --wait printed, and
// fails the test when its devices are not a list or one of them is printed
// with other keys than did, state, done and metrics.
func printedMetricsWait(t *testing.T, stdout string) metricsWaitOutput {
	t.Helper()
	var raw struct {
		Devices json.RawMessage `json:"devices"`
	}
	testutil.DecodeOneJSON(t, stdout, &raw)
	var devices []map[string]json.RawMessage
	if err := json.Unmarshal(raw.Devices, &devices); err != nil || devices == nil {
		t.Fatalf("stdout = %s, want a list of devices", stdout)
	}
	for _, d := range devices {
		keys := make([]string, 0, len(d))
		for k := range d {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != "did,done,metrics,state" {
			t.Errorf("the device %s is printed with the keys %v, want did, done, metrics and state", d["did"], keys)
		}
	}
	var out metricsWaitOutput
	testutil.DecodeOneJSON(t, stdout, &out)
	return out
}

// sameMetricsDevices reports whether got and want list the same devices, in
// the same order, with the same metrics; a metrics entry of nil is null.
func sameMetricsDevices(t *testing.T, got, want []metricsWaitDevice) bool {
	t.Helper()
	if len(got) != len(want) {
		return false
	}
	orNull := func(m json.RawMessage) []byte {
		if len(m) == 0 {
			return []byte("null")
		}
		return m
	}
	for i := range got {
		g, w := got[i], want[i]
		if g.DID != w.DID || g.State != w.State || g.Done != w.Done || !sameJSON(t, orNull(g.Metrics), orNull(w.Metrics)) {
			return false
		}
	}
	return true
}

// reportingMetrics is reportingDevice for a device of fleet f1 in state whose
// desired state is of change and whose last report names reported and carries
// the entry qm of its metrics collection in QM, a value of
// testutil.InventoryQMMetrics, or no metrics at all for "".
func reportingMetrics(did, state string, change, reported int, qm string) string {
	report := testutil.InventoryReport("d", int64(reported))
	if qm != "" {
		report = testutil.InventoryReportWithMetrics("d", int64(reported), qm)
	}
	return reportingDevice(did, change, "r2", state, report)
}

func TestMetricsCommandsWithWaitReturnOnceEveryDeviceConcernedReportsWhereItsCollectionStands(t *testing.T) {
	t.Parallel()
	active := testutil.InventoryQMMetrics("active", 5, "")
	inactive := testutil.InventoryQMMetrics("inactive", 0, "")
	tests := []struct {
		name         string
		args         []string
		method, path string
		body         string // "" for a request without one
		fleet        bool   // the fleet's members are concerned, else the one device
		qm           string // the entry the devices report from the second pass on
	}{
		{"fleet metrics enable", []string{"fleet", "metrics", "enable", "f1", "--interval", "5", "--wait", "10"},
			http.MethodPut, "/api/v1/fleets/f1/metrics", `{"enabled":true,"interval_seconds":5}`, true, active},
		{"fleet metrics disable", []string{"fleet", "metrics", "disable", "f1", "--wait", "10"},
			http.MethodPut, "/api/v1/fleets/f1/metrics", `{"enabled":false}`, true, inactive},
		{"device metrics enable", []string{"device", "metrics", "enable", did1, "--wait", "10"},
			http.MethodPut, "/api/v1/devices/" + did1 + "/metrics", `{"enabled":true}`, false, active},
		{"device metrics disable", []string{"device", "metrics", "disable", did1, "--wait", "10"},
			http.MethodPut, "/api/v1/devices/" + did1 + "/metrics", `{"enabled":false}`, false, inactive},
		{"device metrics clear", []string{"device", "metrics", "clear", did1, "--wait", "10"},
			http.MethodDelete, "/api/v1/devices/" + did1 + "/metrics", "", false, active},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// The first pass shows a device whose report carries no metrics
			// yet; from the second on every device concerned reports qm.
			first := func(pass int) string {
				if pass >= 2 {
					return reportingMetrics(did1, "online", 7, 7, tt.qm)
				}
				return reportingMetrics(did1, "online", 7, 7, "")
			}
			s := &waitServer{change: 7,
				devices: func(pass int, _ string) string {
					return devicePage("", first(pass), reportingMetrics(did2, "online", 7, 8, tt.qm))
				},
				device: first,
			}
			flags := startWaitServer(t, s)
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.args, flags...)...)
			if exit != 0 {
				t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			out := printedMetricsWait(t, stdout)
			if out.Error != nil {
				t.Errorf("stdout = %s, want no error", stdout)
			}
			want := []metricsWaitDevice{{DID: did1, State: "online", Done: true, Metrics: json.RawMessage(tt.qm)}}
			object, answer, other := out.Device, deviceObject(did1, 7, "r2"), out.Fleet
			listed := "/api/v1/devices/" + did1
			if tt.fleet {
				want = append(want, metricsWaitDevice{DID: did2, State: "online", Done: true, Metrics: json.RawMessage(tt.qm)})
				object, answer, other = out.Fleet, fleetObject(7), out.Device
				listed = "/api/v1/devices"
			}
			if object == nil || !sameJSON(t, object, []byte(answer)) || other != nil {
				t.Errorf("stdout = %s, want the answer to the change, %s, and nothing else beside the devices", stdout, answer)
			}
			if !sameMetricsDevices(t, out.Devices, want) {
				t.Errorf("devices = %+v, want %+v", out.Devices, want)
			}

			reqs := s.received()
			if len(reqs) != 3 {
				t.Fatalf("test server got %d requests, want the change and two passes: %+v", len(reqs), reqs)
			}
			if r := reqs[0]; r.Method != tt.method || r.Path != tt.path || (tt.body == "") != (len(r.Body) == 0) ||
				(tt.body != "" && !sameJSON(t, r.Body, []byte(tt.body))) {
				t.Errorf("first request = %s %s %s, want %s %s %s", r.Method, r.Path, r.Body, tt.method, tt.path, tt.body)
			}
			for _, r := range reqs[1:] {
				if r.Method != http.MethodGet || r.Path != listed || (tt.fleet && r.Query.Get("fleet") != "f1") {
					t.Errorf("request = %s %s?%s, want GET %s of fleet f1 or of the one device", r.Method, r.Path, r.Query.Encode(), listed)
				}
			}
		})
	}

	t.Run("a fleet without members", func(t *testing.T) {
		t.Parallel()
		s := &waitServer{change: 3, devices: func(int, string) string { return devicePage("") }}
		flags := startWaitServer(t, s)
		start := time.Now()
		stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "metrics", "enable", "f1", "--wait", "60"}, flags...)...)
		if elapsed := time.Since(start); exit != 0 || elapsed > 5*time.Second {
			t.Fatalf("exit = %d after %s, want 0 at once; stdout: %s stderr: %s", exit, elapsed, stdout, stderr)
		}
		if out := printedMetricsWait(t, stdout); !sameJSON(t, out.Fleet, []byte(fleetObject(3))) || len(out.Devices) != 0 {
			t.Errorf("stdout = %s, want the fleet and no devices", stdout)
		}
		if n := len(s.received()); n != 2 {
			t.Errorf("test server got %d requests, want the change and one device list", n)
		}
	})
}

func TestMetricsCommandsWithAWaitThatIsNotOneToThreeThousandSixHundredSecondsSendNoRequest(t *testing.T) {
	t.Parallel()
	commands := [][]string{
		{"fleet", "metrics", "enable", "f1"},
		{"fleet", "metrics", "disable", "f1"},
		{"device", "metrics", "enable", did1},
		{"device", "metrics", "disable", did1},
		{"device", "metrics", "clear", did1},
	}
	for _, command := range commands {
		for _, wait := range []string{"0", "3601"} {
			t.Run(strings.Join(command[:3], " ")+" --wait "+wait, func(t *testing.T) {
				t.Parallel()
				s, flags := startCatalogServer(t, http.StatusOK, `{}`)
				args := append(append(append([]string(nil), command...), "--wait", wait), flags...)
				stdout, stderr, exit := runFleetctl(t, nil, args...)
				if exit != 2 {
					t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
				}
				var env errorEnvelope
				testutil.DecodeOneJSON(t, stdout, &env)
				if env.Error == nil {
					t.Fatalf("stdout is not an error envelope: %s", stdout)
				}
				if env.Error.ErrorType != "usage" || env.Error.Code != 2 || !strings.Contains(env.Error.Message, "--wait "+wait) {
					t.Errorf("error = {code %d, error_type %q, message %q}, want {code 2, error_type \"usage\"} naming --wait %s",
						env.Error.Code, env.Error.ErrorType, env.Error.Message, wait)
				}
				if n := len(s.received()); n != 0 {
					t.Errorf("test server got %d requests, want 0", n)
				}
			})
		}
	}
}

func TestADeviceMetricsWaitCountsTheDeviceDoneOnceItsReportForTheChangeSaysWhereItsCollectionStands(t *testing.T) {
	t.Parallel()
	active := testutil.InventoryQMMetrics("active", 5, "")
	withOS := strings.TrimSuffix(testutil.InventoryReportWithOS("d", 9, testutil.InventoryOSUpdate("activating", "")), "}") +
		`,"metrics":{"qm":` + active + `}}`
	tests := []struct {
		name    string
		device  string
		done    bool
		metrics string // the device's metrics in the output
	}{
		{"a desired state of an earlier change", reportingMetrics(did1, "online", 8, 8, active), false, active},
		{"a device that never reported", reportingDevice(did1, 9, "r2", "enrolled", "null"), true, "null"},
		{"an offline device with an old report", reportingMetrics(did1, "offline", 9, 5, ""), true, "null"},
		{"an online device whose report names an earlier change", reportingMetrics(did1, "online", 9, 8, active), false, active},
		{"an online device whose report carries no metrics", reportingMetrics(did1, "online", 9, 9, ""), false, "null"},
		{"a report whose metrics have no entry for QM",
			reportingDevice(did1, 9, "r2", "online", `{"did":"d","desired_change":9,"apps":[],"metrics":{}}`), false, "null"},
		{"collection Active", reportingMetrics(did1, "online", 9, 9, active), true, active},
		{"collection Inactive", reportingMetrics(did1, "online", 9, 10, testutil.InventoryQMMetrics("inactive", 0, "")),
			true, testutil.InventoryQMMetrics("inactive", 0, "")},
		{"collection Failed", reportingMetrics(did1, "online", 9, 9, testutil.InventoryQMMetrics("failed", 0, "pmcd-not-found")),
			true, testutil.InventoryQMMetrics("failed", 0, "pmcd-not-found")},
		{"collection Starting", reportingMetrics(did1, "online", 9, 9, testutil.InventoryQMMetrics("starting", 5, "")),
			false, testutil.InventoryQMMetrics("starting", 5, "")},
		{"an app staging beside collection Active",
			reportingDevice(did1, 9, "r2", "online", testutil.InventoryReportWithMetrics("d", 9, active, testutil.InventoryApp("ticker", "staging", ""))),
			true, active},
		{"an OS image activating beside collection Active", reportingDevice(did1, 9, "r2", "online", withOS), true, active},
		{"a report that is a list", reportingDevice(did1, 9, "r2", "online", `[{"metrics":{"qm":`+active+`}}]`), false, "null"},
		{"a report that is a string", reportingDevice(did1, 9, "r2", "online", `"metrics"`), false, "null"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := &waitServer{change: 9, device: func(int) string { return tt.device }}
			flags := startWaitServer(t, s)
			start := time.Now()
			stdout, stderr, exit := runFleetctl(t, nil, append([]string{"device", "metrics", "enable", did1, "--wait", "2"}, flags...)...)
			elapsed := time.Since(start)
			out := printedMetricsWait(t, stdout)
			var device struct {
				State string `json:"state"`
			}
			if err := json.Unmarshal([]byte(tt.device), &device); err != nil {
				t.Fatal(err)
			}
			want := []metricsWaitDevice{{DID: did1, State: device.State, Done: tt.done, Metrics: json.RawMessage(tt.metrics)}}
			if !sameMetricsDevices(t, out.Devices, want) {
				t.Errorf("devices = %s, want %+v with the metrics %s", stdout, want, tt.metrics)
			}
			if tt.done {
				if exit != 0 || out.Error != nil || !sameJSON(t, out.Device, []byte(deviceObject(did1, 9, "r2"))) {
					t.Errorf("exit = %d, want 0 with the device and no error; stdout: %s stderr: %s", exit, stdout, stderr)
				}
				return
			}
			if exit != 1 || elapsed < 2*time.Second || elapsed > 4*time.Second {
				t.Errorf("exit = %d after %s, want 1 after 2 to 4 s; stdout: %s stderr: %s", exit, elapsed, stdout, stderr)
			}
			if out.Error == nil || out.Error.Code != 1 || out.Error.ErrorType != "timeout" || out.Device != nil {
				t.Errorf("stdout = %s, want the timeout envelope with the code 1 and no device", stdout)
			}
		})
	}
}

func TestFleetMetricsWaitThatRunsOutPrintsTheDevicesReachedAndExitsOne(t *testing.T) {
	t.Parallel()
	active := testutil.InventoryQMMetrics("active", 5, "")
	s := &waitServer{change: 9, devices: func(int, string) string {
		// The second member never names the change.
		return devicePage("", reportingMetrics(did1, "online", 9, 9, active), reportingMetrics(did2, "online", 4, 4, ""))
	}}
	flags := startWaitServer(t, s)
	start := time.Now()
	stdout, stderr, exit := runFleetctl(t, nil, append([]string{"fleet", "metrics", "enable", "f1", "--wait", "2"}, flags...)...)
	if elapsed := time.Since(start); exit != 1 || elapsed < 2*time.Second || elapsed > 4*time.Second {
		t.Errorf("exit = %d after %s, want 1 after 2 to 4 s; stdout: %s stderr: %s", exit, elapsed, stdout, stderr)
	}
	out := printedMetricsWait(t, stdout)
	if out.Error == nil || out.Error.Code != 1 || out.Error.ErrorType != "timeout" || out.Error.Message == "" {
		t.Fatalf("stdout = %s, want the timeout envelope with the code 1 and a message", stdout)
	}
	if out.Fleet != nil {
		t.Errorf("stdout = %s, want no fleet beside the error", stdout)
	}
	want := []metricsWaitDevice{
		{DID: did1, State: "online", Done: true, Metrics: json.RawMessage(active)},
		{DID: did2, State: "online", Done: false, Metrics: json.RawMessage("null")},
	}
	if !sameMetricsDevices(t, out.Devices, want) {
		t.Errorf("devices = %+v, want %+v", out.Devices, want)
	}
	changes := 0
	for _, r := range s.received() {
		if r.Method != http.MethodGet {
			changes++
			if r.Method != http.MethodPut || r.Path != "/api/v1/fleets/f1/metrics" {
				t.Errorf("request = %s %s, want the one PUT of the fleet's metrics", r.Method, r.Path)
			}
		}
	}
	if changes != 1 {
		t.Errorf("test server got %d changes, want the one PUT, which stays", changes)
	}
}

// ptr returns a pointer to s.
func ptr(s string) *string { return &s }

// sameDevices reports whether got and want list the same devices in the same
// order.
func sameDevices(got, want []waitDevice) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		g, w := got[i], want[i]
		if g.DID != w.DID || g.State != w.State || g.Done != w.Done {
			return false
		}
		if (g.DesiredRelease == nil) != (w.DesiredRelease == nil) ||
			(g.DesiredRelease != nil && *g.DesiredRelease != *w.DesiredRelease) {
			return false
		}
	}
	return true
}

// startWithReportingDevice starts a broker and the real fleet service beside
// it, enrolls the device did1 as a device of the device type demo-a, and
// returns a runner of fleetctl with the admin token, the service, and a
// client of the broker that holds the device's certificate.
func startWithReportingDevice(t *testing.T) (run func(want int, args ...string) string, svc *fleetdtest.Service, device *fleetdtest.Client) {
	t.Helper()
	logrus.SetOutput(io.Discard)
	b := fleetdtest.StartBroker(t)
	svc = fleetdtest.StartWith(t, fleetdtest.Config{Broker: b})
	run = operator(t, svc.URL, svc.AdminToken)
	run(0, "device-type", "create", writeFile(t, "demo-a.json",
		`{"name":"demo-a","os_image_repository":"ghcr.io/ns/os","architecture":"aarch64"}`))
	svc.RequestEnrollment(t, did1, "demo-a")
	run(0, "enrollment", "approve", did1)
	return run, svc, b.Connect(t, did1)
}

func TestDeviceShowPrintsTheDevicesLastReportAndWhenItArrivedOrNullForBoth(t *testing.T) {
	run, svc, device := startWithReportingDevice(t)
	show := func() map[string]json.RawMessage {
		t.Helper()
		stdout := run(0, "device", "show", did1)
		var shown map[string]json.RawMessage
		testutil.DecodeOneJSON(t, stdout, &shown)
		for _, key := range []string{"actual", "last_seen", "desired"} {
			if _, ok := shown[key]; !ok {
				t.Fatalf("device show printed no %q: %s", key, stdout)
			}
		}
		return shown
	}

	if shown := show(); string(shown["actual"]) != "null" || string(shown["last_seen"]) != "null" {
		t.Errorf("device show of a device that never reported printed actual %s and last_seen %s, want null for both",
			shown["actual"], shown["last_seen"])
	}

	report := `{"did":"` + did1 + `","qm":"running","os":{"booted":{"digest":"sha256:abc"}}}`
	device.Publish(t, fleetdtest.InventoryPublication(did1, []byte(report)))
	deadline := time.Now().Add(10 * time.Second)
	shown := show()
	for !sameJSON(t, shown["actual"], []byte(report)) {
		if time.Now().After(deadline) {
			t.Fatalf("device show printed actual %s 10 s after the report, want %s", shown["actual"], report)
		}
		shown = show()
	}
	var seen time.Time
	if err := json.Unmarshal(shown["last_seen"], &seen); err != nil || time.Since(seen).Abs() > 10*time.Second {
		t.Errorf("device show printed last_seen %s (%v), want the time the report arrived, just now", shown["last_seen"], err)
	}
	var state string
	if err := json.Unmarshal(shown["state"], &state); err != nil || state != "online" {
		t.Errorf("device show printed the state %s, want Online", shown["state"])
	}
	_, rest := svc.Do(t, http.MethodGet, "/api/v1/devices/"+did1, svc.AdminToken, nil)
	var answered map[string]json.RawMessage
	fleetdtest.Decode(t, rest, &answered)
	if !sameJSON(t, shown["last_seen"], answered["last_seen"]) || !sameJSON(t, shown["actual"], answered["actual"]) {
		t.Errorf("device show printed actual %s seen at %s, want what the REST API answers, %s at %s",
			shown["actual"], shown["last_seen"], answered["actual"], answered["last_seen"])
	}
}

func TestDeviceShowPrintsWhenTheDevicesCertificateExpiresAndTheCAItIsUnder(t *testing.T) {
	run, svc, _ := startWithReportingDevice(t)
	stdout := run(0, "device", "show", did1)
	var shown map[string]json.RawMessage
	testutil.DecodeOneJSON(t, stdout, &shown)
	raw, ok := shown["certificate"]
	if !ok {
		t.Fatalf("device show printed no \"certificate\": %s", stdout)
	}
	var certificate map[string]string
	if err := json.Unmarshal(raw, &certificate); err != nil || len(certificate) != 2 {
		t.Fatalf("device show printed the certificate %s (%v), want an object of not_after and ca", raw, err)
	}
	// The device was approved just now, and its certificate is valid for 365
	// days.
	notAfter, err := time.Parse(time.RFC3339, certificate["not_after"])
	if want := time.Now().Add(365 * 24 * time.Hour); err != nil || notAfter.Sub(want).Abs() > time.Minute {
		t.Errorf("device show printed the certificate's not_after %q (%v), want an RFC 3339 time 365 days from now, about %s",
			certificate["not_after"], err, want.UTC().Format(time.RFC3339))
	}
	if ca := certificate["ca"]; len(ca) != 64 || strings.Trim(ca, "0123456789abcdef") != "" {
		t.Errorf("device show printed the certificate's ca %q, want the 64 hexadecimal characters of a SHA-256 fingerprint", ca)
	}
	_, rest := svc.Do(t, http.MethodGet, "/api/v1/devices/"+did1, svc.AdminToken, nil)
	var answered map[string]json.RawMessage
	fleetdtest.Decode(t, rest, &answered)
	if !sameJSON(t, raw, answered["certificate"]) {
		t.Errorf("device show printed the certificate %s, want what the REST API answers, %s", raw, answered["certificate"])
	}
}

func TestStatusPrintsWhetherTheBrokerIsConnectedAndTheDevicesOfEachState(t *testing.T) {
	run, svc, device := startWithReportingDevice(t)
	svc.RequestEnrollment(t, did2, "demo-a")
	run(0, "enrollment", "approve", did2)
	device.Publish(t, fleetdtest.InventoryPublication(did1, []byte(`{"did":"`+did1+`"}`)))

	const want = `{"broker":"connected","devices":{"online":1,"offline":0,"enrolled":1}}`
	deadline := time.Now().Add(10 * time.Second)
	stdout := run(0, "status")
	for !sameJSON(t, []byte(stdout), []byte(want)) {
		if time.Now().After(deadline) {
			t.Fatalf("status printed %s 10 s after the device's report, want %s", stdout, want)
		}
		stdout = run(0, "status")
	}
	status, answered := svc.Do(t, http.MethodGet, "/api/v1/status", svc.AdminToken, nil)
	if status != http.StatusOK || !sameJSON(t, []byte(stdout), answered) {
		t.Errorf("status printed %s, want what GET /api/v1/status answers, %d %s", stdout, status, answered)
	}

	// A credential without devices:read is refused, and fleetctl prints the
	// refusal and exits 1.
	token := svc.CreateToken(t, svc.CreateLocalUser(t, "agent"), "fleets:read")
	refused, stderr, exit := runFleetctl(t, nil, "status", "--endpoint-url", svc.URL, "--api-key", token)
	var env errorEnvelope
	testutil.DecodeOneJSON(t, refused, &env)
	if exit != 1 || env.Error == nil || env.Error.ErrorType != "forbidden" || strings.Contains(refused, "broker") {
		t.Errorf("status without devices:read: exit %d, stdout %s, stderr %s; want exit 1 and the refusal forbidden alone", exit, refused, stderr)
	}
}

func TestDeviceAndFleetUpdateNowSendTheNudgesRequestWithTheTimesGivenAndPrintTheAnswer(t *testing.T) {
	t.Parallel()
	nudges := `{"nudges":[{"did":"` + did1 + `","state":"acknowledged"},{"did":"` + did2 + `","state":"expired"}]}`
	tests := []oneRequestCase{
		{"device update now", args("device", "update", did1, "--now"),
			http.StatusOK, nudges, http.MethodPost, "/api/v1/devices/" + did1 + "/update", url.Values{}, `{}`, nudges},
		{"device update now with a time-to-live", args("device", "update", did1, "--now", "--ttl", "86400"),
			http.StatusOK, nudges, http.MethodPost, "/api/v1/devices/" + did1 + "/update", url.Values{}, `{"ttl_seconds":86400}`, nudges},
		{"device update now with a wait", args("device", "update", did1, "--now", "--wait", "1"),
			http.StatusOK, nudges, http.MethodPost, "/api/v1/devices/" + did1 + "/update", url.Values{}, `{"wait_seconds":1}`, nudges},
		{"device update now with both", args("device", "update", did1, "--now", "--ttl", "1", "--wait", "300"),
			http.StatusOK, nudges, http.MethodPost, "/api/v1/devices/" + did1 + "/update", url.Values{}, `{"ttl_seconds":1,"wait_seconds":300}`, nudges},
		{"fleet update now", args("fleet", "update", "f1", "--now"),
			http.StatusOK, nudges, http.MethodPost, "/api/v1/fleets/f1/update", url.Values{}, `{}`, nudges},
		{"fleet update now with both", args("fleet", "update", "f1", "--now", "--ttl", "60", "--wait", "5"),
			http.StatusOK, nudges, http.MethodPost, "/api/v1/fleets/f1/update", url.Values{}, `{"ttl_seconds":60,"wait_seconds":5}`, nudges},
		{"fleet update now of a fleet without members", args("fleet", "update", "f1", "--now"),
			http.StatusOK, `{"nudges":[]}`, http.MethodPost, "/api/v1/fleets/f1/update", url.Values{}, `{}`, `{"nudges":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.check(t)
		})
	}
}

func TestAnUpdateNowIsGivenItsWaitAndThirtySecondsMoreToBeAnswered(t *testing.T) {
	t.Parallel()
	nudges := `{"nudges":[{"did":"` + did1 + `","state":"sent"}]}`
	// With a wait of 2 s the fleet service has 32 s: a second more than any
	// other request gets, and a second less than the answer below takes.
	update := func(flags []string) []string {
		return append([]string{"device", "update", did1, "--now", "--wait", "2"}, flags...)
	}

	t.Run("an answer after 31 s is printed", func(t *testing.T) {
		t.Parallel()
		ca := newTestCA(t)
		srv := startTLSServer(t, ca, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-time.After(31 * time.Second):
				writeJSON(w, http.StatusOK, json.RawMessage(nudges))
			case <-r.Context().Done():
			}
		}))
		stdout, stderr, exit := runFleetctl(t, nil, update(connFlags(srv, ca))...)
		var printed, want any
		if exit != 0 {
			t.Fatalf("exit = %d, want 0; stdout: %s stderr: %s", exit, stdout, stderr)
		}
		testutil.DecodeOneJSON(t, stdout, &printed)
		testutil.DecodeOneJSON(t, nudges, &want)
		if fmt.Sprint(printed) != fmt.Sprint(want) {
			t.Errorf("printed %s, want the answer that came after 31 s, %s", stdout, nudges)
		}
	})

	t.Run("a fleet service that does not answer is given up after 32 s", func(t *testing.T) {
		t.Parallel()
		ca := newTestCA(t)
		srv := startTLSServer(t, ca, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			// The server tells of a caller that is gone once the request
			// is read to its end.
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}))
		start := time.Now()
		stdout, stderr, exit := runFleetctl(t, nil, update(connFlags(srv, ca))...)
		if elapsed := time.Since(start); elapsed < 32*time.Second || elapsed > 40*time.Second {
			t.Errorf("returned after %s, want after the wait of 2 s and 30 s more", elapsed)
		}
		var env errorEnvelope
		testutil.DecodeOneJSON(t, stdout, &env)
		if exit != 2 || env.Error == nil || env.Error.ErrorType != "unreachable" {
			t.Errorf("exit = %d, stdout: %s stderr: %s; want exit 2 and the error unreachable", exit, stdout, stderr)
		}
	})
}

func TestDeviceAndFleetUpdateWithoutNowOrWithTimesOutOfRangeSendNoRequest(t *testing.T) {
	t.Parallel()
	type refusal struct {
		name  string
		args  []string
		named string // what the message must name
	}
	var tests []refusal
	for _, target := range [][]string{{"device", "update", did1}, {"fleet", "update", "f1"}} {
		command := strings.Join(target[:2], " ")
		with := func(more ...string) []string { return append(append([]string(nil), target...), more...) }
		tests = append(tests,
			refusal{command + " without --now", with(), "--now"},
			refusal{command + " with the times and without --now", with("--ttl", "60", "--wait", "5"), "--now"},
			refusal{command + " with --now=false", with("--now=false"), "--now"},
		)
		for _, ttl := range []string{"0", "86401", "-1", "1.5", "x"} {
			tests = append(tests, refusal{command + " --ttl " + ttl, with("--now", "--ttl", ttl), "--ttl"})
		}
		for _, wait := range []string{"0", "301", "-1", "1.5", "x"} {
			tests = append(tests, refusal{command + " --wait " + wait, with("--now", "--wait", wait), "--wait"})
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, flags := startCatalogServer(t, http.StatusOK, `{"nudges":[]}`)
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.args, flags...)...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.ErrorType != "usage" || env.Error.Code != 2 {
				t.Errorf("error = {code %d, error_type %q, message %q}, want {code 2, error_type \"usage\"}",
					env.Error.Code, env.Error.ErrorType, env.Error.Message)
			}
			if !strings.Contains(env.Error.Message, tt.named) {
				t.Errorf("message %q does not name %s", env.Error.Message, tt.named)
			}
			if n := len(s.received()); n != 0 {
				t.Errorf("test server got %d requests, want 0", n)
			}
		})
	}
}
