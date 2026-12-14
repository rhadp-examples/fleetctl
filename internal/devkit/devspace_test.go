package devkit_test

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/txsvc/fleetctl/internal/testutil"
)

// clusterManifest is the copy of the manifest `devkit devspace-image` hands
// caib, relative to the directory devkit runs in.
const clusterManifest = "device/build/device.cluster.aib.yml"

// standInCaib writes a script that stands in for caib and returns its path
// and the log it appends each call's arguments to. It prints as caib does
// and exits with code.
func standInCaib(t *testing.T, code int) (caib, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	caib = filepath.Join(dir, "caib")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> '" + log + "'\n" +
		"echo \"caib stdout: $1 $2\"\n" +
		"echo \"caib stderr: $1 $2\" >&2\n" +
		"exit " + string(rune('0'+code)) + "\n"
	if err := os.WriteFile(caib, []byte(script), 0o755); err != nil {
		t.Fatalf("write caib stand-in: %v", err)
	}
	return caib, log
}

// devSpaceEnv is the environment of a DevSpace build against the stand-ins:
// inside a container, with home as HOME and the settings of the registry's
// login only as extra gives them.
func devSpaceEnv(t *testing.T, podmanDir, caib string, extra ...string) []string {
	t.Helper()
	env := testutil.MakeEnv([]string{"PATH", "container", "DEVKIT_BUILDER", "DEVKIT_AIR", "DEVKIT_CAIB",
		"HOME", "XDG_RUNTIME_DIR", "REGISTRY_AUTH_FILE"},
		"PATH="+toolPath(podmanDir), "container=podman", "DEVKIT_CAIB="+caib, "HOME="+t.TempDir())
	return append(env, extra...)
}

// yamlOf parses the YAML file at path.
func yamlOf(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return doc
}

