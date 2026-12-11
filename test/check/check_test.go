// Package check_test checks what `make check` and `make build` run for the
// Rust workspace beside the Go module.
package check_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/testutil"
)

// dryRunTimeout bounds one `make -n`.
const dryRunTimeout = 60 * time.Second

// cargoTimeout bounds one run of the Rust checks on a crate without
// dependencies.
const cargoTimeout = 5 * time.Minute

// makeSettings are the variables of make itself that the test process may
// have in its environment, being run by `make check`, and that would change
// what a nested make does.
var makeSettings = []string{"MAKEFLAGS", "MAKELEVEL", "MFLAGS", "MAKEOVERRIDES"}

// deviceSettings are the variables the device checks read, which a test of
// them sets itself.
var deviceSettings = []string{"DEVICE_TYPE", "FLEETD_E2E_DEVICE_TYPE"}

// The Rust checks of `make check`, in the order they run.
var rustChecks = []string{
	"cargo fmt --all --check",
	"cargo clippy --workspace --all-targets -- -D warnings",
	"cargo test --workspace",
}

func TestCheckRunsTheGoChecksThenTheRustChecks(t *testing.T) {
	out, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings), dryRunTimeout, "-n", "check")
	if exit != 0 {
		t.Fatalf("make -n check: exit %d: %s", exit, stderr)
	}
	want := append([]string{"gofmt -l .", "go vet ./...", "go test ./... -count=1"}, rustChecks...)
	last := -1
	for _, cmd := range want {
		at := strings.Index(out, cmd)
		if at < 0 {
			t.Errorf("make -n check does not name `%s`:\n%s", cmd, out)
			continue
		}
		if at < last {
			t.Errorf("`%s` runs before the command listed ahead of it:\n%s", cmd, out)
		}
		last = at
	}
}

// crate writes a Cargo workspace of one crate without dependencies into a
// new directory, with lib as the source of its library, and returns the
// directory.
func crate(t *testing.T, lib string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"Cargo.toml":               "[workspace]\nresolver = \"2\"\nmembers = [\"crates/*\"]\n",
		"crates/sample/Cargo.toml": "[package]\nname = \"sample\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"crates/sample/src/lib.rs": lib,
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

// rustTargets are the targets of the Makefile that `make -n check` runs the
// cargo commands from.
func rustTargets(t *testing.T) []string {
	t.Helper()
	return []string{"rust-fmt-check", "rust-clippy", "rust-test"}
}

func TestRustChecksFailOnADefectAndPassWithoutIt(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo is not on PATH")
	}
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not on PATH")
	}
	const clean = "pub fn double(n: u32) -> u32 {\n    n * 2\n}\n\n" +
		"#[cfg(test)]\nmod tests {\n    #[test]\n    fn doubles() {\n        assert_eq!(super::double(2), 4);\n    }\n}\n"
	cases := []struct {
		name string
		lib  string
		fail bool
	}{
		{"no defect", clean, false},
		{"a file cargo fmt would change", strings.Replace(clean, "    n * 2\n", "  n*2\n", 1), true},
		{"a clippy warning", strings.Replace(clean, "    n * 2\n", "    let twice = n * 2;\n    return twice;\n", 1), true},
		{"a failing test", strings.Replace(clean, "double(2), 4", "double(2), 5", 1), true},
	}
	makefile := filepath.Join(testutil.RepoRoot(t), "Makefile")
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := crate(t, c.lib)
			env := testutil.MakeEnv(append([]string{"CARGO_TARGET_DIR"}, makeSettings...),
				"CARGO_TARGET_DIR="+filepath.Join(dir, "target"))
			args := append([]string{"--no-print-directory", "-C", dir, "-f", makefile}, rustTargets(t)...)
			stdout, stderr, exit := testutil.Run(t, makeBin, env, nil, cargoTimeout, args...)
			if c.fail && exit == 0 {
				t.Errorf("the Rust checks passed on %s:\n%s\n%s", c.name, stdout, stderr)
			}
			if !c.fail && exit != 0 {
				t.Errorf("the Rust checks failed without a defect: exit %d:\n%s\n%s", exit, stdout, stderr)
			}
		})
	}
}

