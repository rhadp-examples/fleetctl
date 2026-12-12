package e2e_test

// The OS image of a booted device: `make e2e-device DEVICE_TYPE=<type>` boots
// devices from the image of that device type and has the operator give one
// of them a release whose OS image does not boot. That image is built here,
// by the image's own builder from the device's manifest with one unit more,
// and pushed to a registry of the test's own.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/testutil"
)

const (
	// deviceManifest is the manifest the device image is built from, and
	// imageBuilder the builder, both as `devkit image` names them, under the
	// repository's root.
	deviceManifest = "device/manifests/device.aib.yml"
	imageBuilder   = "device/bin/auto-image-builder.sh"
	// deviceBuildDir is where the manifest finds what a build made for it;
	// git ignores it.
	deviceBuildDir = "device/build"
	// brokenUnit is the unit that keeps the second OS image from booting.
	brokenUnit = "fleet-e2e-broken.service"
	// brokenImage is the name the second OS image is built under.
	brokenImage = "localhost/fleet-e2e-broken-os:latest"

	// osUpdateSeenTimeout is how long a device has, after its fleet was
	// given a release with another OS image, to report an OS update for it.
	osUpdateSeenTimeout = 3 * time.Minute
	// bootFailureTimeout is how long it has, from the same moment, to be
	// back on its first image and to say so.
	bootFailureTimeout = 15 * time.Minute
)

// brokenUnitText is a unit that fails and reboots the host before the host
// has reached basic.target: the host can reach neither its default target
// nor boot-complete.target, after which a boot counts as a good one.
const brokenUnitText = `[Unit]
Description=A boot that fails
DefaultDependencies=no
Before=basic.target boot-complete.target multi-user.target
FailureAction=reboot-force

[Service]
Type=oneshot
ExecStart=/usr/bin/false

[Install]
RequiredBy=basic.target boot-complete.target multi-user.target
`

// osImage is one slot of a device's OS images, as its inventory names it.
type osImage struct {
	Image  string `json:"image"`
	Digest string `json:"digest"`
}

// osDevice is what `fleetctl device show` prints of a device's OS.
type osDevice struct {
	State   string `json:"state"`
	Desired *struct {
		Change int64 `json:"change"`
	} `json:"desired"`
	Actual *struct {
		DesiredChange int64 `json:"desired_change"`
		OS            struct {
			Booted   *osImage `json:"booted"`
			Staged   *osImage `json:"staged"`
			Rollback *osImage `json:"rollback"`
		} `json:"os"`
		OSUpdate *struct {
			State        string   `json:"state"`
			Digest       *string  `json:"digest"`
			Reason       *string  `json:"reason"`
			FailedChecks []string `json:"failed_checks"`
		} `json:"os_update"`
	} `json:"actual"`
}

// booted is the digest of the image the device's last inventory names as
// booted, "" when it names none.
func (d osDevice) booted() string {
	if d.Actual == nil || d.Actual.OS.Booted == nil {
		return ""
	}
	return d.Actual.OS.Booted.Digest
}

// update is the OS update of the device's last inventory as one line, for a
// message.
func (d osDevice) update() string {
	if d.Actual == nil || d.Actual.OSUpdate == nil {
		return "no OS update"
	}
	u := d.Actual.OSUpdate
	return fmt.Sprintf("%s (reason %s) of %s", u.State, text(u.Reason), text(u.Digest))
}

// showOS returns the OS of the device did as the fleet service holds it.
func (o operator) showOS(t *testing.T, did string) osDevice {
	t.Helper()
	var shown osDevice
	testutil.DecodeOneJSON(t, o.Run(t, deviceMakeTimeout, "", "device", "show", did), &shown)
	return shown
}

// runInRoot runs bin with args in the repository's root, in env, and returns
// what it printed, both outputs together, and whether it exited 0.
func runInRoot(t *testing.T, root string, env []string, timeout time.Duration, bin string, args ...string) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = root
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("%s %v did not return within %s; it printed:\n%s", bin, args, timeout, lastLines(out.String(), 40))
	}
	return out.String(), err == nil
}

