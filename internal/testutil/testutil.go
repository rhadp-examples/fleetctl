// Package testutil holds what the tests of several packages share: building
// the repository's binaries, running them and make, and reading what they
// print. Only tests import it.
package testutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// FleetctlLDFlags mirror the Makefile's FLEETCTL_LDFLAGS: FLEETCTL_* and
// ~/.fleetctl hold only in a binary linked with the token prefix fleetctl.
const FleetctlLDFlags = "-X github.com/txsvc/apikit/internal/cli.TokenPrefix=fleetctl" +
	" -X github.com/txsvc/apikit/internal/cli.Version=test" +
	" -X github.com/txsvc/apikit/internal/cli.Build=test"

// The repository's commands, for Build.
const (
	FleetdPackage   = "github.com/txsvc/fleetctl/cmd/fleetd"
	FleetctlPackage = "github.com/txsvc/fleetctl/cmd/fleetctl"
	DevkitPackage   = "github.com/txsvc/fleetctl/cmd/devkit"
)

// Build builds the command pkg into dir/name, linked with ldflags (none when
// empty), and returns the binary's path. Its output goes to stderr.
func Build(dir, name, pkg, ldflags string) (string, error) {
	bin := filepath.Join(dir, name)
	args := []string{"build"}
	if ldflags != "" {
		args = append(args, "-ldflags", ldflags)
	}
	args = append(args, "-o", bin, pkg)
	cmd := exec.Command(goTool(), args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("go %s: %w", strings.Join(args, " "), err)
	}
	return bin, nil
}

// goTool is the go command: the one in $GOROOT/bin when GOROOT is set, else
// the one on PATH.
func goTool() string {
	if root := os.Getenv("GOROOT"); root != "" {
		if p := filepath.Join(root, "bin", "go"); fileExists(p) {
			return p
		}
	}
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	return "go"
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Run runs bin with args in env, reading stdin (none when nil), and returns
// its stdout, stderr and exit code. A run that has not returned after timeout
// is killed and fails the test.
func Run(t testing.TB, bin string, env []string, stdin io.Reader, timeout time.Duration, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	cmd.Stdin = stdin
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut

	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("%s %v did not return within %s; stderr: %s", filepath.Base(bin), args, timeout, errOut.String())
	}
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run %s %v: %v", filepath.Base(bin), args, err)
		}
		return out.String(), errOut.String(), exitErr.ExitCode()
	}
	return out.String(), errOut.String(), 0
}

// RepoRoot is the directory that holds go.mod, found by walking up from the
// test's working directory.
func RepoRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("working directory: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the working directory")
		}
		dir = parent
	}
}

// MakeEnv is the test process's environment without the variables named in
// drop, with extra added. A test drops the settings of make and of the
// Makefile that would change what it checks, and sets the ones it means.
func MakeEnv(drop []string, extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(drop, name) {
			env = append(env, kv)
		}
	}
	return append(env, extra...)
}

// RunMake runs make with args in the repository's root, in env, and returns
// its stdout, stderr and exit code. It skips the test when make is not on
// PATH; a run that has not returned after timeout fails the test.
func RunMake(t testing.TB, env []string, timeout time.Duration, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not on PATH")
	}
	args = append([]string{"--no-print-directory", "-C", RepoRoot(t)}, args...)
	return Run(t, makeBin, env, nil, timeout, args...)
}

// FleetctlEnv is the test process's environment without the settings fleetctl
// reads (FLEETCTL_*, apikit's unprefixed ENDPOINT_URL, API_KEY and USER_ID),
// with HOME set to home, so that no configuration of the user's is read or
// written.
func FleetctlEnv(home string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(name, "FLEETCTL_"),
			name == "HOME", name == "ENDPOINT_URL", name == "API_KEY", name == "USER_ID":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "HOME="+home)
}

// DecodeOneJSON parses s as exactly one JSON value into v, and fails the test
// when s holds anything else.
func DecodeOneJSON(t testing.TB, s string, v any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(v); err != nil {
		t.Fatalf("output is not JSON: %v\noutput: %q", err, s)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		t.Fatalf("output holds more than one JSON value: %q", s)
	}
}

// FirstClaimedPort and LastClaimedPort bound the ports ClaimPort gives. They
// lie below the ports a system gives a listener on port 0 or a connection
// that leaves: from 32768 on Linux and from 49152 on macOS, unless the host
// was set up otherwise.
const (
	FirstClaimedPort = 20000
	LastClaimedPort  = 29999
)

