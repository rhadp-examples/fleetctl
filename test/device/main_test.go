// Package device_test holds the tests that need both sides of a device's
// way into the fleet: the fleet service and the broker, started in the test's
// process, and the device programs as `cargo build --workspace` built them,
// started from target/debug. `cargo test` never needs Go; these tests are
// skipped where cargo is not on PATH.
//
// What the tests share is in four files: this one builds the programs,
// cloud_test.go starts the fleet service behind TLS with the broker under
// one CA and runs fleetctl as the operator, device_test.go gives a test
// a device: its directory, its seed, its stand-ins for bootc and systemctl,
// and its three programs with their logs, and broker_test.go puts a
// stand-in between a device and the broker that fails when a test says so.
//
// The tests run in parallel: each has a cloud and devices of its own, and
// the fleet service of a test is given its CA and its broker's address as
// options, not in the environment of the test's process.
package device_test

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/txsvc/fleetctl/internal/testutil"
)

// built is what the tests' one build left.
var built struct {
	once sync.Once
	// noCargo says that cargo is not on PATH, so that nothing was built.
	noCargo bool
	// err is why a build failed.
	err error
	// programs is the directory of the device programs, target/debug.
	programs string
	// fleetctl is the path of the fleetctl binary.
	fleetctl string
	// dir is the directory fleetctl was built into.
	dir string
}

func TestMain(m *testing.M) {
	// The fleet services log every request; a test reads what it needs from
	// its cloud's Asked.
	logrus.SetOutput(io.Discard)
	code := m.Run()
	if built.dir != "" {
		os.RemoveAll(built.dir)
	}
	os.Exit(code)
}

// build builds the device programs and fleetctl, once for the test process,
// and skips the test when cargo is not on PATH. The first test that asks
// pays for the build, before it starts anything it measures.
func build(t *testing.T) {
	t.Helper()
	built.once.Do(func() {
		cargo, err := exec.LookPath("cargo")
		if err != nil {
			built.noCargo = true
			return
		}
		root := testutil.RepoRoot(t)
		cmd := exec.Command(cargo, "build", "--workspace", "--quiet")
		cmd.Dir = root
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			os.Stderr.Write(out.Bytes())
			built.err = err
			return
		}
		target := os.Getenv("CARGO_TARGET_DIR")
		if target == "" {
			target = filepath.Join(root, "target")
		}
		built.programs = filepath.Join(target, "debug")

		if built.dir, built.err = os.MkdirTemp("", "device-test-"); built.err != nil {
			return
		}
		built.fleetctl, built.err = testutil.Build(built.dir, "fleetctl", testutil.FleetctlPackage, testutil.FleetctlLDFlags)
	})
	if built.noCargo {
		t.Skip("cargo is not on PATH: the device programs are not built")
	}
	if built.err != nil {
		t.Fatalf("building the device programs and fleetctl: %v", built.err)
	}
}

// program is the path of the device program name.
func program(name string) string {
	return filepath.Join(built.programs, name)
}
