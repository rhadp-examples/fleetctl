package devkit_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/testutil"
)

// devkitBin is the binary TestMain builds once for every test, and
// fleetctlDir the directory that holds the fleetctl it builds.
var devkitBin, fleetctlDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "devkit-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create build directory:", err)
		os.Exit(1)
	}
	devkitBin, err = testutil.Build(dir, "devkit", testutil.DevkitPackage, "")
	if err == nil {
		// fleetctl gets a directory of its own, which the tests that start
		// devices put on PATH without devkit beside it.
		fleetctlDir = filepath.Join(dir, "fleetctl")
		_, err = testutil.Build(fleetctlDir, "fleetctl", testutil.FleetctlPackage, testutil.FleetctlLDFlags)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// devkitTimeout bounds one run of devkit against stand-ins.
const devkitTimeout = 60 * time.Second

// manifestPath is the manifest every build is called with, relative to the
// directory devkit runs in.
const manifestPath = "device/manifests/device.aib.yml"

// imageArch is the name device images carry for the architecture of the
// machine the tests run on.
func imageArch() string {
	switch runtime.GOARCH {
	case "arm64":
		return "aarch64"
	case "amd64":
		return "x86_64"
	}
	return runtime.GOARCH
}

// imagePath is where `devkit image` writes the image of deviceType.
func imagePath(deviceType string) string {
	return "images/" + deviceType + "-" + imageArch() + ".qcow2"
}

// workDir makes the directory a test runs devkit in: it holds a manifest and
// nothing else.
func workDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, filepath.FromSlash(manifestPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("name: fleet-device\n"), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return dir
}

// podman says how a stand-in for podman answers.
type podman struct {
	// machine is the script that answers `podman machine inspect`; a
	// running rootful machine when empty.
	machine string
	// failBuild makes every `podman build` exit 1.
	failBuild bool
	// refusePush is the push, counted from 1, that the registry refuses:
	// it prints what a registry answers without a login and exits 125.
	// None when 0.
	refusePush int
	// noLogin makes `podman login --get-login` answer as Podman does
	// without a login, a warning about storage.conf before the error; with
	// one it prints the user stand-in.
	noLogin bool
}

// standInPodman writes a script named podman into a new directory, to be put
// first on PATH, and returns the directory and the log the script appends
// each call's arguments to. It says that it works through a machine, so
// that devkit asks for the machine on every operating system; it builds
// nothing, a `cp` creates the file it is asked to copy to, and the nth `push`
// writes the digest pushDigest(n) to the file --digestfile names.
func standInPodman(t *testing.T, p podman) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	log = filepath.Join(dir, "calls.log")
	if p.machine == "" {
		p.machine = "echo 'running true'"
	}
	build := ""
	if p.failBuild {
		build = "exit 1"
	}
	login := "echo stand-in"
	if p.noLogin {
		login = "echo 'time=\"2026-12-14T18:03:32Z\" level=warning msg=\"Failed to decode the keys\"' >&2; " +
			"echo \"Error: not logged into $last\" >&2; exit 125"
	}
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> '" + log + "'\n" +
		"for last; do :; done\n" +
		"case \"$1\" in\n" +
		"info)\n" +
		"  case \"$3\" in\n" +
		"  *ServiceIsRemote*) echo true ;;\n" +
		"  *GraphRoot*) echo /stand-in/storage ;;\n" +
		"  esac ;;\n" +
		"machine) " + p.machine + " ;;\n" +
		"login) " + login + " ;;\n" +
		"build) echo \"podman stdout: build\"; echo \"podman stderr: build\" >&2; " + build + " ;;\n" +
		"create) echo c0ffee ;;\n" +
		"cp) mkdir -p \"$(dirname \"$last\")\" && echo program > \"$last\" ;;\n" +
		"push)\n" +
		"  n=$(grep -c '^push ' '" + log + "')\n" +
		"  echo \"podman stderr: push $n\" >&2\n" +
		"  if [ \"$n\" = '" + fmt.Sprint(p.refusePush) + "' ]; then\n" +
		"    echo 'Error: unauthorized: access to the requested resource is not authorized' >&2; exit 125\n" +
		"  fi\n" +
		"  prev=\n" +
		"  for arg; do\n" +
		"    if [ \"$prev\" = --digestfile ]; then printf 'sha256:%064d' \"$n\" > \"$arg\"; fi\n" +
		"    prev=$arg\n" +
		"  done ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o755); err != nil {
		t.Fatalf("write podman stand-in: %v", err)
	}
	return dir, log
}

