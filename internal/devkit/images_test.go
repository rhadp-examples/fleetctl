package devkit_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/txsvc/fleetctl/internal/testutil"
)

// makeSettings are the variables of make and of the Makefile that the test
// process may have in its environment and that would change what
// `make device-images` does: each test sets the ones it means.
var makeSettings = []string{
	"MAKEFLAGS", "MAKELEVEL", "MFLAGS", "MAKEOVERRIDES",
	"DEVICE_TYPE", "VERSION", "NAMESPACE", "REGISTRY", "COMMIT", "BUILD_TIME",
	"HOST_METRICS", "FLEETD_E2E_HOST_METRICS",
	"PATH", "container", "DEVKIT_BUILDER", "DEVKIT_AIR",
}

// pushDigest is the digest the Podman stand-in reports for its nth push.
func pushDigest(n int) string {
	return fmt.Sprintf("sha256:%064d", n)
}

// timelineBuilder wraps a builder stand-in so that each of its calls is also
// noted in podmanLog, as `builder <arguments>`: the one log then holds the
// calls of both tools in the order they were made.
func timelineBuilder(t *testing.T, builder, podmanLog string) string {
	t.Helper()
	wrapper := filepath.Join(t.TempDir(), "builder")
	script := "#!/bin/sh\n" +
		"printf 'builder %s\\n' \"$*\" >> '" + podmanLog + "'\n" +
		"exec '" + builder + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write builder wrapper: %v", err)
	}
	return wrapper
}

// hasWords says whether call holds words next to each other, in that order.
func hasWords(call string, words ...string) bool {
	fields := strings.Fields(call)
	for i := 0; i+len(words) <= len(fields); i++ {
		if reflect.DeepEqual(fields[i:i+len(words)], words) {
			return true
		}
	}
	return false
}

// pushes are the images the `podman push` calls of calls name, in order. It
// fails the test for a push that asks for no digest file.
func pushes(t *testing.T, calls []string) []string {
	t.Helper()
	var out []string
	for _, call := range calls {
		fields := strings.Fields(call)
		if fields[0] != "push" {
			continue
		}
		if !hasWords(call, "--digestfile") {
			t.Errorf("a push asks for no digest file: %s", call)
		}
		out = append(out, fields[len(fields)-1])
	}
	return out
}

// lastIndex is the index of the last of calls that match holds for, and -1
// when it holds for none.
func lastIndex(calls []string, match func(string) bool) int {
	at := -1
	for i, call := range calls {
		if match(call) {
			at = i
		}
	}
	return at
}

