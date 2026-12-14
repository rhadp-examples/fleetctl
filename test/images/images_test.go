// Package images_test checks `make images`, which builds the fleet service's
// image from deploy/Containerfile and pushes it to a registry.
package images_test

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/testutil"
)

// makeTimeout bounds one run of make that builds no image.
const makeTimeout = 60 * time.Second

// imageBuildTimeout bounds one run of make that builds the image for real.
const imageBuildTimeout = 20 * time.Minute

// containerTimeout bounds one run of a container of the built image.
const containerTimeout = 2 * time.Minute

// makeSettings are the variables of the Makefile and of make itself that the
// test process may have in its environment and that would change what
// `make images` does: each test sets the ones it means.
var makeSettings = []string{
	"MAKEFLAGS", "MAKELEVEL", "MFLAGS", "MAKEOVERRIDES",
	"NAMESPACE", "REGISTRY", "TAG", "CONTAINER_TOOL", "PLATFORM",
	"VERSION", "COMMIT", "BUILD_TIME",
}

// shortCommit is the short id of the commit the repository is at, the tag
// `make images` uses unless TAG is set.
func shortCommit(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "-C", testutil.RepoRoot(t), "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		t.Skipf("no commit id from git: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// lines splits s into its non-empty lines.
func lines(s string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// shellCommands splits what `make -n` prints into its commands, joining a
// line that ends in a backslash with the next.
func shellCommands(s string) []string {
	var out []string
	cur := ""
	for _, l := range lines(s) {
		if strings.HasSuffix(l, `\`) {
			cur += strings.TrimSuffix(l, `\`) + " "
			continue
		}
		out = append(out, cur+l)
		cur = ""
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

// fakeContainerTool writes a script that stands in for podman: it appends
// its arguments, one call per line, to the log file it returns, prints to
// stdout and stderr as a real build would, and exits 0. passThrough, when
// not empty, is a real container tool the script hands every call but a push
// to.
func fakeContainerTool(t *testing.T, passThrough string) (tool, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	tool = filepath.Join(dir, "container-tool")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> '" + log + "'\n"
	if passThrough != "" {
		script += "if [ \"$1\" != push ]; then exec '" + passThrough + "' \"$@\"; fi\n"
	}
	script += "echo \"STEP 1/1: $1\"\n" +
		"echo \"progress of $1\" >&2\n"
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake container tool: %v", err)
	}
	return tool, log
}

// calls reads the calls a fake container tool logged, none when it never
// ran.
func calls(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read container tool log: %v", err)
	}
	return lines(string(b))
}

// commandNaming returns the first of cmds that starts with prefix and holds
// ref as a word, and false when none does.
func commandNaming(cmds []string, prefix, ref string) (string, bool) {
	for _, c := range cmds {
		if !strings.HasPrefix(c, prefix) {
			continue
		}
		for _, w := range strings.Fields(c) {
			if strings.Trim(w, `"'`) == ref {
				return c, true
			}
		}
	}
	return "", false
}

func TestImagesBuildsAndPushesTheImageNamedAfterRegistryNamespaceAndTag(t *testing.T) {
	commit := shortCommit(t)
	tests := []struct {
		name    string
		args    []string
		tool    string
		wantRef string
	}{
		{
			name:    "ghcr.io, rhadp-examples and the short commit id unless set",
			args:    nil,
			tool:    "podman",
			wantRef: "ghcr.io/rhadp-examples/fleetd:" + commit,
		},
		{
			name:    "the namespace given",
			args:    []string{"NAMESPACE=acme"},
			tool:    "podman",
			wantRef: "ghcr.io/acme/fleetd:" + commit,
		},
		{
			name:    "the registry and tag given",
			args:    []string{"NAMESPACE=acme", "REGISTRY=registry.example.com", "TAG=t1"},
			tool:    "podman",
			wantRef: "registry.example.com/acme/fleetd:t1",
		},
		{
			name:    "the container tool given",
			args:    []string{"NAMESPACE=acme", "CONTAINER_TOOL=docker"},
			tool:    "docker",
			wantRef: "ghcr.io/acme/fleetd:" + commit,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"-n", "images"}, tt.args...)
			stdout, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings), makeTimeout, args...)
			if exit != 0 {
				t.Fatalf("make %v exit = %d, want 0; stderr: %s", args, exit, stderr)
			}
			cmds := shellCommands(stdout)
			build, ok := commandNaming(cmds, tt.tool+" build", tt.wantRef)
			if !ok {
				t.Fatalf("make %v names no %q build of %s; commands:\n%s", args, tt.tool, tt.wantRef, stdout)
			}
			if !strings.Contains(build, "deploy/Containerfile") {
				t.Errorf("build command does not use deploy/Containerfile: %s", build)
			}
			if _, ok := commandNaming(cmds, tt.tool+" push", tt.wantRef); !ok {
				t.Errorf("make %v names no %q push of %s; commands:\n%s", args, tt.tool, tt.wantRef, stdout)
			}
			latest := tt.wantRef[:strings.LastIndex(tt.wantRef, ":")] + ":latest"
			if _, ok := commandNaming([]string{build}, tt.tool+" build", latest); !ok {
				t.Errorf("make %v builds no image tagged %s: %s", args, latest, build)
			}
			if _, ok := commandNaming(cmds, tt.tool+" push", latest); !ok {
				t.Errorf("make %v names no %q push of %s; commands:\n%s", args, tt.tool, latest, stdout)
			}
		})
	}
}