// standInBuilder writes a script that stands in for the image builder and
// returns its path and the log it appends each call's arguments to; beside
// the log, in <log>.env, it notes the container storage it was given. It
// prints to stdout and stderr as the builder does, and a `build` that is
// given a disk image as its last argument writes it. With fail, that `build`
// writes half an image and exits 3.
func standInBuilder(t *testing.T, fail bool) (builder, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	builder = filepath.Join(dir, "builder")
	image := "echo image > \"$last\""
	if fail {
		image = "echo half > \"$last\"; exit 3"
	}
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> '" + log + "'\n" +
		"printf '%s\\n' \"$AIB_LOCAL_CONTAINER_STORAGE\" >> '" + log + ".env'\n" +
		"for last; do :; done\n" +
		"echo \"builder stdout: $1\"\n" +
		"echo \"builder stderr: $1\" >&2\n" +
		"if [ \"$1\" = build ]; then case \"$last\" in *.qcow2) " + image + " ;; esac; fi\n"
	if err := os.WriteFile(builder, []byte(script), 0o755); err != nil {
		t.Fatalf("write builder stand-in: %v", err)
	}
	return builder, log
}

// logged reads the calls a stand-in logged, one per line, none when it never
// ran.
func logged(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", log, err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// devkitEnv is the test process's environment without what devkit reads,
// with path as PATH and extra added last.
func devkitEnv(path string, extra ...string) []string {
	env := testutil.MakeEnv([]string{"PATH", "container", "DEVKIT_BUILDER", "DEVKIT_AIR"}, "PATH="+path)
	return append(env, extra...)
}

// toolPath is a PATH with dir first and the system's tools after it, for
// the stand-ins, which are shell scripts.
func toolPath(dir string) string {
	return dir + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin"
}

// runDevkit runs devkit with args in the directory dir.
func runDevkit(t *testing.T, dir string, env []string, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	sh := append([]string{"-c", `cd "$0" && exec "$@"`, dir, devkitBin}, args...)
	return testutil.Run(t, "/bin/sh", env, nil, devkitTimeout, sh...)
}

// needsABuildThatCanRun skips a test whose build has to get past devkit's
// refusal of a container where it cannot: inside one. The variable that
// marks a container is not in devkitEnv; the files that mark one stay.
func needsABuildThatCanRun(t *testing.T) {
	t.Helper()
	for _, marker := range []string{"/run/.containerenv", "/.dockerenv"} {
		if _, err := os.Stat(marker); err == nil {
			t.Skipf("%s exists: devkit refuses to build inside a container", marker)
		}
	}
}

// lastLine is the last non-empty line of s.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return lines[len(lines)-1]
}

// imagesOf lists the files under dir/images whose names start with prefix.
func imagesOf(t *testing.T, dir, prefix string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "images"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read images/: %v", err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestImageCallsTheBuilderOnceAndPrintsTheImagePath(t *testing.T) {
	needsABuildThatCanRun(t)
	dir := workDir(t)
	podmanDir, _ := standInPodman(t, podman{})
	builder, builderLog := standInBuilder(t, false)

	stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+builder),
		"image", "--device-type", "demo-a")
	if exit != 0 {
		t.Fatalf("devkit image exit = %d, want 0; stderr: %s", exit, stderr)
	}

	want := []string{
		"build-builder --if-needed",
		"build --target qemu " + manifestPath + " localhost/fleet-device-demo-a:latest " + imagePath("demo-a"),
	}
	got := logged(t, builderLog)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("builder calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, storage := range logged(t, builderLog+".env") {
		if storage != "/stand-in/storage" {
			t.Errorf("the builder was given the container storage %q, want the one podman names", storage)
		}
	}

	if last := lastLine(stdout); last != imagePath("demo-a") {
		t.Errorf("last line of stdout = %q, want %q; stdout:\n%s", last, imagePath("demo-a"), stdout)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(imagePath("demo-a")))); err != nil {
		t.Errorf("the image was not written: %v", err)
	}
	for _, printed := range []string{"builder stdout: build", "builder stderr: build", "podman stdout: build"} {
		if !strings.Contains(stderr, printed) {
			t.Errorf("stderr does not hold %q:\n%s", printed, stderr)
		}
		if strings.Contains(stdout, printed) {
			t.Errorf("stdout holds %q, which belongs on stderr:\n%s", printed, stdout)
		}
	}
}

func TestMakeImageRunsDevkitImageWithTheDeviceType(t *testing.T) {
	drop := []string{"MAKEFLAGS", "MAKELEVEL", "MFLAGS", "MAKEOVERRIDES", "DEVICE_TYPE"}
	stdout, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(drop), devkitTimeout, "-n", "image", "DEVICE_TYPE=demo-a")
	if exit != 0 {
		t.Fatalf("make -n image exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if !strings.Contains(stdout, "-o bin/devkit ./cmd/devkit") {
		t.Errorf("make -n image does not build bin/devkit:\n%s", stdout)
	}
	found := false
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, "bin/devkit image") && strings.Contains(line, "--device-type") && strings.Contains(line, "demo-a") {
			found = true
		}
	}
	if !found {
		t.Errorf("make -n image names no `devkit image --device-type` with demo-a:\n%s", stdout)
	}
}