// pushBrokenOSImage builds an OS image of deviceType that is the device image
// with brokenUnit enabled, pushes it to the registry on port as
// <repository>:broken, and returns the digest the registry reported. The
// image is built by the builder from a copy of the device's manifest: a
// layer put on the device image with Podman would not be the file system the
// image's boot artifact was sealed for, and bootc refuses to stage that.
func pushBrokenOSImage(t *testing.T, podman string, env []string, root, port, repository, deviceType string) (digest string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, deviceManifest))
	if err != nil {
		t.Fatal(err)
	}
	// The copy stands in the build directory, which is as deep as the
	// manifest's own: the paths of the manifest lead to the same files.
	manifest := string(raw)
	for _, add := range []struct{ after, text string }{
		{"content:\n", ""},
		{"  add_files:\n", "    - path: /usr/lib/systemd/system/" + brokenUnit + "\n      source_path: ../build/" + brokenUnit + "\n"},
		{"    enabled_services:\n", "      - " + brokenUnit + "\n"},
	} {
		if strings.Count(manifest, add.after) < 1 {
			t.Fatalf("%s holds no line %q to add the unit %s after", deviceManifest, add.after, brokenUnit)
		}
		manifest = strings.Replace(manifest, add.after, add.after+add.text, 1)
	}
	buildDir := filepath.Join(root, deviceBuildDir)
	unitFile, manifestFile := filepath.Join(buildDir, brokenUnit), filepath.Join(buildDir, "e2e-broken.aib.yml")
	t.Cleanup(func() {
		_ = os.Remove(unitFile)
		_ = os.Remove(manifestFile)
	})
	for file, content := range map[string]string{unitFile: brokenUnitText, manifestFile: manifest} {
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	storage, stderr, exit := testutil.Run(t, podman, env, nil, deviceMakeTimeout, "info", "--format", "{{.Store.GraphRoot}}")
	if exit != 0 || strings.TrimSpace(storage) == "" {
		t.Fatalf("podman info names no container storage: exit %d: %s", exit, stderr)
	}
	untagAfter(t, podman, env, brokenImage)
	builderEnv := append(append([]string{}, env...), "AIB_LOCAL_CONTAINER_STORAGE="+strings.TrimSpace(storage))
	args := []string{"build", "--target", "qemu", filepath.Join(deviceBuildDir, "e2e-broken.aib.yml"), brokenImage}
	out, ok := runInRoot(t, root, builderEnv, imageBuildTimeout, filepath.Join(root, imageBuilder), args...)
	if !ok && strings.Contains(out, "Unknown pipeline") {
		// The builder's store lost a pipeline it had cached, as `devkit
		// image` knows of it: the second build makes it anew.
		out, ok = runInRoot(t, root, builderEnv, imageBuildTimeout, filepath.Join(root, imageBuilder), args...)
	}
	if !ok {
		t.Fatalf("the builder did not build %s from the manifest with %s; the end of what it printed:\n%s", brokenImage, brokenUnit, lastLines(out, 40))
	}

	// The label is what the host agent reads the image's device type from;
	// a label changes nothing in the image's file system.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM "+brokenImage+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	local := "localhost:" + port + "/" + repository + ":broken"
	untagAfter(t, podman, env, local)
	_, stderr, exit = testutil.Run(t, podman, env, nil, imageBuildTimeout,
		"build", "--pull=never", "--label", "device.type="+deviceType, "--tag", local, dir)
	if exit != 0 {
		t.Fatalf("podman build of %s: exit %d: %s", local, exit, lastLines(stderr, 20))
	}
	digestFile := filepath.Join(dir, "digest")
	_, stderr, exit = testutil.Run(t, podman, env, nil, imageBuildTimeout,
		"push", "--tls-verify=false", "--digestfile", digestFile, local)
	if exit != 0 {
		t.Fatalf("podman push %s: exit %d: %s", local, exit, lastLines(stderr, 20))
	}
	digest = strings.TrimSpace(readFile(digestFile))
	if !registryDigestPattern.MatchString(digest) {
		t.Fatalf("podman push %s reported the digest %q, want a sha256 digest", local, digest)
	}
	return digest
}

// onHost runs command as root on the host of the device d and returns what
// it printed; a command that does not exit 0 fails the test.
func onHost(t *testing.T, d listedDevice, command string) string {
	t.Helper()
	out, ok, err := onDevice(d.SSHPort, command)
	if err != nil || !ok {
		t.Fatalf("device %d: `%s` failed (error %v): %s", d.Index, command, err, out)
	}
	return strings.TrimSpace(out)
}