func TestImagesWithTheTagLatestPushesItOnce(t *testing.T) {
	args := []string{"-n", "images", "NAMESPACE=acme", "TAG=latest"}
	stdout, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings), makeTimeout, args...)
	if exit != 0 {
		t.Fatalf("make %v exit = %d, want 0; stderr: %s", args, exit, stderr)
	}
	var pushes []string
	for _, c := range shellCommands(stdout) {
		if strings.HasPrefix(c, "podman push") {
			pushes = append(pushes, c)
		}
	}
	if len(pushes) != 1 || !strings.Contains(pushes[0], "ghcr.io/acme/fleetd:latest") {
		t.Errorf("make %v pushes %q, want one push of ghcr.io/acme/fleetd:latest", args, pushes)
	}
}

func TestImagesBuildsThenPushesAndPrintsTheReferenceLast(t *testing.T) {
	tool, log := fakeContainerTool(t, "")
	stdout, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings), makeTimeout,
		"images", "NAMESPACE=acme", "REGISTRY=registry.example.com", "TAG=t1", "CONTAINER_TOOL="+tool)
	if exit != 0 {
		t.Fatalf("make images exit = %d, want 0; stdout: %s; stderr: %s", exit, stdout, stderr)
	}
	const ref = "registry.example.com/acme/fleetd:t1"
	out := lines(stdout)
	if len(out) == 0 || out[len(out)-1] != ref {
		t.Errorf("last line of stdout is not %s; stdout:\n%s", ref, stdout)
	}

	// The revision is pushed before latest, so that latest names only an
	// image the registry already holds under its revision.
	const latest = "registry.example.com/acme/fleetd:latest"
	got := calls(t, log)
	if len(got) != 3 {
		t.Fatalf("container tool ran %d times, want a build and two pushes: %q", len(got), got)
	}
	for _, tag := range []string{ref, latest} {
		if _, ok := commandNaming(got[:1], "build", tag); !ok {
			t.Errorf("first call is not a build tagged %s: %s", tag, got[0])
		}
	}
	if !strings.Contains(got[0], "deploy/Containerfile") {
		t.Errorf("build does not use deploy/Containerfile: %s", got[0])
	}
	if _, ok := commandNaming(got[1:2], "push", ref); !ok {
		t.Errorf("second call is not a push of %s: %s", ref, got[1])
	}
	if _, ok := commandNaming(got[2:], "push", latest); !ok {
		t.Errorf("third call is not a push of %s: %s", latest, got[2])
	}
}

func TestImagesWithAnEmptyNamespaceBuildsAndPushesNothing(t *testing.T) {
	t.Run("run", func(t *testing.T) {
		tool, log := fakeContainerTool(t, "")
		stdout, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings), makeTimeout, "images", "NAMESPACE=", "CONTAINER_TOOL="+tool)
		if exit == 0 {
			t.Fatalf("make images with an empty NAMESPACE exit = 0, want non-zero; stdout: %s", stdout)
		}
		if !strings.Contains(stderr, "NAMESPACE") {
			t.Errorf("stderr does not name NAMESPACE: %s", stderr)
		}
		if got := calls(t, log); len(got) != 0 {
			t.Errorf("container tool ran with an empty NAMESPACE: %q", got)
		}
	})
	t.Run("container tool false", func(t *testing.T) {
		stdout, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings), makeTimeout, "images", "NAMESPACE=", "CONTAINER_TOOL=false")
		if exit == 0 {
			t.Fatalf("make images with an empty NAMESPACE exit = 0, want non-zero; stdout: %s", stdout)
		}
		if !strings.Contains(stderr, "NAMESPACE") {
			t.Errorf("stderr does not name NAMESPACE: %s", stderr)
		}
		if strings.Contains(stdout+stderr, "false build") {
			t.Errorf("a build command ran with an empty NAMESPACE; stdout: %s; stderr: %s", stdout, stderr)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		stdout, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings), makeTimeout, "-n", "images", "NAMESPACE=")
		if exit == 0 {
			t.Fatalf("make -n images with an empty NAMESPACE exit = 0, want non-zero; stdout: %s", stdout)
		}
		if !strings.Contains(stderr, "NAMESPACE") {
			t.Errorf("stderr does not name NAMESPACE: %s", stderr)
		}
		if strings.Contains(stdout, " build") || strings.Contains(stdout, " push") {
			t.Errorf("make -n images with an empty NAMESPACE lists a build or a push:\n%s", stdout)
		}
	})
}