func TestDevSpaceImageBuildsOnTheClusterFromInsideAContainerAndPrintsTheImages(t *testing.T) {
	dir := repositoryWorkDir(t)
	podmanDir, podmanLog := standInPodman(t, podman{})
	caib, caibLog := standInCaib(t, 0)
	env := devSpaceEnv(t, podmanDir, caib, "REGISTRY_AUTH_FILE=/run/user/auth.json")

	stdout, stderr, exit := runDevkit(t, dir, env,
		"devspace-image", "--device-type", "demo-a", "--namespace", "ns", "--tag", "t1")
	if exit != 0 {
		t.Fatalf("devkit devspace-image exit = %d, want 0; stderr: %s", exit, stderr)
	}

	const osImage, disk = "ghcr.io/ns/fleet-device-demo-a:t1", "ghcr.io/ns/fleet-device-demo-a-disk:t1"
	calls := logged(t, podmanLog)
	timeline := strings.Join(calls, "\n")

	// The login to the registry is asked for before anything is built.
	login := lastIndex(calls, func(c string) bool { return c == "login --get-login --authfile /run/user/auth.json ghcr.io" })
	firstBuild := lastIndex(calls[:max(login, 0)], func(c string) bool { return strings.HasPrefix(c, "build ") })
	if login < 0 || firstBuild >= 0 {
		t.Errorf("podman is not asked for its login to ghcr.io before the first build:\n%s", timeline)
	}

	// QM's images are pushed under the build's tag and the manifest's, the
	// OS image last, once the build service built it and it was labelled.
	wantPushes := []string{
		"ghcr.io/ns/fleet-ticker:t1", "ghcr.io/ns/fleet-ticker:latest",
		"ghcr.io/ns/fleet-qm-agent:t1", "ghcr.io/ns/fleet-qm-agent:latest",
		osImage,
	}
	if got := pushes(t, calls); !reflect.DeepEqual(got, wantPushes) {
		t.Errorf("pushed\n%q\nwant\n%q\ncalls:\n%s", got, wantPushes, timeline)
	}
	for _, app := range []string{"ticker", "qm-agent"} {
		for _, tag := range []string{"t1", "latest"} {
			if lastIndex(calls, func(c string) bool {
				return hasWords(c, "tag", "localhost/fleet-"+app+":latest", "ghcr.io/ns/fleet-"+app+":"+tag)
			}) < 0 {
				t.Errorf("localhost/fleet-%s:latest is not tagged ghcr.io/ns/fleet-%s:%s:\n%s", app, app, tag, timeline)
			}
		}
	}
	pull := lastIndex(calls, func(c string) bool { return c == "pull --authfile /run/user/auth.json "+osImage })
	label := lastIndex(calls, func(c string) bool {
		return strings.HasPrefix(c, "build ") && hasWords(c, "--label", "device.type=demo-a") && hasWords(c, "--tag", osImage)
	})
	lastProgram := lastIndex(calls, func(c string) bool { return strings.HasPrefix(c, "build ") && hasWords(c, "--target", "qm-agent") })
	switch {
	case lastProgram < 0 || pull < 0 || label < 0:
		t.Errorf("the calls hold no build of the programs, pull of the OS image or build of its label:\n%s", timeline)
	case !(lastProgram < pull && pull < label):
		t.Errorf("the programs, the OS image's pull and its label are built out of order:\n%s", timeline)
	}

	caibCalls := logged(t, caibLog)
	if len(caibCalls) != 1 {
		t.Fatalf("caib ran %d times, want once: %q", len(caibCalls), caibCalls)
	}
	name := regexp.MustCompile(`--name (\S+)`).FindStringSubmatch(caibCalls[0])
	if name == nil || !regexp.MustCompile(`^fleet-demo-a-t1-\d{14}$`).MatchString(name[1]) {
		t.Errorf("caib's build is not named fleet-demo-a-t1-<UTC time>: %s", caibCalls[0])
	}
	wantCaib := "image build " + clusterManifest + " --name " + name[1] +
		" --target qemu --arch " + runtime.GOARCH + " --distro autosd --push " + osImage +
		" --disk --format qcow2 --push-disk " + disk + " --follow --registry-auth-file /run/user/auth.json"
	if caibCalls[0] != wantCaib {
		t.Errorf("caib was called with\n%s\nwant\n%s", caibCalls[0], wantCaib)
	}

	// The copy takes QM's images from the registry under their names in
	// Podman's storage, and holds the rest of the manifest as it is.
	original, copied := yamlOf(t, filepath.Join(dir, manifestPath)), yamlOf(t, filepath.Join(dir, clusterManifest))
	images := copied["qm"].(map[string]any)["content"].(map[string]any)["container_images"].([]any)
	wantImages := []any{
		map[string]any{"source": "ghcr.io/ns/fleet-ticker", "tag": "latest", "name": "localhost/fleet-ticker"},
		map[string]any{"source": "ghcr.io/ns/fleet-qm-agent", "tag": "latest", "name": "localhost/fleet-qm-agent"},
	}
	if !reflect.DeepEqual(images, wantImages) {
		t.Errorf("the copy's QM images are\n%v\nwant\n%v", images, wantImages)
	}
	original["qm"].(map[string]any)["content"].(map[string]any)["container_images"] = wantImages
	if !reflect.DeepEqual(copied, original) {
		t.Errorf("the copy differs from the manifest in more than QM's images:\n%v\nwant\n%v", copied, original)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "device", "build", "device-type")); err != nil || string(b) != "demo-a\n" {
		t.Errorf("device/build/device-type = %q (%v), want %q", b, err, "demo-a\n")
	}

	var got map[string]any
	testutil.DecodeOneJSON(t, stdout, &got)
	want := map[string]any{
		"device_type": "demo-a",
		"os_image":    map[string]any{"repository": "ghcr.io/ns/fleet-device-demo-a", "digest": pushDigest(5)},
		"disk":        disk,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stdout is the object\n%v\nwant\n%v", got, want)
	}
	for _, printed := range []string{"caib stdout: image build", "caib stderr: image build", "podman stdout: build"} {
		if !strings.Contains(stderr, printed) {
			t.Errorf("stderr does not hold %q:\n%s", printed, stderr)
		}
	}
}