func TestDeviceImagesBuildsPushesAndPrintsTheImagesOfARelease(t *testing.T) {
	needsABuildThatCanRun(t)
	dir := workDir(t)
	podmanDir, podmanLog := standInPodman(t, podman{})
	builder, builderLog := standInBuilder(t, false)
	env := devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+timelineBuilder(t, builder, podmanLog))

	stdout, stderr, exit := runDevkit(t, dir, env,
		"device-images", "--device-type", "demo-a", "--version", "1", "--namespace", "ns")
	if exit != 0 {
		t.Fatalf("devkit device-images exit = %d, want 0; stderr: %s", exit, stderr)
	}

	const osImage, ticker = "ghcr.io/ns/demo-a-os:1", "ghcr.io/ns/ticker:1"
	calls := logged(t, podmanLog)
	timeline := strings.Join(calls, "\n")

	// The OS image is the manifest built as a bootc container image, and no
	// disk image.
	wantBuilder := []string{"build --target qemu " + manifestPath + " " + osImage}
	if got := logged(t, builderLog); !reflect.DeepEqual(got, wantBuilder) {
		t.Errorf("builder calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantBuilder, "\n"))
	}
	if files := imagesOf(t, dir, ""); len(files) != 0 {
		t.Errorf("images/ holds %q, want no disk image", files)
	}
	// Without the option the OS image records nothing on the host.
	if b, err := os.ReadFile(filepath.Join(dir, "device", "build", "host-metrics")); err != nil || string(b) != "off\n" {
		t.Errorf("device/build/host-metrics = %q (%v), want the one line %q", b, err, "off\n")
	}

	builds := map[string]int{
		"the builder's build of the OS image": lastIndex(calls, func(c string) bool {
			return strings.HasPrefix(c, "builder build ") && strings.HasSuffix(c, " "+osImage)
		}),
		"a podman build that labels the OS image with its device type and version": lastIndex(calls, func(c string) bool {
			return strings.HasPrefix(c, "build ") && hasWords(c, "--label", "device.type=demo-a") &&
				hasWords(c, "--label", "version=1") && hasWords(c, "--tag", osImage)
		}),
		"the podman build of ticker": lastIndex(calls, func(c string) bool {
			return strings.HasPrefix(c, "build ") && hasWords(c, "--target", "ticker")
		}),
		"ticker's image named " + ticker: lastIndex(calls, func(c string) bool {
			return strings.HasPrefix(c, "tag ") && strings.HasSuffix(c, " "+ticker)
		}),
	}
	firstPush := -1
	for i, call := range calls {
		if strings.HasPrefix(call, "push ") {
			firstPush = i
			break
		}
	}
	for what, at := range builds {
		switch {
		case at < 0:
			t.Errorf("the calls hold no %s:\n%s", what, timeline)
		case firstPush >= 0 && at > firstPush:
			t.Errorf("%s came after a push:\n%s", what, timeline)
		}
	}

	pushed := pushes(t, calls)
	if !reflect.DeepEqual(pushed, []string{osImage, ticker}) && !reflect.DeepEqual(pushed, []string{ticker, osImage}) {
		t.Fatalf("pushed %q, want %s and %s once each; calls:\n%s", pushed, osImage, ticker, timeline)
	}
	digests := map[string]string{}
	for i, image := range pushed {
		digests[image] = pushDigest(i + 1)
	}

	var got map[string]any
	testutil.DecodeOneJSON(t, stdout, &got)
	want := map[string]any{
		"device_type": "demo-a",
		"version":     "1",
		"os_image": map[string]any{
			"repository": "ghcr.io/ns/demo-a-os",
			"digest":     digests[osImage],
		},
		"apps": []any{
			map[string]any{"name": "ticker", "image": "ghcr.io/ns/ticker@" + digests[ticker]},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stdout is the object\n%v\nwant\n%v\nstdout:\n%s", got, want, stdout)
	}
	for _, printed := range []string{"builder stdout: build", "podman stdout: build", "podman stderr: push 2"} {
		if !strings.Contains(stderr, printed) {
			t.Errorf("stderr does not hold %q:\n%s", printed, stderr)
		}
	}
}

func TestDeviceImagesPushesToGhcrUnlessARegistryIsGiven(t *testing.T) {
	needsABuildThatCanRun(t)
	const route = "default-route-openshift-image-registry.apps.example.com"
	tests := []struct {
		name     string
		registry []string
		wantHost string
	}{
		{name: "no registry given", wantHost: "ghcr.io"},
		{name: "another registry", registry: []string{"--registry", "registry.example.com"}, wantHost: "registry.example.com"},
		{name: "a cluster's registry by its route", registry: []string{"--registry", route}, wantHost: route},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := workDir(t)
			podmanDir, podmanLog := standInPodman(t, podman{})
			builder, _ := standInBuilder(t, false)
			args := append([]string{"device-images", "--device-type", "demo-a", "--version", "1", "--namespace", "ns"},
				tt.registry...)

			stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+builder), args...)
			if exit != 0 {
				t.Fatalf("devkit %v exit = %d, want 0; stderr: %s", args, exit, stderr)
			}

			calls := logged(t, podmanLog)
			want := []string{tt.wantHost + "/ns/demo-a-os:1", tt.wantHost + "/ns/ticker:1"}
			if got := pushes(t, calls); !reflect.DeepEqual(got, want) {
				t.Errorf("pushed %q, want %q", got, want)
			}
			// The login is the one Podman already holds: devkit asks for none.
			for _, call := range calls {
				if strings.HasPrefix(call, "login") || strings.Contains(call, "--creds") || strings.Contains(call, "--authfile") {
					t.Errorf("devkit gave Podman a login of its own: %s", call)
				}
			}

			var printed struct {
				OSImage struct {
					Repository string `json:"repository"`
				} `json:"os_image"`
				Apps []struct {
					Image string `json:"image"`
				} `json:"apps"`
			}
			testutil.DecodeOneJSON(t, stdout, &printed)
			if printed.OSImage.Repository != tt.wantHost+"/ns/demo-a-os" {
				t.Errorf("os_image.repository = %q, want %q", printed.OSImage.Repository, tt.wantHost+"/ns/demo-a-os")
			}
			if len(printed.Apps) != 1 || !strings.HasPrefix(printed.Apps[0].Image, tt.wantHost+"/ns/ticker@sha256:") {
				t.Errorf("apps = %+v, want ticker's image under %s/ns/", printed.Apps, tt.wantHost)
			}
		})
	}
}

