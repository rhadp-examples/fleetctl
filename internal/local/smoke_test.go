package local

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fleetctlRunTimeout bounds one run of fleetctl.
const fleetctlRunTimeout = 60 * time.Second

// fleetctlEnv is the test process's environment without fleetctl's settings,
// with HOME a directory of the test's own, so that no configuration of the
// user's is read or written.
func fleetctlEnv(t *testing.T) []string {
	t.Helper()
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "FLEETCTL_") || name == "HOME" || name == "ENDPOINT_URL" || name == "API_KEY" {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "HOME="+t.TempDir())
}

// runFleetctl runs the built fleetctl with args, stdin closed, and returns its
// stdout, stderr and exit code.
func runFleetctl(t *testing.T, env []string, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), fleetctlRunTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, fleetctlBin, args...)
	cmd.Env = env
	cmd.Stdin = nil
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut

	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("fleetctl %v did not return within %s; stderr: %s", args, fleetctlRunTimeout, errOut.String())
	}
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run fleetctl %v: %v", args, err)
		}
		return out.String(), errOut.String(), exitErr.ExitCode()
	}
	return out.String(), errOut.String(), 0
}

// decodeOne parses s as exactly one JSON value into v.
func decodeOne(t *testing.T, s string, v any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(v); err != nil {
		t.Fatalf("stdout is not JSON: %v\nstdout: %q", err, s)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout holds more than one JSON value: %q", s)
	}
}

func TestOperatorStartsTheServiceAndReachesItWithFleetctl(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	plain, tlsPort := freePort(t), freePort(t)

	start := time.Now()
	stdout, stderr, exit := localUp(t, fleetdEnv("ADMIN_EMAIL="+testAdminEmail), stateDir, plain, tlsPort)
	if exit != 0 {
		t.Fatalf("fleetd local up exit = %d, want 0; stderr: %s", exit, stderr)
	}
	ep := decodeEndpoint(t, stdout)
	token, err := os.ReadFile(ep.AdminTokenFile)
	if err != nil {
		t.Fatalf("read admin token: %v", err)
	}
	conn := []string{
		"--endpoint-url", ep.EndpointURL,
		"--api-key", strings.TrimSpace(string(token)),
		"--ca-file", ep.CAFile,
	}
	env := fleetctlEnv(t)

	stdout, stderr, exit = runFleetctl(t, env, append([]string{"version"}, conn...)...)
	elapsed := time.Since(start)
	if exit != 0 {
		t.Fatalf("fleetctl version exit = %d, want 0; stdout: %s; stderr: %s", exit, stdout, stderr)
	}
	if elapsed > 30*time.Second {
		t.Errorf("fleetctl version answered %s after fleetd local up started, want at most 30 s", elapsed)
	}
	var version struct {
		ServerVersion *struct {
			Version string `json:"go_version"`
		} `json:"server_version"`
	}
	decodeOne(t, stdout, &version)
	if version.ServerVersion == nil || version.ServerVersion.Version == "" {
		t.Errorf("fleetctl version printed no server version: %s; stderr: %s", stdout, stderr)
	}

	stdout, stderr, exit = runFleetctl(t, env, append([]string{"ca", "show"}, conn...)...)
	if exit != 0 {
		t.Fatalf("fleetctl ca show exit = %d, want 0; stdout: %s; stderr: %s", exit, stdout, stderr)
	}
	var ca struct {
		Certificates []struct {
			PEM string `json:"pem"`
		} `json:"certificates"`
	}
	decodeOne(t, stdout, &ca)
	caFile, err := os.ReadFile(ep.CAFile)
	if err != nil {
		t.Fatalf("read CA file: %v", err)
	}
	if len(ca.Certificates) != 1 {
		t.Fatalf("fleetctl ca show printed %d certificates, want 1: %s", len(ca.Certificates), stdout)
	}
	if ca.Certificates[0].PEM != string(caFile) {
		t.Errorf("fleetctl ca show printed pem %q, want the CA file's %q", ca.Certificates[0].PEM, caFile)
	}

	info, err := os.Stat(ep.AdminTokenFile)
	if err != nil {
		t.Fatalf("stat admin token file: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("admin token file mode = %o, want 600", mode)
	}

	if _, stderr, exit := localDown(t, stateDir); exit != 0 {
		t.Fatalf("fleetd local down exit = %d, want 0; stderr: %s", exit, stderr)
	}
	for _, port := range []int{plain, tlsPort} {
		if listens(loopback(port)) {
			t.Errorf("something listens on port %d after fleetd local down", port)
		}
	}
	for _, name := range []string{DBFile, CACertFile, AdminTokenFile} {
		if _, err := os.Stat(filepath.Join(stateDir, name)); err != nil {
			t.Errorf("%s is gone from the state directory after down: %v", name, err)
		}
	}
}