// ClaimPort gives a test a port of 127.0.0.1, as host:port, that is its own
// until it ends, though nothing listens there: what a test needs for a
// server that starts later, or that stops and starts again where it was. A
// port found by listening on port 0 and closing the listener is the next
// one the system hands to somebody else.
//
// Nothing can hold a TCP port and have connections to it refused, so the
// port is kept in two other ways. The system does not hand it out, see
// FirstClaimedPort. And no other test gets it, in this process or in the
// one of another package: the claim is the UDP port of the same number,
// which the test holds until it ends and which the system frees should the
// process die.
func ClaimPort(t testing.TB) string {
	t.Helper()
	const ports = LastClaimedPort - FirstClaimedPort + 1
	first := rand.IntN(ports)
	for i := range ports {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(FirstClaimedPort+(first+i)%ports))
		claim, err := net.ListenPacket("udp", addr)
		if err != nil {
			continue
		}
		// A program that is no test may listen there.
		probe, err := net.Listen("tcp", addr)
		if err != nil {
			_ = claim.Close()
			continue
		}
		_ = probe.Close()
		t.Cleanup(func() { _ = claim.Close() })
		return addr
	}
	t.Fatalf("none of the ports %d to %d of 127.0.0.1 is free", FirstClaimedPort, LastClaimedPort)
	return ""
}

// portPatience is how long ListenWhenFree waits for an address in use.
const portPatience = 10 * time.Second

// ListenWhenFree calls listen, which binds an address, and calls it again
// while it fails because the address is in use, for at most 10 s: a claimed
// port that a program which is no test took for a moment. It returns what
// the last call returned.
func ListenWhenFree(listen func() error) error {
	deadline := time.Now().Add(portPatience)
	for {
		err := listen()
		if err == nil || !errors.Is(err, syscall.EADDRINUSE) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// InventoryReport is the inventory of the device did, as JSON, that names the
// desired change and lists apps, each an entry of InventoryApp.
func InventoryReport(did string, desiredChange int64, apps ...string) string {
	return fmt.Sprintf(`{"did":%q,"desired_change":%d,"update_mode":"automatic","apps":[%s],"changes":[],"features":[]}`,
		did, desiredChange, strings.Join(apps, ","))
}

// InventoryReportWithOS is InventoryReport with the OS update osUpdate, a
// value of InventoryOSUpdate.
func InventoryReportWithOS(did string, desiredChange int64, osUpdate string, apps ...string) string {
	return fmt.Sprintf(`{"did":%q,"desired_change":%d,"update_mode":"automatic","os_update":%s,"apps":[%s],"changes":[],"features":[]}`,
		did, desiredChange, osUpdate, strings.Join(apps, ","))
}

// InventoryReportWithMetrics is InventoryReport with the metrics entry
// {"qm": qm}, qm a value of InventoryQMMetrics.
func InventoryReportWithMetrics(did string, desiredChange int64, qm string, apps ...string) string {
	return fmt.Sprintf(`{"did":%q,"desired_change":%d,"update_mode":"automatic","apps":[%s],"changes":[],"features":[],"metrics":{"qm":%s}}`,
		did, desiredChange, strings.Join(apps, ","), qm)
}

// InventoryQMMetrics is the entry of the metrics collection in QM of a
// device's inventory, as JSON, in state, sampling every interval seconds,
// null for 0, and for reason, null for "".
func InventoryQMMetrics(state string, interval int, reason string) string {
	seconds, why := "null", "null"
	if interval != 0 {
		seconds = fmt.Sprint(interval)
	}
	if reason != "" {
		why = fmt.Sprintf("%q", reason)
	}
	return fmt.Sprintf(`{"state":%q,"interval_seconds":%s,"reason":%s}`, state, seconds, why)
}

// InventoryOSUpdate is the OS update of a device's inventory, as JSON, in
// state for reason; without a state the device has no OS update, and without
// a reason the update has none.
func InventoryOSUpdate(state, reason string) string {
	if state == "" {
		return "null"
	}
	why := "null"
	if reason != "" {
		why = fmt.Sprintf("%q", reason)
	}
	return fmt.Sprintf(`{"state":%q,"digest":"sha256:%s","reason":%s,"failed_checks":[]}`, state, strings.Repeat("b", 64), why)
}

// InventoryApp is an app of a device's inventory, as JSON, whose update is in
// state for reason; without a state the app has no update, and without a
// reason the update has none.
func InventoryApp(name, state, reason string) string {
	update := "null"
	if state != "" {
		why := "null"
		if reason != "" {
			why = fmt.Sprintf("%q", reason)
		}
		update = fmt.Sprintf(`{"state":%q,"reason":%s,"revision":"sha256:1","failed_revision":null}`, state, why)
	}
	return fmt.Sprintf(`{"name":%q,"class":"independent","revision":"sha256:1","image_digest":null,"image_revision":null,`+
		`"config_digest":null,"unit_state":"active","health":"none","update":%s}`, name, update)
}