func TestImageBuilderCallsDifferOnlyInTheDeviceType(t *testing.T) {
	needsABuildThatCanRun(t)
	calls := func(deviceType string) string {
		dir := workDir(t)
		podmanDir, _ := standInPodman(t, podman{})
		builder, builderLog := standInBuilder(t, false)
		_, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+builder),
			"image", "--device-type", deviceType)
		if exit != 0 {
			t.Fatalf("devkit image --device-type %s exit = %d, want 0; stderr: %s", deviceType, exit, stderr)
		}
		return strings.Join(logged(t, builderLog), "\n")
	}
	a, b := calls("demo-a"), calls("demo-b")
	if !strings.Contains(a, "demo-a") || !strings.Contains(b, "demo-b") {
		t.Fatalf("the builder calls do not name their device type:\n%s\n\n%s", a, b)
	}
	if replaced := strings.ReplaceAll(b, "demo-b", "demo-a"); replaced != a {
		t.Errorf("the builder calls of two device types differ in more than the type:\n%s\n\n%s", a, b)
	}
}

func TestImageWritesTheDeviceTypeFileAndLabelsTheContainerImage(t *testing.T) {
	needsABuildThatCanRun(t)
	dir := workDir(t)
	podmanDir, podmanLog := standInPodman(t, podman{})
	builder, builderLog := standInBuilder(t, false)

	// The builder stand-in notes what the device-type file holds when the
	// build runs: the manifest takes the file from there.
	seen := filepath.Join(t.TempDir(), "device-type")
	wrapper := filepath.Join(t.TempDir(), "builder")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = build ]; then cp device/build/device-type '" + seen + "'; fi\n" +
		"exec '" + builder + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write builder wrapper: %v", err)
	}

	_, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+wrapper),
		"image", "--device-type", "demo-a")
	if exit != 0 {
		t.Fatalf("devkit image exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if len(logged(t, builderLog)) == 0 {
		t.Fatal("the builder was not called")
	}
	b, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("device/build/device-type did not exist when the builder ran: %v", err)
	}
	if string(b) != "demo-a\n" {
		t.Errorf("device/build/device-type = %q, want the one line %q", b, "demo-a\n")
	}

	labelled := false
	for _, call := range logged(t, podmanLog) {
		words := strings.Fields(call)
		if words[0] != "build" {
			continue
		}
		hasLabel, hasImage := false, false
		for i, w := range words {
			if w == "--label" && i+1 < len(words) && words[i+1] == "device.type=demo-a" {
				hasLabel = true
			}
			if w == "localhost/fleet-device-demo-a:latest" {
				hasImage = true
			}
		}
		if hasLabel && hasImage {
			labelled = true
		}
	}
	if !labelled {
		t.Errorf("no podman build labels localhost/fleet-device-demo-a:latest with device.type=demo-a; calls:\n%s",
			strings.Join(logged(t, podmanLog), "\n"))
	}
}

func TestImageRefusesWhereTheBuildCannotRun(t *testing.T) {
	tests := []struct {
		name string
		// podman is the stand-in on PATH; none when nil.
		podman *podman
		env    []string
		// outside marks a refusal devkit reaches only outside a container:
		// inside one it refuses the container first, whose marker is a file
		// of the system that no test can take away.
		outside  bool
		wantType string
		wantName string
	}{
		{
			name:     "podman is not on PATH",
			wantType: "missing-tool",
			wantName: "podman",
		},
		{
			name:     "the Podman machine is not rootful",
			outside:  true,
			podman:   &podman{machine: "echo 'running false'"},
			wantType: "no-rootful-podman",
		},
		{
			name:     "the Podman machine is stopped",
			outside:  true,
			podman:   &podman{machine: "echo 'stopped true'"},
			wantType: "no-rootful-podman",
		},
		{
			name:     "there is no Podman machine",
			outside:  true,
			podman:   &podman{machine: "echo 'Error: no machine' >&2; exit 125"},
			wantType: "no-rootful-podman",
		},
		{
			name:     "the command runs inside a container",
			podman:   &podman{},
			env:      []string{"container=podman"},
			wantType: "inside-container",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.outside {
				needsABuildThatCanRun(t)
			}
			dir := workDir(t)
			builder, builderLog := standInBuilder(t, false)
			path := t.TempDir()
			if tt.podman != nil {
				podmanDir, _ := standInPodman(t, *tt.podman)
				path = toolPath(podmanDir)
			}
			env := devkitEnv(path, append([]string{"DEVKIT_BUILDER=" + builder}, tt.env...)...)

			stdout, stderr, exit := runDevkit(t, dir, env, "image", "--device-type", "demo-a")
			if exit != 1 {
				t.Errorf("exit = %d, want 1; stderr: %s", exit, stderr)
			}
			if !strings.HasPrefix(lastLine(stderr), "devkit: "+tt.wantType+": ") {
				t.Errorf("stderr does not end with a line `devkit: %s: ...`:\n%s", tt.wantType, stderr)
			}
			if !strings.Contains(lastLine(stderr), tt.wantName) {
				t.Errorf("the refusal does not name %s: %s", tt.wantName, lastLine(stderr))
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if calls := logged(t, builderLog); len(calls) != 0 {
				t.Errorf("the builder was called: %q", calls)
			}
			if files := imagesOf(t, dir, ""); len(files) != 0 {
				t.Errorf("images/ holds %q, want nothing", files)
			}
		})
	}
}