// bootedDigest is the digest of the image the host of the device d has
// booted, as its bootc tells it.
func bootedDigest(t *testing.T, d listedDevice) string {
	t.Helper()
	var status struct {
		Status struct {
			Booted *struct {
				Image *struct {
					ImageDigest string `json:"imageDigest"`
				} `json:"image"`
			} `json:"booted"`
		} `json:"status"`
	}
	out := onHost(t, d, "bootc status --json")
	if err := json.Unmarshal([]byte(out), &status); err != nil || status.Status.Booted == nil || status.Status.Booted.Image == nil {
		t.Fatalf("device %d: bootc status names no booted image (error %v): %s", d.Index, err, out)
	}
	return status.Status.Booted.Image.ImageDigest
}

// logHost logs what the host of the device d says of its OS update: the end
// of the host agent's journal, its state file, bootc's status and the boots
// its serial log counts.
func logHost(t *testing.T, root string, d listedDevice) {
	t.Helper()
	for _, command := range []string{
		"journalctl -b --no-pager -o cat -u host-agent | tail -n 30",
		"cat /var/lib/host-agent/os-update.json",
		"bootc status --json",
		"ukibootctl dump",
	} {
		out, _, err := onDevice(d.SSHPort, command)
		t.Logf("device %d: `%s` (error %v):\n%s", d.Index, command, err, strings.TrimSpace(out))
	}
	t.Logf("device %d: its bootloader's lines in %s:\n%s", d.Index, d.Log, strings.Join(bootloaderLines(root, d), "\n"))
}

