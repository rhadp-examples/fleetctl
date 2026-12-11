// Package testutil holds what the tests of several packages share: building
// the repository's binaries, running them, and reading what they print. Only
// tests import it.
package testutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
