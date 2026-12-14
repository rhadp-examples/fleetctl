package check_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/testutil"
)

// cleanTimeout bounds one `make clean` against stand-ins.
const cleanTimeout = 60 * time.Second

// cleanSettings are the variables of the Makefile that change what
// `make clean` deletes, which a test of it sets itself.
var cleanSettings = append([]string{"STATE_DIR", "REGISTRY", "NAMESPACE"}, makeSettings...)

// cleanImages are what the stand-in Podman lists: the first six are the
// images a local setup makes, the others are not.
var cleanImages = []string{
	"localhost/fleet-device-demo-a:latest",
	"localhost/fleet-ticker:latest",
	"ghcr.io/rhadp-examples/demo-a-os:1",
	"ghcr.io/rhadp-examples/ticker:1",
	"quay.io/centos-sig-automotive/automotive-image-builder:latest",
	"ghcr.io/rhadp-examples/fleet-ticker:t1",
	"ghcr.io/rhadp-examples/other:1",
	"ghcr.io/someone/ticker:1",
	"docker.io/library/registry:2",
	"<none>:<none>",
}

// cleanTree is a working tree with what a local setup leaves in it, the
// stand-ins of bin/devkit and bin/fleetd, which log their arguments to log
// and fail with the exit code in the file fail beside them when it exists,
// and a directory with a stand-in Podman, which answers `info` unless
// podmanDown, lists cleanImages and logs the rest. It returns the tree, the
// stand-in Podman's directory and the log.
func cleanTree(t *testing.T, podmanDown bool) (tree, tools, log string) {
	t.Helper()
	tree, tools = t.TempDir(), t.TempDir()
	log = filepath.Join(tools, "log")
	for _, dir := range []string{".vms/1", ".fleetd", "images", "device/build", "bin", "target/release", "keep"} {
		if err := os.MkdirAll(filepath.Join(tree, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{".vms/1/disk.qcow2", ".fleetd/admin-token", "images/demo-a-aarch64.qcow2",
		"device/build/device-type", "target/release/ticker", "release-1.json", "release-2.json", "keep/release-3.json", "notes.json"} {
		if err := os.WriteFile(filepath.Join(tree, file), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	standIn := func(path, body string) {
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"devkit", "fleetd"} {
		standIn(filepath.Join(tree, "bin", name), `echo "`+name+` $*" >> `+log+`
if [ -f "$0.fail" ]; then exit "$(cat "$0.fail")"; fi
`)
	}
	info := "exit 0"
	if podmanDown {
		info = "echo 'Cannot connect to Podman' >&2; exit 125"
	}
	standIn(filepath.Join(tools, "podman"), `case "$1" in
info) `+info+` ;;
images) printf '%s\n' `+quoteAll(cleanImages)+` ;;
*) echo "podman $*" >> `+log+` ;;
esac
`)
	return tree, tools, log
}

// quoteAll is words as single-quoted words of sh.
func quoteAll(words []string) string {
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = "'" + w + "'"
	}
	return strings.Join(quoted, " ")
}

// runClean runs `make clean` with the repository's Makefile in tree, with the
// stand-in Podman first on PATH.
func runClean(t *testing.T, tree, tools string) (stdout, stderr string, exit int) {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not on PATH")
	}
	makefile := filepath.Join(testutil.RepoRoot(t), "Makefile")
	env := testutil.MakeEnv(append(cleanSettings, "PATH"), "PATH="+tools+":/usr/bin:/bin")
	return testutil.Run(t, makeBin, env, nil, cleanTimeout, "--no-print-directory", "-C", tree, "-f", makefile, "clean")
}

// logged is the stand-ins' log, one call per line.
func logged(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestCleanStopsTheLocalSetupThenDeletesItsFilesAndItsImages(t *testing.T) {
	tree, tools, log := cleanTree(t, false)
	_, stderr, exit := runClean(t, tree, tools)
	if exit != 0 {
		t.Fatalf("make clean exit = %d, want 0; stderr: %s", exit, stderr)
	}

	calls := logged(t, log)
	want := []string{"devkit vm down", "fleetd local down --state-dir .fleetd", "podman rmi -f " + strings.Join(cleanImages[:6], " ")}
	if !slices.Equal(calls, want) {
		t.Errorf("make clean called\n%q\nwant\n%q", calls, want)
	}
	for _, gone := range []string{".vms", ".fleetd", "images", "device/build", "bin", "target", "release-1.json", "release-2.json"} {
		if _, err := os.Stat(filepath.Join(tree, gone)); !os.IsNotExist(err) {
			t.Errorf("%s is still there after make clean (%v)", gone, err)
		}
	}
	for _, kept := range []string{"keep/release-3.json", "notes.json"} {
		if _, err := os.Stat(filepath.Join(tree, kept)); err != nil {
			t.Errorf("make clean deleted %s, which no local run makes: %v", kept, err)
		}
	}
}

func TestCleanDeletesNothingWhenTheFleetServiceDoesNotStop(t *testing.T) {
	tree, tools, log := cleanTree(t, false)
	if err := os.WriteFile(filepath.Join(tree, "bin", "fleetd.fail"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, exit := runClean(t, tree, tools)
	if exit == 0 {
		t.Fatalf("make clean exit = 0 though fleetd local down failed; stderr: %s", stderr)
	}
	for _, kept := range []string{".fleetd/admin-token", "images/demo-a-aarch64.qcow2", "release-1.json"} {
		if _, err := os.Stat(filepath.Join(tree, kept)); err != nil {
			t.Errorf("make clean deleted %s though the fleet service did not stop: %v", kept, err)
		}
	}
	for _, call := range logged(t, log) {
		if strings.HasPrefix(call, "podman") {
			t.Errorf("make clean removed images though the fleet service did not stop: %s", call)
		}
	}
}

func TestCleanWithoutAPodmanThatAnswersDeletesTheFilesAndSaysSo(t *testing.T) {
	tree, tools, log := cleanTree(t, true)
	_, stderr, exit := runClean(t, tree, tools)
	if exit != 0 {
		t.Fatalf("make clean exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if !strings.Contains(stderr, "no Podman answers") {
		t.Errorf("stderr does not say that Podman's images were left: %s", stderr)
	}
	for _, call := range logged(t, log) {
		if strings.HasPrefix(call, "podman") {
			t.Errorf("make clean asked Podman to change something it could not reach: %s", call)
		}
	}
	if _, err := os.Stat(filepath.Join(tree, ".fleetd")); !os.IsNotExist(err) {
		t.Errorf(".fleetd is still there after make clean (%v)", err)
	}
}

func TestCleanWithoutLocalRunsStopsNothing(t *testing.T) {
	tree, tools, log := cleanTree(t, false)
	for _, dir := range []string{".vms", ".fleetd"} {
		if err := os.RemoveAll(filepath.Join(tree, dir)); err != nil {
			t.Fatal(err)
		}
	}
	_, stderr, exit := runClean(t, tree, tools)
	if exit != 0 {
		t.Fatalf("make clean exit = %d, want 0; stderr: %s", exit, stderr)
	}
	for _, call := range logged(t, log) {
		if strings.HasPrefix(call, "devkit") || strings.HasPrefix(call, "fleetd") {
			t.Errorf("make clean stopped something no local run started: %s", call)
		}
	}
}