func TestBuildBuildsTheGoProgramsAndTheRustWorkspace(t *testing.T) {
	out, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings), dryRunTimeout, "-n", "build")
	if exit != 0 {
		t.Fatalf("make -n build: exit %d: %s", exit, stderr)
	}
	for _, cmd := range []string{"-o bin/fleetd ./cmd/fleetd", "-o bin/fleetctl ./cmd/fleetctl", "-o bin/devkit ./cmd/devkit", "cargo build --workspace --release"} {
		if !strings.Contains(out, cmd) {
			t.Errorf("make -n build does not name `%s`:\n%s", cmd, out)
		}
	}

	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo is not on PATH")
	}
	meta, stderr, exit := testutil.Run(t, cargo, os.Environ(), nil, cargoTimeout,
		"metadata", "--no-deps", "--format-version", "1", "--manifest-path", filepath.Join(testutil.RepoRoot(t), "Cargo.toml"))
	if exit != 0 {
		t.Fatalf("cargo metadata: exit %d: %s", exit, stderr)
	}
	var workspace struct {
		Packages []struct {
			Targets []struct {
				Name string   `json:"name"`
				Kind []string `json:"kind"`
			} `json:"targets"`
		} `json:"packages"`
	}
	if err := json.Unmarshal([]byte(meta), &workspace); err != nil {
		t.Fatalf("cargo metadata: %v", err)
	}
	var bins []string
	for _, p := range workspace.Packages {
		for _, target := range p.Targets {
			if slices.Contains(target.Kind, "bin") {
				bins = append(bins, target.Name)
			}
		}
	}
	for _, want := range devicePrograms {
		if !slices.Contains(bins, want) {
			t.Errorf("the workspace builds no program %s; it builds %v", want, bins)
		}
	}
}

// deviceChecks is the command of `make e2e-device` that builds a device image
// and boots devices from it. Its timeout is longer than the 90 minutes the
// check gives a first build of the image.
const deviceChecks = "go test ./test/e2e/ -count=1 -v -timeout 120m"

func TestDeviceChecksRunOnlyWhenAskedForWithADeviceType(t *testing.T) {
	env := testutil.MakeEnv(append(deviceSettings, makeSettings...))

	t.Run("make e2e-device builds, then runs the device checks for the device type", func(t *testing.T) {
		out, stderr, exit := testutil.RunMake(t, env, dryRunTimeout, "-n", "e2e-device", "DEVICE_TYPE=demo-a")
		if exit != 0 {
			t.Fatalf("make -n e2e-device: exit %d: %s", exit, stderr)
		}
		run := -1
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, deviceChecks) && strings.Contains(line, `FLEETD_E2E_DEVICE_TYPE="demo-a"`) {
				run = strings.Index(out, line)
			}
		}
		if run < 0 {
			t.Fatalf("make -n e2e-device does not run `FLEETD_E2E_DEVICE_TYPE=\"demo-a\" %s`:\n%s", deviceChecks, out)
		}
		for _, built := range []string{"-o bin/fleetd ./cmd/fleetd", "-o bin/fleetctl ./cmd/fleetctl", "-o bin/devkit ./cmd/devkit"} {
			if at := strings.Index(out, built); at < 0 || at > run {
				t.Errorf("make -n e2e-device does not build `%s` before the checks:\n%s", built, out)
			}
		}
	})

	t.Run("make e2e-device without a device type runs nothing", func(t *testing.T) {
		out, stderr, exit := testutil.RunMake(t, env, dryRunTimeout, "-n", "e2e-device")
		if exit == 0 {
			t.Fatalf("make -n e2e-device without DEVICE_TYPE: exit 0, want non-zero:\n%s", out)
		}
		if !strings.Contains(stderr, "DEVICE_TYPE") {
			t.Errorf("stderr does not name DEVICE_TYPE: %s", stderr)
		}
		if strings.Contains(out, "go test") || strings.Contains(out, "go build") {
			t.Errorf("make -n e2e-device without DEVICE_TYPE lists commands:\n%s", out)
		}
	})

	t.Run("make check does not run the device checks", func(t *testing.T) {
		out, stderr, exit := testutil.RunMake(t, env, dryRunTimeout, "-n", "check", "DEVICE_TYPE=demo-a")
		if exit != 0 {
			t.Fatalf("make -n check: exit %d: %s", exit, stderr)
		}
		for _, name := range []string{"FLEETD_E2E_DEVICE_TYPE", "e2e-device", "-timeout 120m", "devkit"} {
			if strings.Contains(out, name) {
				t.Errorf("make -n check names `%s`:\n%s", name, out)
			}
		}
	})
}

// devicePrograms are the programs of the Rust workspace that `make build`
// leaves under target/release.
var devicePrograms = []string{"ticker", "device-state", "host-agent", "qm-agent"}