func TestImageDeletesTheImageWhenTheBuildFails(t *testing.T) {
	needsABuildThatCanRun(t)
	tests := []struct {
		name        string
		podman      podman
		failBuilder bool
		// wantBefore is what the failing tool printed, which comes before
		// devkit's own line.
		wantBefore string
	}{
		{name: "the builder exits non-zero", failBuilder: true, wantBefore: "builder stderr: build"},
		{name: "the build of the programs fails", podman: podman{failBuild: true}, wantBefore: "podman stderr: build"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := workDir(t)
			// An earlier build left an image of this type and one of
			// another.
			earlier := filepath.Join(dir, filepath.FromSlash(imagePath("demo-a")))
			other := filepath.Join(dir, filepath.FromSlash(imagePath("demo-b")))
			if err := os.MkdirAll(filepath.Dir(earlier), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			for _, path := range []string{earlier, other} {
				if err := os.WriteFile(path, []byte("an earlier image\n"), 0o644); err != nil {
					t.Fatalf("write %s: %v", path, err)
				}
			}
			podmanDir, _ := standInPodman(t, tt.podman)
			builder, _ := standInBuilder(t, tt.failBuilder)

			stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+builder),
				"image", "--device-type", "demo-a")
			if exit != 1 {
				t.Errorf("exit = %d, want 1; stderr: %s", exit, stderr)
			}
			if !strings.HasPrefix(lastLine(stderr), "devkit: build-failed: ") {
				t.Errorf("stderr does not end with a line `devkit: build-failed: ...`:\n%s", stderr)
			}
			if !strings.Contains(stderr, tt.wantBefore) {
				t.Errorf("stderr does not hold the failing tool's own output %q:\n%s", tt.wantBefore, stderr)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if files := imagesOf(t, dir, "demo-a"); len(files) != 0 {
				t.Errorf("images/ still holds %q of the device type whose build failed", files)
			}
			if _, err := os.Stat(other); err != nil {
				t.Errorf("the image of another device type is gone: %v", err)
			}
		})
	}
}

// The builder's osbuild fails the first build after a file of the image
// changed with `Unknown pipeline`, and builds the image when it is asked
// again: devkit asks again, once, and only for that failure.
func TestImageBuildsOnceMoreWhenTheBuilderLostAPipeline(t *testing.T) {
	needsABuildThatCanRun(t)
	tests := []struct {
		name string
		// failures is how many `build` calls end with the lost pipeline
		// before one writes the image.
		failures   int
		wantExit   int
		wantBuilds int
	}{
		{name: "lost once", failures: 1, wantExit: 0, wantBuilds: 2},
		{name: "lost twice", failures: 2, wantExit: 1, wantBuilds: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := workDir(t)
			podmanDir, _ := standInPodman(t, podman{})
			standIn := t.TempDir()
			log := filepath.Join(standIn, "calls.log")
			builder := filepath.Join(standIn, "builder")
			script := "#!/bin/sh\n" +
				"printf '%s\\n' \"$1\" >> '" + log + "'\n" +
				"for last; do :; done\n" +
				"[ \"$1\" = build ] || exit 0\n" +
				"if [ \"$(grep -c '^build$' '" + log + "')\" -le " + strconv.Itoa(tt.failures) + " ]; then\n" +
				"  echo half > \"$last\"\n" +
				"  echo \"osbuild.host.RemoteError: ValueError: Unknown pipeline '587b'\" >&2\n" +
				"  exit 1\n" +
				"fi\n" +
				"echo image > \"$last\"\n"
			if err := os.WriteFile(builder, []byte(script), 0o755); err != nil {
				t.Fatalf("write builder stand-in: %v", err)
			}

			stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+builder),
				"image", "--device-type", "demo-a")
			if exit != tt.wantExit {
				t.Errorf("exit = %d, want %d; stderr: %s", exit, tt.wantExit, stderr)
			}
			builds := 0
			for _, call := range logged(t, log) {
				if call == "build" {
					builds++
				}
			}
			if builds != tt.wantBuilds {
				t.Errorf("the builder was asked to build %d times, want %d", builds, tt.wantBuilds)
			}
			if !strings.Contains(stderr, "Unknown pipeline") {
				t.Errorf("stderr does not hold the builder's own failure:\n%s", stderr)
			}
			if tt.wantExit == 0 {
				if got, want := lastLine(stdout), imagePath("demo-a"); got != want {
					t.Errorf("the last line of stdout = %q, want %q", got, want)
				}
				image, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(imagePath("demo-a"))))
				if err != nil || string(image) != "image\n" {
					t.Errorf("the image is %q (%v), want the one the second build wrote", image, err)
				}
				return
			}
			if !strings.HasPrefix(lastLine(stderr), "devkit: build-failed: ") {
				t.Errorf("stderr does not end with a line `devkit: build-failed: ...`:\n%s", stderr)
			}
			if files := imagesOf(t, dir, "demo-a"); len(files) != 0 {
				t.Errorf("images/ still holds %q of the device type whose build failed", files)
			}
		})
	}
}