// e2eNamespaceEnv is set where the checks that build real images and use a
// cluster run.
const e2eNamespaceEnv = "FLEETD_E2E_NAMESPACE"

func TestImageRunsTheFleetServiceAsAnyUserID(t *testing.T) {
	if os.Getenv(e2eNamespaceEnv) == "" {
		t.Skipf("%s is not set: the image is built only where the cluster checks run", e2eNamespaceEnv)
	}
	toolName := os.Getenv("CONTAINER_TOOL")
	if toolName == "" {
		toolName = "podman"
	}
	realTool, err := exec.LookPath(toolName)
	if err != nil {
		t.Fatalf("container tool %s: %v", toolName, err)
	}

	// The image is built by `make images` with the real tool and tagged in
	// the local store only: the fake tool hands it everything but the push.
	tool, log := fakeContainerTool(t, realTool)
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatalf("random tag: %v", err)
	}
	tag := "test-" + hex.EncodeToString(suffix)
	ref := "localhost/fleetctl-test/fleetd:" + tag
	stdout, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings), imageBuildTimeout,
		"images", "NAMESPACE=fleetctl-test", "REGISTRY=localhost", "TAG="+tag,
		"CONTAINER_TOOL="+tool, "PLATFORM=linux/"+runtime.GOARCH)
	t.Cleanup(func() {
		_ = exec.Command(realTool, "rmi", "--force", ref).Run()
	})
	if exit != 0 {
		t.Fatalf("make images exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if out := lines(stdout); len(out) == 0 || out[len(out)-1] != ref {
		t.Errorf("last line of stdout is not %s; stdout:\n%s", ref, stdout)
	}
	if _, ok := commandNaming(calls(t, log), "push", ref); !ok {
		t.Errorf("make images pushed no %s: %q", ref, calls(t, log))
	}

	n, err := rand.Int(rand.Reader, big.NewInt(1<<20))
	if err != nil {
		t.Fatalf("random user id: %v", err)
	}
	user := fmt.Sprintf("%d:0", 100000+n.Int64())
	run := func(t *testing.T, args ...string) (string, string, int) {
		t.Helper()
		args = append([]string{"run", "--rm", "--user", user}, args...)
		return testutil.Run(t, realTool, os.Environ(), nil, containerTimeout, args...)
	}

	t.Run("fleetd serve --help", func(t *testing.T) {
		stdout, stderr, exit := run(t, ref, "serve", "--help")
		if exit != 0 {
			t.Errorf("fleetd serve --help as user %s exit = %d, want 0; stdout: %s; stderr: %s", user, exit, stdout, stderr)
		}
	})
	t.Run("fleetctl --help", func(t *testing.T) {
		stdout, stderr, exit := run(t, "--entrypoint", "fleetctl", ref, "--help")
		if exit != 0 {
			t.Errorf("fleetctl --help as user %s exit = %d, want 0; stdout: %s; stderr: %s", user, exit, stdout, stderr)
		}
	})
	t.Run("first start on a read-only root with only the volume writable", func(t *testing.T) {
		stdout, stderr, exit := run(t,
			"--read-only", "--tmpfs", "/var/lib/fleetd:rw,mode=0770",
			"--env", "ADMIN_EMAIL=admin@example.com",
			ref)
		if exit != 0 {
			t.Errorf("first start as user %s exit = %d, want 0; stdout: %s; stderr: %s", user, exit, stdout, stderr)
		}
		if !strings.Contains(stdout+stderr, "admin_token") {
			t.Errorf("first start names no admin token file; stdout: %s; stderr: %s", stdout, stderr)
		}
	})
}