// bootloaderLines are the lines of the device's serial log in which its
// bootloader names the slot it boots.
func bootloaderLines(root string, d listedDevice) []string {
	var lines []string
	for _, line := range strings.Split(readFile(filepath.Join(root, d.Log)), "\n") {
		if strings.Contains(line, "ooting slot") {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return lines
}

func TestADeviceWhoseNewOSImageDoesNotBootReturnsToItsFirstImageByItselfAndReportsItRolledBack(t *testing.T) {
	deviceType := os.Getenv(deviceTypeEnv)
	if deviceType == "" {
		t.Skipf("%s is not set: no device image is built and no device booted", deviceTypeEnv)
	}
	root := testutil.RepoRoot(t)
	vmDir := filepath.Join(root, ".vms")
	if _, err := os.Stat(vmDir); err == nil {
		t.Fatalf("%s exists: run `make vm-down` first", vmDir)
	}
	fleetd, fleetctl := filepath.Join(root, "bin", "fleetd"), filepath.Join(root, "bin", "fleetctl")
	for _, built := range []string{fleetd, fleetctl} {
		if _, err := os.Stat(built); err != nil {
			t.Fatalf("%s is not built: `make e2e-device` builds it: %v", built, err)
		}
	}
	podman, err := exec.LookPath("podman")
	if err != nil {
		t.Fatalf("podman is not on PATH: %v", err)
	}
	arch, ok := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[runtime.GOARCH]
	if !ok {
		t.Fatalf("no device image is built on %s", runtime.GOARCH)
	}
	env := testutil.MakeEnv(deviceMakeSettings)

	// The device image, and a second OS image of the same device type whose
	// host cannot reach its default target, in a registry the device reaches.
	buildDeviceImage(t, env, root, deviceType)
	port := startRegistry(t, podman, env)
	repository := "e2e/" + deviceType + "-os"
	broken := pushBrokenOSImage(t, podman, env, root, port, repository, deviceType)

	stateDir, token := startFleetService(t, env, fleetd)
	op := operator{fleetctl: fleetctl, stateDir: stateDir, token: token}
	op.Create(t, "device-type", map[string]any{
		"name": deviceType, "os_image_repository": deviceHost + ":" + port + "/" + repository, "architecture": arch,
	})
	op.Create(t, "fleet", map[string]any{"name": appsFleet, "device_type": deviceType})

	devices, started := bootTwoDevices(t, env, root, vmDir, deviceType, stateDir, token)
	awaitEnrollmentRequests(t, fleetctl, stateDir, token, deviceType, devices, started)
	// One device is enough: the other stays a request nobody approved.
	d := devices[0]
	// The registry of the test speaks no TLS, which the host's bootc and
	// skopeo take only from a registry they were told to.
	onHost(t, d, fmt.Sprintf("mkdir -p /etc/containers/registries.conf.d && printf '[[registry]]\\nlocation = \"%s:%s\"\\ninsecure = true\\n' >/etc/containers/registries.conf.d/50-fleet-e2e.conf",
		deviceHost, port))
	first := bootedDigest(t, d)
	if !registryDigestPattern.MatchString(first) || first == broken {
		t.Fatalf("device %d: its bootc names the booted image %q, want a sha256 digest other than the second image's, %s", d.Index, first, broken)
	}
	op.Run(t, deviceMakeTimeout, "", "enrollment", "approve", *d.DID)

	// The device connects and reports the image it booted, with no OS update.
	approved := time.Now()
	for {
		shown := op.showOS(t, *d.DID)
		if shown.State == "Online" && shown.booted() == first {
			if shown.Actual.OSUpdate != nil {
				t.Fatalf("device %d: its first inventory names the OS update %s, want none", d.Index, shown.update())
			}
			break
		}
		if time.Since(approved) > firstReportTimeout {
			logAgentJournals(t, devices[:1], 40)
			t.Fatalf("device %d: %s after it was approved, the fleet service shows it as %s with the booted image %q, want Online with %s",
				d.Index, time.Since(approved).Round(time.Second), shown.State, shown.booted(), first)
		}
		time.Sleep(5 * time.Second)
	}

	// A release whose OS image does not boot. The wait is not the test's:
	// the device is away for most of what follows.
	op.Create(t, "release", map[string]any{
		"name": "broken", "device_type": deviceType, "os_image_digest": broken, "apps": []map[string]any{},
	})
	op.Run(t, deviceMakeTimeout, "", "fleet", "set", appsFleet, "--release", "broken")
	set := time.Now()

	// The device takes the image up: its inventory names an OS update for
	// it, whatever its state by now.
	for {
		shown := op.showOS(t, *d.DID)
		if shown.Actual != nil && shown.Actual.OSUpdate != nil && text(shown.Actual.OSUpdate.Digest) == broken {
			t.Logf("device %d: %s after the release was set, its inventory names the OS update %s", d.Index, time.Since(set).Round(time.Second), shown.update())
			break
		}
		if time.Since(set) > osUpdateSeenTimeout {
			logAgentJournals(t, devices[:1], 40)
			logHost(t, root, d)
			t.Fatalf("device %d: %s after its fleet was given a release with the OS image %s, its inventory names %s, want an OS update of that image",
				d.Index, osUpdateSeenTimeout, broken, shown.update())
		}
		time.Sleep(5 * time.Second)
	}

	// Nobody helps from here on: the host agent reboots into the image, the
	// image fails to boot until its bootloader gives it up, the first image
	// boots again, and the host agent finds itself there.
	for {
		shown := op.showOS(t, *d.DID)
		u := osDevice{}.Actual
		if shown.Actual != nil {
			u = shown.Actual
		}
		if shown.State == "Online" && u != nil && u.OSUpdate != nil && u.OSUpdate.State == "RolledBack" {
			if text(u.OSUpdate.Reason) != "boot-failed" || text(u.OSUpdate.Digest) != broken || shown.booted() != first {
				logHost(t, root, d)
				t.Fatalf("device %d: its inventory names the OS update %s with the booted image %q, want RolledBack for boot-failed of %s with the first image, %s, booted",
					d.Index, shown.update(), shown.booted(), broken, first)
			}
			t.Logf("device %d: %s after the release was set, its inventory names the OS update %s with its first image booted", d.Index, time.Since(set).Round(time.Second), shown.update())
			break
		}
		if time.Since(set) > bootFailureTimeout {
			logAgentJournals(t, devices[:1], 40)
			logHost(t, root, d)
			t.Fatalf("device %d: %s after its fleet was given a release whose OS image does not boot, the fleet service shows it as %s with the OS update %s and the booted image %q, want Online, RolledBack for boot-failed, with %s booted",
				d.Index, bootFailureTimeout, shown.State, shown.update(), shown.booted(), first)
		}
		time.Sleep(10 * time.Second)
	}

	// The host itself runs its first image, and it was its bootloader that
	// gave the second one up, after as many boots as it counts.
	if now := bootedDigest(t, d); now != first {
		t.Errorf("device %d: its bootc names the booted image %s after the return, want the first image, %s", d.Index, now, first)
	}
	if state := onHost(t, d, "cat /var/lib/host-agent/os-update.json"); !strings.Contains(state, broken) || !strings.Contains(state, "boot-failed") {
		t.Errorf("device %d: the host agent's state file is %s, want the image %s recorded as left for boot-failed", d.Index, state, broken)
	}
	boots := bootloaderLines(root, d)
	t.Logf("device %d: its bootloader named the slot it boots %d times:\n%s", d.Index, len(boots), strings.Join(boots, "\n"))
	logHost(t, root, d)
}