func TestDevSpaceImageGivesPodmanAndCaibOneLoginFile(t *testing.T) {
	tests := []struct {
		name string
		// home and runtimeDir say whether the auth file under HOME and the
		// one under XDG_RUNTIME_DIR exist; want is the one Podman's login
		// check, pushes and pull and caib are given.
		home, runtimeDir bool
		want             string
	}{
		{name: "no login file", want: ""},
		{name: "the file under HOME", home: true, want: "home"},
		{name: "the runtime directory's file before HOME's", home: true, runtimeDir: true, want: "runtime"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := repositoryWorkDir(t)
			podmanDir, podmanLog := standInPodman(t, podman{})
			caib, caibLog := standInCaib(t, 0)
			home, runtimeDir := t.TempDir(), t.TempDir()
			files := map[string]string{
				"home":    filepath.Join(home, ".config", "containers", "auth.json"),
				"runtime": filepath.Join(runtimeDir, "containers", "auth.json"),
			}
			for which, exists := range map[string]bool{"home": tt.home, "runtime": tt.runtimeDir} {
				if !exists {
					continue
				}
				if err := os.MkdirAll(filepath.Dir(files[which]), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(files[which], []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			env := devSpaceEnv(t, podmanDir, caib, "HOME="+home, "XDG_RUNTIME_DIR="+runtimeDir)
			if _, stderr, exit := runDevkit(t, dir, env,
				"devspace-image", "--device-type", "demo-a", "--namespace", "ns", "--tag", "t1"); exit != 0 {
				t.Fatalf("devkit devspace-image exit = %d, want 0; stderr: %s", exit, stderr)
			}
			calls := logged(t, caibLog)
			got, given := flagValue(calls[0], "--registry-auth-file")
			switch {
			case tt.want == "" && given:
				t.Errorf("caib is given --registry-auth-file %s, though no login file exists", got)
			case tt.want != "" && got != files[tt.want]:
				t.Errorf("caib is given --registry-auth-file %q, want %q", got, files[tt.want])
			}
			for _, call := range logged(t, podmanLog) {
				verb := strings.Fields(call)[0]
				if verb != "login" && verb != "push" && verb != "pull" {
					continue
				}
				got, given := flagValue(call, "--authfile")
				switch {
				case tt.want == "" && given:
					t.Errorf("podman %s is given --authfile %s, though no login file exists", verb, got)
				case tt.want != "" && got != files[tt.want]:
					t.Errorf("podman %s is given --authfile %q, want %q: %s", verb, got, files[tt.want], call)
				}
			}
		})
	}
}

func TestDevSpaceImageRefusesBeforeAnythingRuns(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		caib     string
		wantExit int
		wantType string
	}{
		{name: "no namespace", args: []string{"--device-type", "demo-a", "--tag", "t1"}, wantExit: 2, wantType: "missing-variable"},
		{name: "no tag", args: []string{"--device-type", "demo-a", "--namespace", "ns"}, wantExit: 2, wantType: "missing-variable"},
		{name: "a tag a registry does not take", args: []string{"--device-type", "demo-a", "--namespace", "ns", "--tag", ".t1"}, wantExit: 2, wantType: "invalid-tag"},
		{name: "a device type that is not a name", args: []string{"--device-type", "Demo A", "--namespace", "ns", "--tag", "t1"}, wantExit: 2, wantType: "invalid-device-type"},
		{name: "no caib", args: []string{"--device-type", "demo-a", "--namespace", "ns", "--tag", "t1"}, caib: "no-such-caib", wantExit: 1, wantType: "missing-tool"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := repositoryWorkDir(t)
			podmanDir, podmanLog := standInPodman(t, podman{})
			caib, caibLog := standInCaib(t, 0)
			if tt.caib != "" {
				caib = tt.caib
			}
			_, stderr, exit := runDevkit(t, dir, devSpaceEnv(t, podmanDir, caib), append([]string{"devspace-image"}, tt.args...)...)
			if exit != tt.wantExit {
				t.Errorf("exit = %d, want %d; stderr: %s", exit, tt.wantExit, stderr)
			}
			if !strings.Contains(stderr, "devkit: "+tt.wantType+":") {
				t.Errorf("stderr does not name %s: %s", tt.wantType, stderr)
			}
			for _, call := range logged(t, podmanLog) {
				if !strings.HasPrefix(call, "info") {
					t.Errorf("podman ran %q before the refusal", call)
				}
			}
			if calls := logged(t, caibLog); len(calls) != 0 {
				t.Errorf("caib ran before the refusal: %q", calls)
			}
		})
	}
}

