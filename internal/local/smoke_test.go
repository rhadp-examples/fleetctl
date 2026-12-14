package local

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/testutil"
)

// fleetctlRunTimeout bounds one run of fleetctl.
const fleetctlRunTimeout = 60 * time.Second

// runFleetctl runs the built fleetctl with args, stdin closed and HOME a
// directory of the test's own.
func runFleetctl(t *testing.T, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	return testutil.Run(t, fleetctlBin, testutil.FleetctlEnv(t.TempDir()), nil, fleetctlRunTimeout, args...)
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

	stdout, stderr, exit = runFleetctl(t, append([]string{"version"}, conn...)...)
	elapsed := time.Since(start)
	if exit != 0 {
		t.Fatalf("fleetctl version exit = %d, want 0; stdout: %s; stderr: %s", exit, stdout, stderr)
	}
	if elapsed > 30*time.Second {
		t.Errorf("fleetctl version answered %s after fleetd local up started, want at most 30 s", elapsed)
	}
	var version struct {
		ServerVersion *struct {
			// apikit's /version names the build's version go_version.
			BuildVersion string `json:"go_version"`
		} `json:"server_version"`
	}
	testutil.DecodeOneJSON(t, stdout, &version)
	if version.ServerVersion == nil || version.ServerVersion.BuildVersion == "" {
		t.Errorf("fleetctl version printed no server version: %s; stderr: %s", stdout, stderr)
	}

	stdout, stderr, exit = runFleetctl(t, append([]string{"ca", "show"}, conn...)...)
	if exit != 0 {
		t.Fatalf("fleetctl ca show exit = %d, want 0; stdout: %s; stderr: %s", exit, stdout, stderr)
	}
	var ca struct {
		Certificates []struct {
			PEM string `json:"pem"`
		} `json:"certificates"`
	}
	testutil.DecodeOneJSON(t, stdout, &ca)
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