func TestImageRefusesADeviceTypeThatIsNotAName(t *testing.T) {
	long := strings.Repeat("a", 63)
	tests := []struct {
		name string
		args []string
		ok   bool
	}{
		{name: "not given", args: []string{"image"}},
		{name: "empty", args: []string{"image", "--device-type", ""}},
		{name: "an uppercase letter", args: []string{"image", "--device-type", "Demo"}},
		{name: "a leading hyphen", args: []string{"image", "--device-type=-a"}},
		{name: "a space", args: []string{"image", "--device-type", "a b"}},
		{name: "a slash", args: []string{"image", "--device-type", "a/b"}},
		{name: "64 characters", args: []string{"image", "--device-type", long + "a"}},
		// A device type is part of the names of its container images, and
		// these are no part of an image name.
		{name: "a trailing dot", args: []string{"image", "--device-type", "a."}},
		{name: "a trailing underscore", args: []string{"image", "--device-type", "a_"}},
		{name: "a trailing hyphen", args: []string{"image", "--device-type", "a-"}},
		{name: "two dots in a row", args: []string{"image", "--device-type", "a..b"}},
		{name: "a dot before a hyphen", args: []string{"image", "--device-type", "a.-b"}},
		{name: "an underscore before a dot", args: []string{"image", "--device-type", "a_.b"}},
		{name: "three underscores in a row", args: []string{"image", "--device-type", "a___b"}},
		{name: "an image name in device-images", args: []string{"device-images", "--version", "1", "--namespace", "ns", "--device-type", "a..b"}},
		{name: "a name", args: []string{"image", "--device-type", "demo-a"}, ok: true},
		{name: "one character", args: []string{"image", "--device-type", "a"}, ok: true},
		{name: "a digit first, with a dot and an underscore", args: []string{"image", "--device-type", "0a.b_c-d"}, ok: true},
		{name: "63 characters", args: []string{"image", "--device-type", long}, ok: true},
		{name: "two underscores and two hyphens in a row", args: []string{"image", "--device-type", "a__b--c"}, ok: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.ok {
				needsABuildThatCanRun(t)
			}
			dir := workDir(t)
			podmanDir, podmanLog := standInPodman(t, podman{})
			builder, builderLog := standInBuilder(t, false)

			stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+builder), tt.args...)
			if tt.ok {
				if exit != 0 {
					t.Errorf("exit = %d, want 0; stderr: %s", exit, stderr)
				}
				if strings.Contains(stderr, "invalid-device-type") {
					t.Errorf("the device type was refused: %s", stderr)
				}
				return
			}
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stderr: %s", exit, stderr)
			}
			if !strings.HasPrefix(stderr, "devkit: invalid-device-type: ") || strings.Count(stderr, "\n") != 1 {
				t.Errorf("stderr is not the one line `devkit: invalid-device-type: ...`:\n%s", stderr)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if calls := append(logged(t, podmanLog), logged(t, builderLog)...); len(calls) != 0 {
				t.Errorf("a tool ran: %q", calls)
			}
			if _, err := os.Stat(filepath.Join(dir, "device", "build")); err == nil {
				t.Error("device/build was written")
			}
		})
	}
}