// flagValue is the word after flag in the shell command line, without the
// quotes around it, and false when the line does not hold the flag.
func flagValue(line, flag string) (string, bool) {
	fields := strings.Fields(line)
	for i, f := range fields {
		if f == flag && i+1 < len(fields) {
			return strings.Trim(fields[i+1], `"'`), true
		}
	}
	return "", false
}

func TestMakeDeviceImagesRunsDevkitWithTheVariables(t *testing.T) {
	tests := []struct {
		name string
		// args are the variables on make's command line, after flags, the
		// options of make itself, and env the ones in its environment.
		flags, args, env []string
		wantRegistry     string
		// wantNamespace is the value of --namespace, ns when empty.
		wantNamespace string
		// wantHostMetrics is the value of --host-metrics; the command names
		// no --host-metrics when it is empty.
		wantHostMetrics string
	}{
		{
			name:         "ghcr.io unless REGISTRY is set",
			args:         []string{"DEVICE_TYPE=demo-a", "VERSION=1", "NAMESPACE=ns"},
			wantRegistry: "ghcr.io",
		},
		{
			name:          "rhadp-examples unless NAMESPACE is set",
			args:          []string{"DEVICE_TYPE=demo-a", "VERSION=1"},
			wantRegistry:  "ghcr.io",
			wantNamespace: "rhadp-examples",
		},
		{
			name:         "the registry REGISTRY names",
			args:         []string{"DEVICE_TYPE=demo-a", "VERSION=1", "NAMESPACE=ns", "REGISTRY=registry.example.com"},
			wantRegistry: "registry.example.com",
		},
		{
			name:         "the variables from the environment",
			env:          []string{"DEVICE_TYPE=demo-a", "VERSION=1", "NAMESPACE=ns", "REGISTRY=registry.example.com"},
			wantRegistry: "registry.example.com",
		},
		{
			name:         "the variables from the environment, which make -e puts before the Makefile's",
			flags:        []string{"-e"},
			env:          []string{"DEVICE_TYPE=demo-a", "VERSION=1", "NAMESPACE=ns", "REGISTRY=registry.example.com"},
			wantRegistry: "registry.example.com",
		},
		{
			name:            "HOST_METRICS on the command line",
			args:            []string{"DEVICE_TYPE=demo-a", "VERSION=1", "NAMESPACE=ns", "HOST_METRICS=on"},
			wantRegistry:    "ghcr.io",
			wantHostMetrics: "on",
		},
		{
			name:            "HOST_METRICS from the environment",
			env:             []string{"DEVICE_TYPE=demo-a", "VERSION=1", "NAMESPACE=ns", "HOST_METRICS=off"},
			wantRegistry:    "ghcr.io",
			wantHostMetrics: "off",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := testutil.MakeEnv(makeSettings, append([]string{"PATH=" + os.Getenv("PATH")}, tt.env...)...)
			args := append(append(tt.flags, "-n", "device-images"), tt.args...)
			stdout, stderr, exit := testutil.RunMake(t, env, devkitTimeout, args...)
			if exit != 0 {
				t.Fatalf("make %v exit = %d, want 0; stderr: %s", args, exit, stderr)
			}
			if !strings.Contains(stdout, "-o bin/devkit ./cmd/devkit") {
				t.Errorf("make -n device-images does not build bin/devkit:\n%s", stdout)
			}
			var call string
			for _, line := range strings.Split(stdout, "\n") {
				if strings.Contains(line, "bin/devkit device-images") {
					call = line
				}
			}
			if call == "" {
				t.Fatalf("make -n device-images names no `devkit device-images`:\n%s", stdout)
			}
			namespace := tt.wantNamespace
			if namespace == "" {
				namespace = "ns"
			}
			want := map[string]string{
				"--device-type": "demo-a", "--version": "1", "--namespace": namespace, "--registry": tt.wantRegistry,
			}
			for flag, value := range want {
				if got, ok := flagValue(call, flag); !ok || got != value {
					t.Errorf("%s is %q, want %q, in: %s", flag, got, value, call)
				}
			}
			got, given := flagValue(call, "--host-metrics")
			switch {
			case tt.wantHostMetrics == "" && given:
				t.Errorf("without HOST_METRICS the command names --host-metrics: %s", call)
			case tt.wantHostMetrics != "" && got != tt.wantHostMetrics:
				t.Errorf("--host-metrics is %q, want %q, in: %s", got, tt.wantHostMetrics, call)
			}
		})
	}
}

