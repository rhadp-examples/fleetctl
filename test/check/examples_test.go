package check_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/testutil"
)

// examplesRun is one run of a script of examples/bin on a build directory of
// the test, with stubs in the place of fleetctl and curl.
type examplesRun struct {
	stdout, stderr string
	exit           int
	// fleetctl and curl are the calls of the two stubs, one line each: the
	// arguments, separated by spaces.
	fleetctl, curl []string
}

// runExample runs examples/bin/<script> with args. The build directory holds
// what examples/bin/connect and examples/bin/os-image leave: a fleet.env that
// names a connected fleet service, and the OS image of version 1. fleetctl is
// a stub that records its arguments and answers a fleet without a release;
// curl is a stub first on PATH that records its arguments, prints curlPrints
// and exits with curlExit. env is added to an environment without any of the
// examples' settings.
func runExample(t *testing.T, script string, args []string, curlPrints string, curlExit int, env ...string) examplesRun {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not on PATH")
	}
	root := testutil.RepoRoot(t)
	build := filepath.Join(t.TempDir(), "build")
	stubs := filepath.Join(t.TempDir(), "stubs")
	files := map[string]string{
		filepath.Join(build, "fleet.env"):          "EXAMPLES_ENV=local\n",
		filepath.Join(build, "os", "1", "os.json"): `{"os_image": {"digest": "sha256:` + strings.Repeat("a", 64) + `"}}` + "\n",
		filepath.Join(stubs, "fleetctl"): "#!/bin/sh\n" +
			"printf '%s\\n' \"$*\" >>\"$STUBS/fleetctl.calls\"\n" +
			"[ \"$1 $2\" = \"fleet show\" ] && echo '{}'\n" +
			"exit 0\n",
		filepath.Join(stubs, "curl"): "#!/bin/sh\n" +
			"printf '%s\\n' \"$*\" >>\"$STUBS/curl.calls\"\n" +
			"printf '%s' \"$CURL_PRINTS\"\n" +
			"exit \"$CURL_EXIT\"\n",
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	full := []string{
		"PATH=" + stubs + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"STUBS=" + stubs,
		"EXAMPLES_BUILD=" + build,
		"FLEETCTL=" + filepath.Join(stubs, "fleetctl"),
		"CURL_PRINTS=" + curlPrints,
		"CURL_EXIT=" + strconv.Itoa(curlExit),
	}
	full = append(full, env...)
	var run examplesRun
	run.stdout, run.stderr, run.exit = testutil.Run(t, bash, full, nil, 30*time.Second,
		append([]string{filepath.Join(root, "examples", "bin", script)}, args...)...)
	calls := func(name string) []string {
		raw, err := os.ReadFile(filepath.Join(stubs, name+".calls"))
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	}
	run.fleetctl, run.curl = calls("fleetctl"), calls("curl")
	return run
}

var releaseArgs = []string{"noqm-1", "--os", "1"}

func TestTheExamplesRefuseAPrivateReleaseWithoutARegistryFrontThatAnswers(t *testing.T) {
	for _, tc := range []struct {
		name       string
		env        []string
		curlPrints string
		curlExit   int
		// asked is whether the front is asked at all.
		asked bool
	}{
		{"no REGISTRY_URL", nil, "200", 0, false},
		{"a front that is not ready", []string{"REGISTRY_URL=https://reg.example.com"}, "503", 0, true},
		{"a front that does not answer", []string{"REGISTRY_URL=https://reg.example.com"}, "000", 7, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runExample(t, "release", releaseArgs, tc.curlPrints, tc.curlExit, append(tc.env, "PRIVATE=on")...)

			if run.exit != 1 {
				t.Errorf("exit code = %d, want 1; stderr: %s", run.exit, run.stderr)
			}
			for _, want := range []string{"PRIVATE=on", "FLEETD_REGISTRY_PUBLIC_URL", "FLEETD_REGISTRY_CREDENTIAL_URL", "REGISTRY_URL"} {
				if !strings.Contains(run.stderr, want) {
					t.Errorf("stderr does not name %s: %s", want, run.stderr)
				}
			}
			if len(run.fleetctl) != 0 {
				t.Errorf("fleetctl was called before the refusal: %v", run.fleetctl)
			}
			if run.stdout != "" {
				t.Errorf("a release was printed: %s", run.stdout)
			}
			if tc.asked != (len(run.curl) == 1) {
				t.Errorf("curl was called %v, want asked = %v", run.curl, tc.asked)
			}
		})
	}
}

func TestTheExamplesCreateTheSameReleaseWithPrivatePackagesAsWithPublicOnes(t *testing.T) {
	private := runExample(t, "release", releaseArgs, "200", 0, "PRIVATE=on", "REGISTRY_URL=https://reg.example.com")
	if private.exit != 0 {
		t.Fatalf("with PRIVATE=on and a front that answers: exit code %d; stderr: %s", private.exit, private.stderr)
	}
	// The front is asked whether it is there, once, within 10 s.
	if len(private.curl) != 1 || !strings.Contains(private.curl[0], "https://reg.example.com/healthz") || !strings.Contains(private.curl[0], "--max-time 10") {
		t.Errorf("curl was called %v, want one GET of https://reg.example.com/healthz limited to 10 s", private.curl)
	}
	if len(private.fleetctl) == 0 || private.fleetctl[len(private.fleetctl)-1] != "release create -" {
		t.Errorf("fleetctl was called %v, want the release created last", private.fleetctl)
	}

	for name, env := range map[string][]string{
		"PRIVATE unset": nil,
		"PRIVATE=off":   {"PRIVATE=off"},
		// The front's address alone asks nothing of it.
		"PRIVATE=off with REGISTRY_URL": {"PRIVATE=off", "REGISTRY_URL=https://reg.example.com"},
	} {
		public := runExample(t, "release", releaseArgs, "503", 7, env...)
		if public.exit != 0 {
			t.Errorf("%s: exit code %d; stderr: %s", name, public.exit, public.stderr)
		}
		if len(public.curl) != 0 {
			t.Errorf("%s: curl was called: %v", name, public.curl)
		}
		if strings.Join(public.fleetctl, "\n") != strings.Join(private.fleetctl, "\n") {
			t.Errorf("%s: fleetctl was called %v, want as with PRIVATE=on, %v", name, public.fleetctl, private.fleetctl)
		}
		if public.stdout != private.stdout || public.stdout == "" {
			t.Errorf("%s: the release is %q, want the one of PRIVATE=on, %q", name, public.stdout, private.stdout)
		}
	}
}

func TestTheExamplesRefuseAValueOfPrivateThatIsNeitherOnNorOff(t *testing.T) {
	for _, script := range []string{"status", "release"} {
		run := runExample(t, script, releaseArgs, "200", 0, "PRIVATE=yes")
		if run.exit != 1 {
			t.Errorf("%s: exit code = %d, want 1; stderr: %s", script, run.exit, run.stderr)
		}
		for _, want := range []string{"PRIVATE", "on", "off", "yes"} {
			if !strings.Contains(run.stderr, want) {
				t.Errorf("%s: stderr does not name %s: %s", script, want, run.stderr)
			}
		}
		if len(run.fleetctl) != 0 || len(run.curl) != 0 {
			t.Errorf("%s: fleetctl %v and curl %v were called", script, run.fleetctl, run.curl)
		}
	}
}