func TestImagesOfTwoDeviceTypesBuiltAtOnceEachHoldTheirOwnType(t *testing.T) {
	needsABuildThatCanRun(t)
	dir := workDir(t)
	podmanDir, _ := standInPodman(t, podman{})
	builder, _ := standInBuilder(t, false)

	// The builder stand-in takes its time before a build, as the real one
	// does, and notes for each image what the device-type file holds when its
	// build runs: the manifest takes the file from there.
	seen := t.TempDir()
	wrapper := filepath.Join(t.TempDir(), "builder")
	script := "#!/bin/sh\n" +
		"for last; do :; done\n" +
		"if [ \"$1\" = build-builder ]; then sleep 0.2; fi\n" +
		"if [ \"$1\" = build ]; then cp device/build/device-type '" + seen + "'/\"$(basename \"$last\")\"; fi\n" +
		"exec '" + builder + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write builder wrapper: %v", err)
	}
	env := devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+wrapper)

	types := []string{"demo-a", "demo-b"}
	var builds []func() devkitRun
	for _, deviceType := range types {
		builds = append(builds, startDevkit(t, dir, env, "image", "--device-type", deviceType))
	}
	for i, deviceType := range types {
		if build := builds[i](); build.exit != 0 {
			t.Fatalf("devkit image --device-type %s exit = %d, want 0; stderr: %s", deviceType, build.exit, build.stderr)
		}
		b, err := os.ReadFile(filepath.Join(seen, filepath.Base(imagePath(deviceType))))
		if err != nil {
			t.Fatalf("the build of %s saw no device/build/device-type: %v", deviceType, err)
		}
		if string(b) != deviceType+"\n" {
			t.Errorf("the build of %s ran with device/build/device-type = %q, want the one line %q", deviceType, b, deviceType+"\n")
		}
	}
}