func TestDeviceImagesWithHostMetricsOnBuildsTheOSImageFromAManifestWithTheHostsMetrics(t *testing.T) {
	needsABuildThatCanRun(t)
	dir := repositoryWorkDir(t)
	podmanDir, podmanLog := standInPodman(t, podman{})
	builder, builderLog := standInBuilder(t, false)
	wrapper, seen := notingBuilder(t, builder)

	stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+wrapper),
		"device-images", "--device-type", "demo-a", "--version", "1", "--namespace", "ns", "--host-metrics", "on")
	if exit != 0 {
		t.Fatalf("devkit device-images --host-metrics on exit = %d, want 0; stderr: %s", exit, stderr)
	}

	const osImage, ticker = "ghcr.io/ns/demo-a-os:1", "ghcr.io/ns/ticker:1"
	wantBuilder := []string{"build --target qemu " + builtManifest + " " + osImage}
	if got := logged(t, builderLog); !reflect.DeepEqual(got, wantBuilder) {
		t.Errorf("builder calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantBuilder, "\n"))
	}
	if got := seenFile(t, seen, "host-metrics"); got != "on\n" {
		t.Errorf("device/build/host-metrics = %q, want the one line %q", got, "on\n")
	}
	m := parseManifest(t, builtManifest, []byte(seenFile(t, seen, "manifest")))
	if !slices.Contains(m.Content.RPMs, "pcp") || !slices.Contains(m.Content.Systemd.EnabledServices, "pmlogger.service") {
		t.Errorf("the manifest the builder was given installs no pcp on the host and enables no pmlogger.service: %q, %q",
			m.Content.RPMs, m.Content.Systemd.EnabledServices)
	}
	if pushed := pushes(t, logged(t, podmanLog)); len(pushed) != 2 || !slices.Contains(pushed, osImage) || !slices.Contains(pushed, ticker) {
		t.Errorf("pushed %q, want %s and %s once each", pushed, osImage, ticker)
	}

	// What the command prints is what it prints without the option.
	var got map[string]any
	testutil.DecodeOneJSON(t, stdout, &got)
	keys := []string{}
	for k := range got {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"apps", "device_type", "os_image", "version"}) {
		t.Errorf("stdout is an object with the keys %q, want apps, device_type, os_image and version: %s", keys, stdout)
	}
	if osImage, _ := got["os_image"].(map[string]any); osImage["repository"] != "ghcr.io/ns/demo-a-os" {
		t.Errorf("os_image = %v, want the repository ghcr.io/ns/demo-a-os", got["os_image"])
	}
}