func TestDevSpaceImageRefusesAPodmanThatCannotBuild(t *testing.T) {
	dir := repositoryWorkDir(t)
	podmanDir := t.TempDir()
	script := "#!/bin/sh\necho 'Error: cannot set up namespace' >&2\nexit 125\n"
	if err := os.WriteFile(filepath.Join(podmanDir, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	caib, caibLog := standInCaib(t, 0)
	_, stderr, exit := runDevkit(t, dir, devSpaceEnv(t, podmanDir, caib),
		"devspace-image", "--device-type", "demo-a", "--namespace", "ns", "--tag", "t1")
	if exit != 1 || !strings.Contains(stderr, "devkit: no-podman:") || !strings.Contains(stderr, "cannot set up namespace") {
		t.Errorf("exit = %d, want 1 with no-podman and what Podman printed; stderr: %s", exit, stderr)
	}
	if calls := logged(t, caibLog); len(calls) != 0 {
		t.Errorf("caib ran: %q", calls)
	}
}

func TestDevSpaceImageRefusesWithoutALoginToTheRegistry(t *testing.T) {
	dir := repositoryWorkDir(t)
	podmanDir, podmanLog := standInPodman(t, podman{noLogin: true})
	caib, caibLog := standInCaib(t, 0)
	stdout, stderr, exit := runDevkit(t, dir, devSpaceEnv(t, podmanDir, caib),
		"devspace-image", "--device-type", "demo-a", "--namespace", "ns", "--tag", "t1", "--registry", "registry.example.com")
	if exit != 1 {
		t.Errorf("exit = %d, want 1; stderr: %s", exit, stderr)
	}
	for _, want := range []string{"devkit: no-login:", "registry.example.com", "(Error: not logged into registry.example.com)",
		"podman login registry.example.com --authfile ~/.config/containers/auth.json"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr does not hold %q: %s", want, stderr)
		}
	}
	if strings.Contains(stderr, "level=warning") {
		t.Errorf("stderr quotes Podman's warning instead of its error: %s", stderr)
	}
	if strings.TrimSpace(stdout) != "" {
		t.Errorf("stdout is not empty: %s", stdout)
	}
	for _, call := range logged(t, podmanLog) {
		if !strings.HasPrefix(call, "info") && !strings.HasPrefix(call, "login ") {
			t.Errorf("podman ran %q without a login to the registry", call)
		}
	}
	if calls := logged(t, caibLog); len(calls) != 0 {
		t.Errorf("caib ran without a login to the registry: %q", calls)
	}
	if _, err := os.Stat(filepath.Join(dir, "device", "build")); !os.IsNotExist(err) {
		t.Errorf("device/build/ was made without a login to the registry (%v)", err)
	}
}

func TestDevSpaceImageStopsWhenTheClusterBuildFails(t *testing.T) {
	dir := repositoryWorkDir(t)
	podmanDir, podmanLog := standInPodman(t, podman{})
	caib, _ := standInCaib(t, 3)
	stdout, stderr, exit := runDevkit(t, dir, devSpaceEnv(t, podmanDir, caib),
		"devspace-image", "--device-type", "demo-a", "--namespace", "ns", "--tag", "t1")
	if exit != 1 || !strings.Contains(stderr, "devkit: build-failed:") {
		t.Errorf("exit = %d, want 1 with build-failed; stderr: %s", exit, stderr)
	}
	if strings.TrimSpace(stdout) != "" {
		t.Errorf("stdout is not empty: %s", stdout)
	}
	for _, call := range logged(t, podmanLog) {
		if strings.HasPrefix(call, "pull ") || strings.Contains(call, "fleet-device-demo-a") {
			t.Errorf("podman went on with the OS image after the failed build: %s", call)
		}
	}
}

func TestMakeDevSpaceImageRunsDevkitWithTheVariables(t *testing.T) {
	tests := []struct {
		name                        string
		args                        []string
		wantNamespace, wantRegistry string
		wantTag                     string
	}{
		{name: "the defaults", args: []string{"DEVICE_TYPE=demo-a", "TAG=t1"}, wantNamespace: "rhadp-examples", wantRegistry: "ghcr.io", wantTag: "t1"},
		{name: "the variables given", args: []string{"DEVICE_TYPE=demo-a", "TAG=t2", "NAMESPACE=ns", "REGISTRY=registry.example.com"}, wantNamespace: "ns", wantRegistry: "registry.example.com", wantTag: "t2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := testutil.MakeEnv(makeSettings, "PATH="+os.Getenv("PATH"))
			args := append([]string{"-n", "devspace-image"}, tt.args...)
			stdout, stderr, exit := testutil.RunMake(t, env, devkitTimeout, args...)
			if exit != 0 {
				t.Fatalf("make %v exit = %d, want 0; stderr: %s", args, exit, stderr)
			}
			var call string
			for _, line := range strings.Split(stdout, "\n") {
				if strings.Contains(line, "bin/devkit devspace-image") {
					call = line
				}
			}
			want := map[string]string{"--device-type": "demo-a", "--namespace": tt.wantNamespace, "--registry": tt.wantRegistry, "--tag": tt.wantTag}
			for flag, value := range want {
				if got, ok := flagValue(call, flag); !ok || got != value {
					t.Errorf("%s is %q, want %q, in: %q", flag, got, value, call)
				}
			}
		})
	}

	env := testutil.MakeEnv(makeSettings, "PATH="+os.Getenv("PATH"))
	_, stderr, exit := testutil.RunMake(t, env, devkitTimeout, "-n", "devspace-image", "DEVICE_TYPE=demo-a", "NAMESPACE=")
	if exit == 0 || !strings.Contains(stderr, "NAMESPACE is not set") {
		t.Errorf("make devspace-image with an empty NAMESPACE: exit %d, stderr %s", exit, stderr)
	}
}