func TestDevkitRefusesACommandItDoesNotHave(t *testing.T) {
	for _, tt := range []struct {
		name      string
		args      []string
		wantNamed string
	}{
		{name: "an unknown command", args: []string{"imge", "--device-type", "demo-a"}, wantNamed: `"imge"`},
		{name: "an unknown command of vm", args: []string{"vm", "start"}, wantNamed: `"vm start"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, exit := runDevkit(t, workDir(t), devkitEnv(toolPath(t.TempDir())), tt.args...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stderr: %s", exit, stderr)
			}
			first, _, _ := strings.Cut(stderr, "\n")
			if !strings.HasPrefix(first, "devkit: unknown-command: ") || !strings.Contains(first, tt.wantNamed) {
				t.Errorf("stderr does not start with a line `devkit: unknown-command: ...` that names %s:\n%s", tt.wantNamed, stderr)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
		})
	}
}

// hostMetricsFragment is the host's Performance Co-Pilot content, which a
// build with the host's metrics adds to the manifest, and builtManifest the
// manifest such a build writes and gives the builder, both relative to the
// directory devkit runs in.
const (
	hostMetricsFragment = "device/manifests/host-metrics.aib.yml"
	builtManifest       = "device/build/device.aib.yml"
)

// repositoryWorkDir makes a directory to run devkit in that holds the
// repository's manifest and the fragment of the host's metrics.
func repositoryWorkDir(t *testing.T) string {
	t.Helper()
	dir := workDir(t)
	for _, f := range []string{manifestPath, hostMetricsFragment} {
		b, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), filepath.FromSlash(f)))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(f)), b, 0o644); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
	return dir
}

// notingBuilder wraps the builder stand-in so that at each `build` it copies
// device/build/host-metrics and the manifest it was given into the directory
// seen, as host-metrics and manifest: what the build hands the builder.
func notingBuilder(t *testing.T, builder string) (wrapper, seen string) {
	t.Helper()
	seen = t.TempDir()
	wrapper = filepath.Join(t.TempDir(), "builder")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = build ]; then\n" +
		"  cp device/build/host-metrics '" + seen + "/host-metrics' 2>/dev/null\n" +
		"  cp \"$4\" '" + seen + "/manifest' 2>/dev/null\n" +
		"fi\n" +
		"exec '" + builder + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write builder wrapper: %v", err)
	}
	return wrapper, seen
}

// seenFile is what the noting builder copied as name, and fails the test
// when it copied nothing by that name.
func seenFile(t *testing.T, seen, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(seen, name))
	if err != nil {
		t.Fatalf("the builder saw no %s when it built: %v", name, err)
	}
	return string(b)
}

func TestImageWithHostMetricsOnBuildsFromAManifestWithTheHostsMetrics(t *testing.T) {
	needsABuildThatCanRun(t)
	dir := repositoryWorkDir(t)
	podmanDir, _ := standInPodman(t, podman{})
	builder, builderLog := standInBuilder(t, false)
	wrapper, seen := notingBuilder(t, builder)

	stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+wrapper),
		"image", "--device-type", "demo-a", "--host-metrics", "on")
	if exit != 0 {
		t.Fatalf("devkit image --host-metrics on exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if last := lastLine(stdout); last != imagePath("demo-a") {
		t.Errorf("last line of stdout = %q, want %q; stdout:\n%s", last, imagePath("demo-a"), stdout)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(imagePath("demo-a")))); err != nil {
		t.Errorf("the image was not written to %s: %v", imagePath("demo-a"), err)
	}

	// The builder takes no variable a manifest could read: the build gives
	// it the manifest it wrote, with the host's Performance Co-Pilot added.
	want := []string{
		"build-builder --if-needed",
		"build --target qemu " + builtManifest + " localhost/fleet-device-demo-a:latest " + imagePath("demo-a"),
	}
	if got := logged(t, builderLog); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("builder calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := seenFile(t, seen, "host-metrics"); got != "on\n" {
		t.Errorf("device/build/host-metrics = %q, want the one line %q", got, "on\n")
	}
	m := parseManifest(t, builtManifest, []byte(seenFile(t, seen, "manifest")))
	if !slices.Contains(m.Content.RPMs, "pcp") || !slices.Contains(m.Content.Systemd.EnabledServices, "pmlogger.service") {
		t.Errorf("the manifest the builder was given installs no pcp on the host and enables no pmlogger.service: %q, %q",
			m.Content.RPMs, m.Content.Systemd.EnabledServices)
	}
}

func TestImageWithoutHostMetricsOrWithOffBuildsFromTheRepositorysManifest(t *testing.T) {
	needsABuildThatCanRun(t)
	calls := func(extra ...string) string {
		dir := workDir(t)
		podmanDir, _ := standInPodman(t, podman{})
		builder, builderLog := standInBuilder(t, false)
		wrapper, seen := notingBuilder(t, builder)
		args := append([]string{"image", "--device-type", "demo-a"}, extra...)
		stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+wrapper), args...)
		if exit != 0 {
			t.Fatalf("devkit %v exit = %d, want 0; stderr: %s", args, exit, stderr)
		}
		if last := lastLine(stdout); last != imagePath("demo-a") {
			t.Errorf("devkit %v: last line of stdout = %q, want %q", args, last, imagePath("demo-a"))
		}
		if got := seenFile(t, seen, "host-metrics"); got != "off\n" {
			t.Errorf("devkit %v: device/build/host-metrics = %q, want the one line %q", args, got, "off\n")
		}
		return strings.Join(logged(t, builderLog), "\n")
	}
	without, off := calls(), calls("--host-metrics", "off")
	if without != off {
		t.Errorf("the builder calls without the option and with off differ:\n%s\n\n%s", without, off)
	}
	want := "build-builder --if-needed\n" +
		"build --target qemu " + manifestPath + " localhost/fleet-device-demo-a:latest " + imagePath("demo-a")
	if off != want {
		t.Errorf("builder calls with off:\n%s\nwant the repository's manifest:\n%s", off, want)
	}
}

// filesUnder is what every file under the directories subdirs of dir
// holds, with its modification time, by its path.
func filesUnder(t *testing.T, dir string, subdirs ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, sub := range subdirs {
		root := filepath.Join(dir, filepath.FromSlash(sub))
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			out[path] = string(b) + "@" + info.ModTime().String()
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	return out
}

// earlierBuild leaves in dir what an earlier build of demo-a left: its
// image and the files of device/build.
func earlierBuild(t *testing.T, dir string) {
	t.Helper()
	for path, text := range map[string]string{
		imagePath("demo-a"):         "an earlier image\n",
		"device/build/device-type":  "demo-a\n",
		"device/build/host-metrics": "off\n",
	} {
		full := filepath.Join(dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
}

func TestImageAndDeviceImagesRefuseAHostMetricsThatIsNotOnOrOff(t *testing.T) {
	commands := map[string][]string{
		"image":         {"image", "--device-type", "demo-a"},
		"device-images": {"device-images", "--device-type", "demo-a", "--version", "1", "--namespace", "ns"},
	}
	for name, command := range commands {
		for _, value := range []string{"", "yes", "ON", "true", "1", "on "} {
			t.Run(fmt.Sprintf("%s %q", name, value), func(t *testing.T) {
				dir := workDir(t)
				earlierBuild(t, dir)
				before := filesUnder(t, dir, "images", "device/build")
				podmanDir, podmanLog := standInPodman(t, podman{})
				builder, builderLog := standInBuilder(t, false)

				args := append(append([]string{}, command...), "--host-metrics", value)
				stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+builder), args...)
				if exit != 2 {
					t.Errorf("exit = %d, want 2; stderr: %s", exit, stderr)
				}
				if !strings.HasPrefix(stderr, "devkit: invalid-host-metrics: ") || strings.Count(stderr, "\n") != 1 {
					t.Errorf("stderr is not the one line `devkit: invalid-host-metrics: ...`:\n%s", stderr)
				}
				for _, named := range []string{"HOST_METRICS", "on or off"} {
					if !strings.Contains(stderr, named) {
						t.Errorf("the refusal does not name %q: %s", named, stderr)
					}
				}
				if stdout != "" {
					t.Errorf("stdout = %q, want nothing", stdout)
				}
				if calls := append(logged(t, podmanLog), logged(t, builderLog)...); len(calls) != 0 {
					t.Errorf("a tool ran: %q", calls)
				}
				if after := filesUnder(t, dir, "images", "device/build"); !reflect.DeepEqual(after, before) {
					t.Errorf("the files under images/ and device/build changed:\n%v\nwant\n%v", after, before)
				}
			})
		}
	}
}

// runMakeIn runs make with the repository's Makefile and args in dir, in env.
// It skips the test when make is not on PATH.
func runMakeIn(t *testing.T, dir string, env []string, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not on PATH")
	}
	args = append([]string{"--no-print-directory", "-C", dir, "-f", filepath.Join(testutil.RepoRoot(t), "Makefile")}, args...)
	return testutil.Run(t, makeBin, env, nil, devkitTimeout, args...)
}

// standInGo writes, into dir, a script named go that stands in for the go
// command of the Makefile's targets: whatever it is asked to build, it puts
// the devkit the tests built at bin/devkit.
func standInGo(t *testing.T, dir string) {
	t.Helper()
	script := "#!/bin/sh\nmkdir -p bin && cp '" + devkitBin + "' bin/devkit\n"
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0o755); err != nil {
		t.Fatalf("write go stand-in: %v", err)
	}
}

func TestMakeImageRefusesAHostMetricsThatIsNotOnOrOff(t *testing.T) {
	for _, value := range []string{"yes", ""} {
		t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
			dir := workDir(t)
			earlierBuild(t, dir)
			before := filesUnder(t, dir, "images", "device/build")
			podmanDir, podmanLog := standInPodman(t, podman{})
			standInGo(t, podmanDir)
			builder, builderLog := standInBuilder(t, false)
			env := testutil.MakeEnv(makeSettings,
				"PATH="+toolPath(podmanDir), "DEVKIT_BUILDER="+builder)

			stdout, stderr, exit := runMakeIn(t, dir, env, "image", "DEVICE_TYPE=demo-a", "HOST_METRICS="+value)
			if exit == 0 {
				t.Errorf("make image HOST_METRICS=%q exit = 0, want non-zero; stdout: %s", value, stdout)
			}
			first, _, _ := strings.Cut(stderr, "\n")
			if !strings.HasPrefix(first, "devkit: invalid-host-metrics: ") || !strings.Contains(first, "HOST_METRICS") {
				t.Errorf("stderr does not start with devkit's line `devkit: invalid-host-metrics: ...` naming HOST_METRICS:\n%s", stderr)
			}
			if calls := append(logged(t, podmanLog), logged(t, builderLog)...); len(calls) != 0 {
				t.Errorf("a tool ran: %q", calls)
			}
			if after := filesUnder(t, dir, "images", "device/build"); !reflect.DeepEqual(after, before) {
				t.Errorf("the files under images/ and device/build changed:\n%v\nwant\n%v", after, before)
			}
		})
	}
}

func TestMakeImageAndE2EDevicePassHostMetricsOnlyWhenGiven(t *testing.T) {
	tests := []struct {
		name    string
		target  string
		args    []string
		command string
		// flag is how the command line names the option, and want its value;
		// none when want is empty.
		flag, want string
	}{
		{name: "image with on", target: "image", args: []string{"HOST_METRICS=on"}, command: "bin/devkit image", flag: "--host-metrics", want: "on"},
		{name: "image with off", target: "image", args: []string{"HOST_METRICS=off"}, command: "bin/devkit image", flag: "--host-metrics", want: "off"},
		{name: "image without the variable", target: "image", command: "bin/devkit image", flag: "--host-metrics"},
		{name: "e2e-device with on", target: "e2e-device", args: []string{"HOST_METRICS=on"}, command: "go test ./test/e2e/", flag: "FLEETD_E2E_HOST_METRICS", want: "on"},
		{name: "e2e-device without the variable", target: "e2e-device", command: "go test ./test/e2e/", flag: "FLEETD_E2E_HOST_METRICS"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := testutil.MakeEnv(makeSettings, "PATH="+os.Getenv("PATH"))
			args := append([]string{"-n", tt.target, "DEVICE_TYPE=demo-a"}, tt.args...)
			stdout, stderr, exit := testutil.RunMake(t, env, devkitTimeout, args...)
			if exit != 0 {
				t.Fatalf("make %v exit = %d, want 0; stderr: %s", args, exit, stderr)
			}
			var call string
			for _, line := range strings.Split(stdout, "\n") {
				if strings.Contains(line, tt.command) {
					call = line
				}
			}
			if call == "" {
				t.Fatalf("make %v names no `%s`:\n%s", args, tt.command, stdout)
			}
			if tt.want == "" {
				if strings.Contains(call, tt.flag) {
					t.Errorf("without HOST_METRICS the command names %s: %s", tt.flag, call)
				}
				return
			}
			var got string
			if strings.HasPrefix(tt.flag, "--") {
				got, _ = flagValue(call, tt.flag)
			} else {
				for _, word := range strings.Fields(call) {
					if value, ok := strings.CutPrefix(word, tt.flag+"="); ok {
						got = strings.Trim(value, `"'`)
					}
				}
			}
			if got != tt.want {
				t.Errorf("%s is %q, want %q, in: %s", tt.flag, got, tt.want, call)
			}
		})
	}
}