func TestMakeDeviceImagesRefusesWithoutAVersionOrWithAnEmptyNamespace(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantName string
	}{
		{name: "no VERSION", args: []string{"DEVICE_TYPE=demo-a", "NAMESPACE=ns"}, wantName: "VERSION"},
		{name: "an empty VERSION", args: []string{"DEVICE_TYPE=demo-a", "NAMESPACE=ns", "VERSION="}, wantName: "VERSION"},
		{name: "an empty NAMESPACE", args: []string{"DEVICE_TYPE=demo-a", "VERSION=1", "NAMESPACE="}, wantName: "NAMESPACE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			podmanDir, podmanLog := standInPodman(t, podman{})
			builder, builderLog := standInBuilder(t, false)
			env := testutil.MakeEnv(makeSettings, "PATH="+toolPath(podmanDir), "DEVKIT_BUILDER="+builder)

			args := append([]string{"device-images"}, tt.args...)
			stdout, stderr, exit := testutil.RunMake(t, env, devkitTimeout, args...)
			if exit == 0 {
				t.Errorf("make %v exit = 0, want non-zero", args)
			}
			if !strings.Contains(stderr, tt.wantName+" is not set") {
				t.Errorf("stderr does not say that %s is not set:\n%s", tt.wantName, stderr)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if calls := append(logged(t, podmanLog), logged(t, builderLog)...); len(calls) != 0 {
				t.Errorf("a tool ran: %q", calls)
			}
		})
	}
}

func TestDeviceImagesRefusesWithoutAVersionOrANamespace(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantName string
	}{
		{name: "no version", args: []string{"--device-type", "demo-a", "--namespace", "ns"}, wantName: "VERSION"},
		{name: "an empty version", args: []string{"--device-type", "demo-a", "--namespace", "ns", "--version", ""}, wantName: "VERSION"},
		{name: "no namespace", args: []string{"--device-type", "demo-a", "--version", "1"}, wantName: "NAMESPACE"},
		{name: "an empty namespace", args: []string{"--device-type", "demo-a", "--version", "1", "--namespace", ""}, wantName: "NAMESPACE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := workDir(t)
			podmanDir, podmanLog := standInPodman(t, podman{})
			builder, builderLog := standInBuilder(t, false)

			args := append([]string{"device-images"}, tt.args...)
			stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+builder), args...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stderr: %s", exit, stderr)
			}
			if !strings.HasPrefix(stderr, "devkit: missing-variable: ") || strings.Count(stderr, "\n") != 1 {
				t.Errorf("stderr is not the one line `devkit: missing-variable: ...`:\n%s", stderr)
			}
			if !strings.Contains(stderr, tt.wantName) {
				t.Errorf("the refusal does not name %s: %s", tt.wantName, stderr)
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

func TestDeviceImagesReportsAPushTheRegistryRefuses(t *testing.T) {
	needsABuildThatCanRun(t)
	tests := []struct {
		name string
		// refuse is the push the registry refuses, and wantImage the image
		// of that push.
		refuse    int
		wantImage string
	}{
		{name: "the second push, after the other image was pushed", refuse: 2, wantImage: "ghcr.io/ns/ticker:1"},
		{name: "the first push", refuse: 1, wantImage: "ghcr.io/ns/demo-a-os:1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := workDir(t)
			podmanDir, podmanLog := standInPodman(t, podman{refusePush: tt.refuse})
			builder, _ := standInBuilder(t, false)

			stdout, stderr, exit := runDevkit(t, dir, devkitEnv(toolPath(podmanDir), "DEVKIT_BUILDER="+builder),
				"device-images", "--device-type", "demo-a", "--version", "1", "--namespace", "ns")
			if exit != 1 {
				t.Errorf("exit = %d, want 1; stderr: %s", exit, stderr)
			}
			if got := pushes(t, logged(t, podmanLog)); len(got) != tt.refuse {
				t.Errorf("pushed %q, want the refused push to be number %d and the last", got, tt.refuse)
			}
			if !strings.Contains(stderr, "unauthorized") {
				t.Errorf("stderr does not hold what Podman printed:\n%s", stderr)
			}
			last := lastLine(stderr)
			if !strings.HasPrefix(last, "devkit: push-refused: ") {
				t.Errorf("stderr does not end with a line `devkit: push-refused: ...`:\n%s", stderr)
			}
			if !strings.Contains(last, tt.wantImage) {
				t.Errorf("the refusal does not name %s: %s", tt.wantImage, last)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
		})
	}
}
