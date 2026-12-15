//go:build booted

// The checks of a booted device are unlinked: they drove devkit, which is
// gone, and the demo workload, which is no longer built
// (docs/adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md).
// They build only with -tags booted, and they move to the repository of
// examples with ticker.

package e2e_test

// The OS image of a booted device: `make e2e-device DEVICE_TYPE=<type>` boots
// devices from the image of that device type and has the operator give one
// of them releases with other OS images: one that boots and is healthy, the
// first one again, one whose app is not healthy, and, in a check of its own,
// one that does not boot. Those images are built here, by the image's own
// builder from the device's manifest with a change, and pushed to a registry
// of the test's own.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/testutil"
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
	// osMarker is the file an OS image built here names itself in, and
	// osMarkerPath where a host that booted the image holds it.
	osMarker     = "fleet-e2e-os"
	osMarkerPath = "/usr/lib/fleet/e2e-os"
	// unhealthyUnit is ticker's unit with a health check that always fails.
	unhealthyUnit = "fleet-e2e-unhealthy-ticker.container"
	// tickerUnitSource is how the device's manifest names ticker's unit.
	tickerUnitSource = "source_path: ../units/ticker.container\n"

	// osUpdateSeenTimeout is how long a device has, after its fleet was
	// given a release with another OS image, to report an OS update for it.
	osUpdateSeenTimeout = 3 * time.Minute
	// bootFailureTimeout is how long it has, from the same moment, to be
	// back on its first image and to say so.
	bootFailureTimeout = 15 * time.Minute
	// osUpdateWait is how long `fleet set --wait` has, in seconds, for an OS
	// image the device pulls, boots and checks.
	osUpdateWait = 900
	// failedCheckTimeout is how long a device has, after its fleet was given
	// a release whose OS image boots with an app that is not healthy, to be
	// back on the image from before and to say so: the host agent gives the
	// image 300 s after its start.
	failedCheckTimeout = 20 * time.Minute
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

// manifestEdit is one change to the device's manifest: the first old in it
// is replaced by new.
type manifestEdit struct{ old, new string }

// after is the edit that adds text after the first line in the manifest.
func after(line, text string) manifestEdit {
	return manifestEdit{line, line + text}
}

// pushOSImage builds an OS image of deviceType from the device's manifest
// with the edits, with the files, each by its name, beside the manifest's
// copy in the build directory, pushes it to the registry on port as
// <repository>:<tag>, and returns the digest the registry reported. The
// image is built by the builder from a copy of the device's manifest: a
// layer put on the device image with Podman would not be the file system the
// image's boot artifact was sealed for, and bootc refuses to stage that.
func pushOSImage(t *testing.T, podman string, env []string, root, port, repository, deviceType, tag string, files map[string]string, edits ...manifestEdit) (digest string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, deviceManifest))
	if err != nil {
		t.Fatal(err)
	}
	// The copy stands in the build directory, which is as deep as the
	// manifest's own: the paths of the manifest lead to the same files.
	manifest := string(raw)
	for _, edit := range edits {
		if strings.Count(manifest, edit.old) < 1 {
			t.Fatalf("%s holds no %q to change for the image %s", deviceManifest, edit.old, tag)
		}
		manifest = strings.Replace(manifest, edit.old, edit.new, 1)
	}
	buildDir := filepath.Join(root, deviceBuildDir)
	manifestName := "e2e-" + tag + ".aib.yml"
	written := map[string]string{manifestName: manifest}
	for name, content := range files {
		written[name] = content
	}
	for name, content := range written {
		file := filepath.Join(buildDir, name)
		t.Cleanup(func() { _ = os.Remove(file) })
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	storage, stderr, exit := testutil.Run(t, podman, env, nil, deviceMakeTimeout, "info", "--format", "{{.Store.GraphRoot}}")
	if exit != 0 || strings.TrimSpace(storage) == "" {
		t.Fatalf("podman info names no container storage: exit %d: %s", exit, stderr)
	}
	built := "localhost/fleet-e2e-" + tag + "-os:latest"
	untagAfter(t, podman, env, built)
	builderEnv := append(append([]string{}, env...), "AIB_LOCAL_CONTAINER_STORAGE="+strings.TrimSpace(storage))
	args := []string{"build", "--target", "qemu", filepath.Join(deviceBuildDir, manifestName), built}
	out, ok := runInRoot(t, root, builderEnv, imageBuildTimeout, filepath.Join(root, imageBuilder), args...)
	if !ok && strings.Contains(out, "Unknown pipeline") {
		// The builder's store lost a pipeline it had cached, as `devkit
		// image` knows of it: the second build makes it anew.
		out, ok = runInRoot(t, root, builderEnv, imageBuildTimeout, filepath.Join(root, imageBuilder), args...)
	}
	if !ok {
		t.Fatalf("the builder did not build %s from the manifest %s; the end of what it printed:\n%s", built, manifestName, lastLines(out, 40))
	}

	// The label is what the host agent reads the image's device type from;
	// a label changes nothing in the image's file system.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM "+built+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	local := "localhost:" + port + "/" + repository + ":" + tag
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

// pushBrokenOSImage pushes, as <repository>:broken, an OS image that is the
// device image with brokenUnit enabled, and returns its digest.
func pushBrokenOSImage(t *testing.T, podman string, env []string, root, port, repository, deviceType string) (digest string) {
	t.Helper()
	return pushOSImage(t, podman, env, root, port, repository, deviceType, "broken",
		map[string]string{brokenUnit: brokenUnitText},
		after("  add_files:\n", "    - path: /usr/lib/systemd/system/"+brokenUnit+"\n      source_path: ../build/"+brokenUnit+"\n"),
		after("    enabled_services:\n", "      - "+brokenUnit+"\n"))
}

// marked is the edit that has an OS image name itself, as name, in the file
// osMarkerPath, and the file the build takes that from: two images that
// differ in nothing else are still two file systems.
func marked(name string) (files map[string]string, edit manifestEdit) {
	file := osMarker + "-" + name
	return map[string]string{file: name + "\n"},
		after("  add_files:\n", "    - path: "+osMarkerPath+"\n      source_path: ../build/"+file+"\n")
}

// pushHealthyOSImage pushes, as <repository>:<name>, an OS image that is the
// device image with its name in osMarkerPath, and returns its digest.
func pushHealthyOSImage(t *testing.T, podman string, env []string, root, port, repository, deviceType, name string) (digest string) {
	t.Helper()
	files, edit := marked(name)
	return pushOSImage(t, podman, env, root, port, repository, deviceType, name, files, edit)
}

// pushUnhealthyOSImage pushes, as <repository>:<name>, an OS image that is
// the device image with its name in osMarkerPath and with a health check of
// ticker, the app that comes with the image, that always fails, and returns
// its digest. The image boots, and QM and the app agent run in it.
func pushUnhealthyOSImage(t *testing.T, podman string, env []string, root, port, repository, deviceType, name string) (digest string) {
	t.Helper()
	unit, err := os.ReadFile(filepath.Join(root, "device/units/ticker.container"))
	if err != nil {
		t.Fatal(err)
	}
	const check = "HealthCmd=ticker health\n"
	if strings.Count(string(unit), check) != 1 {
		t.Fatalf("ticker's unit holds no line %q to replace", check)
	}
	files, edit := marked(name)
	files[unhealthyUnit] = strings.Replace(string(unit), check, "HealthCmd=/usr/bin/false\n", 1)
	return pushOSImage(t, podman, env, root, port, repository, deviceType, name, files, edit,
		manifestEdit{tickerUnitSource, "source_path: ../build/" + unhealthyUnit + "\n"})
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

// trustRegistry tells the host of the device d that the registry of the test
// speaks no TLS, which the host's bootc and skopeo take only from a registry
// they were told to. The host's /etc is the image's again after every boot,
// so this holds until the device reboots.
func trustRegistry(t *testing.T, d listedDevice, port string) {
	t.Helper()
	onHost(t, d, fmt.Sprintf("mkdir -p /etc/containers/registries.conf.d && printf '[[registry]]\\nlocation = \"%s:%s\"\\ninsecure = true\\n' >/etc/containers/registries.conf.d/50-fleet-e2e.conf",
		deviceHost, port))
}

// hostAgentEvents are the events the host agent of the device d logged in
// one boot of its host, in their order: boot 0 is the one that runs, -1 the
// one before it.
func hostAgentEvents(t *testing.T, d listedDevice, boot int) []string {
	t.Helper()
	var events []string
	for _, line := range strings.Split(onHost(t, d, fmt.Sprintf("journalctl -b %d --no-pager -o cat -u host-agent", boot)), "\n") {
		var logged struct {
			Event string `json:"event"`
		}
		if json.Unmarshal([]byte(line), &logged) == nil && logged.Event != "" {
			events = append(events, logged.Event)
		}
	}
	return events
}

// occurrences is how often event is among events.
func occurrences(events []string, event string) int {
	n := 0
	for _, e := range events {
		if e == event {
			n++
		}
	}
	return n
}

// slot is the digest of image, "" for a slot that holds none.
func slot(image *osImage) string {
	if image == nil {
		return ""
	}
	return image.Digest
}

// setOSAndWait has the operator set release for the fleet and wait for its
// one member, the device d, to rest, and returns the device as the fleet
// service then shows it. A wait that does not print that device alone, done
// and Online with its OS update Updated, fails the test.
func (o operator) setOSAndWait(t *testing.T, root, release string, d listedDevice) osDevice {
	t.Helper()
	var printed struct {
		Devices []struct {
			DID     string `json:"did"`
			State   string `json:"state"`
			Done    bool   `json:"done"`
			Updates []struct {
				Target string  `json:"target"`
				State  string  `json:"state"`
				Reason *string `json:"reason"`
			} `json:"updates"`
		} `json:"devices"`
	}
	set := time.Now()
	out := o.Run(t, (osUpdateWait+60)*time.Second, "",
		"fleet", "set", appsFleet, "--release", release, "--wait", strconv.Itoa(osUpdateWait))
	testutil.DecodeOneJSON(t, out, &printed)
	ok := len(printed.Devices) == 1 && printed.Devices[0].DID == *d.DID && printed.Devices[0].Done && printed.Devices[0].State == "online" &&
		len(printed.Devices[0].Updates) == 1 && printed.Devices[0].Updates[0].Target == "os" && printed.Devices[0].Updates[0].State == "updated"
	if !ok {
		logAgentJournals(t, []listedDevice{d}, 40)
		logHost(t, root, d)
		t.Fatalf("device %d: %s after it began, fleet set --release %s --wait %d printed the devices %+v, want %s alone, Online and done with its OS Updated",
			d.Index, time.Since(set).Round(time.Second), release, osUpdateWait, printed.Devices, *d.DID)
	}
	t.Logf("device %d: fleet set --release %s --wait returned with the OS Updated after %s", d.Index, release, time.Since(set).Round(time.Second))
	return o.showOS(t, *d.DID)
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
	trustRegistry(t, d, port)
	first := bootedDigest(t, d)
	if !registryDigestPattern.MatchString(first) || first == broken {
		t.Fatalf("device %d: its bootc names the booted image %q, want a sha256 digest other than the second image's, %s", d.Index, first, broken)
	}
	op.Run(t, deviceMakeTimeout, "", "enrollment", "approve", *d.DID)

	// The device connects and reports the image it booted, with no OS update.
	approved := time.Now()
	for {
		shown := op.showOS(t, *d.DID)
		if shown.State == "online" && shown.booted() == first {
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
		if shown.State == "online" && u != nil && u.OSUpdate != nil && u.OSUpdate.State == "rolled-back" {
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

func TestADeviceUpdatesToAHealthyOSImageReturnsToItsFirstOnRequestAndLeavesOneWhoseAppIsNotHealthy(t *testing.T) {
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

	// The device image, and two more OS images of the same device type in a
	// registry the device reaches: one that differs in a file alone, and one
	// whose ticker is never healthy.
	buildDeviceImage(t, env, root, deviceType)
	port := startRegistry(t, podman, env)
	repository := "e2e/" + deviceType + "-os"
	second := pushHealthyOSImage(t, podman, env, root, port, repository, deviceType, "second")
	unhealthy := pushUnhealthyOSImage(t, podman, env, root, port, repository, deviceType, "unhealthy")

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
	trustRegistry(t, d, port)
	first := bootedDigest(t, d)
	if !registryDigestPattern.MatchString(first) || first == second || first == unhealthy || second == unhealthy {
		t.Fatalf("device %d: its bootc names the booted image %q, and the registry holds %s and %s, want three different sha256 digests", d.Index, first, second, unhealthy)
	}
	bootID := func() string { return onHost(t, d, "cat /proc/sys/kernel/random/boot_id") }
	marker := func() string {
		out, _, err := onDevice(d.SSHPort, "cat "+osMarkerPath+" 2>/dev/null")
		if err != nil {
			t.Fatalf("device %d: %s could not be read: %v", d.Index, osMarkerPath, err)
		}
		return strings.TrimSpace(out)
	}
	firstBoot := bootID()
	op.Run(t, deviceMakeTimeout, "", "enrollment", "approve", *d.DID)

	// The device connects and reports the image it booted, with no OS update.
	approved := time.Now()
	for {
		shown := op.showOS(t, *d.DID)
		if shown.State == "online" && shown.booted() == first {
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

	// The operator switches metrics on before the first update, and the
	// device records for 30 s: the recording in QM is to outlive the
	// updates and the return.
	waitForMetrics(t, op, *d.DID, collectionEntry("active", convertedInterval, nil),
		"enable", *d.DID, "--interval", strconv.Itoa(convertedInterval))
	time.Sleep(35 * time.Second)
	recorded, writing := listArchives(t, inTheQM, d)

	osRelease := func(name, digest string) {
		t.Helper()
		op.Create(t, "release", map[string]any{"name": name, "device_type": deviceType, "os_image_digest": digest, "apps": []map[string]any{}})
	}
	// onImage asserts what the fleet service shows and what the host itself
	// says once the device rests on the image of digest, which names itself
	// as name, after an update that ended Updated: the image from before is
	// the rollback, the host is in another boot than lastBoot, and its host
	// agent checked the image in this boot and found it good.
	onImage := func(shown osDevice, release, digest, name, before, lastBoot string) (boot string) {
		t.Helper()
		a := shown.Actual
		if a == nil || a.OSUpdate == nil || a.OSUpdate.State != "updated" || text(a.OSUpdate.Digest) != digest ||
			shown.booted() != digest || slot(a.OS.Rollback) != before || a.OS.Staged != nil {
			logHost(t, root, d)
			t.Fatalf("device %d: after the release %s, fleetctl device show prints the OS update %s with the booted image %q, the rollback %q and the staged %+v, want Updated of %s with it booted, %s as the rollback and nothing staged",
				d.Index, release, shown.update(), shown.booted(), slot(a.OS.Rollback), a.OS.Staged, digest, before)
		}
		if now := bootedDigest(t, d); now != digest {
			t.Errorf("device %d: after the release %s its bootc names the booted image %s, want %s", d.Index, release, now, digest)
		}
		if got := marker(); got != name {
			t.Errorf("device %d: after the release %s the host's %s holds %q, want %q", d.Index, release, osMarkerPath, got, name)
		}
		boot = bootID()
		if boot == lastBoot || boot == "" {
			t.Errorf("device %d: after the release %s the id of the host's boot is %q, as before it, %q: want another", d.Index, release, boot, lastBoot)
		}
		events := hostAgentEvents(t, d, 0)
		if occurrences(events, "post-boot-check") != 1 || occurrences(events, "updated") != 1 {
			t.Errorf("device %d: after the release %s the host agent logged the events %v in this boot, want one post-boot-check and one updated", d.Index, release, events)
		}
		if state, _, _ := onDevice(d.SSHPort, "cat /var/lib/host-agent/os-update.json"); strings.Contains(state, "sha256:") {
			t.Errorf("device %d: after the release %s the host agent's state file still names an image: %s", d.Index, release, strings.TrimSpace(state))
		}
		return boot
	}

	// A release with the second image: the device pulls it, reboots into it,
	// its host agent finds QM, the app agent and ticker as they should be, and
	// the operator's wait sees it Updated.
	osRelease("second", second)
	shown := op.setOSAndWait(t, root, "second", d)
	secondBoot := onImage(shown, "second", second, "second", first, firstBoot)
	if events := hostAgentEvents(t, d, -1); occurrences(events, "staged") != 1 || occurrences(events, "activating") != 1 || occurrences(events, "rebooting") != 1 {
		t.Errorf("device %d: before its reboot into the second image the host agent logged the events %v, want one staged, one activating and one rebooting", d.Index, events)
	}
	keepsTheRecording(t, op, d, "on the second image", recorded, writing)

	// A release that names the first image again. That image is in no
	// registry, and since the reboot the host takes none without TLS: it can
	// only come from the host's rollback slot.
	osRelease("first", first)
	shown = op.setOSAndWait(t, root, "first", d)
	thirdBoot := onImage(shown, "first", first, "", second, secondBoot)
	if events := hostAgentEvents(t, d, -1); occurrences(events, "rollback-queued") != 1 || occurrences(events, "staging") != 0 ||
		occurrences(events, "activating") != 1 || occurrences(events, "rebooting") != 1 {
		t.Errorf("device %d: before its reboot back into the first image the host agent logged the events %v, want one rollback-queued, one activating, one rebooting and no staging", d.Index, events)
	}
	keepsTheRecording(t, op, d, "back on the first image", recorded, writing)

	// A release whose image boots with ticker not healthy. Nobody helps from
	// here on: the host agent gives the image its time, queues the image
	// from before, reboots, and finds itself there.
	trustRegistry(t, d, port)
	osRelease("unhealthy", unhealthy)
	op.Run(t, deviceMakeTimeout, "", "fleet", "set", appsFleet, "--release", "unhealthy")
	set := time.Now()
	sawActivating := false
	for {
		shown := op.showOS(t, *d.DID)
		u := osDevice{}.Actual
		if shown.Actual != nil {
			u = shown.Actual
		}
		if u != nil && u.OSUpdate != nil && text(u.OSUpdate.Digest) == unhealthy {
			if u.OSUpdate.State == "activating" && shown.booted() == unhealthy && !sawActivating {
				sawActivating = true
				t.Logf("device %d: %s after the release was set, its inventory names the image booted and the OS update %s", d.Index, time.Since(set).Round(time.Second), shown.update())
			}
			if u.OSUpdate.State == "updated" || u.OSUpdate.State == "failed" {
				logAgentJournals(t, devices[:1], 40)
				logHost(t, root, d)
				t.Fatalf("device %d: %s after the release was set, its inventory names the OS update %s with the booted image %q, want it RolledBack for health-check-failed",
					d.Index, time.Since(set).Round(time.Second), shown.update(), shown.booted())
			}
		}
		if shown.State == "online" && u != nil && u.OSUpdate != nil && u.OSUpdate.State == "rolled-back" {
			if text(u.OSUpdate.Reason) != "health-check-failed" || text(u.OSUpdate.Digest) != unhealthy || shown.booted() != first ||
				!contains(u.OSUpdate.FailedChecks, "app-unhealthy:ticker") {
				logHost(t, root, d)
				t.Fatalf("device %d: its inventory names the OS update %s with the failed checks %v and the booted image %q, want RolledBack for health-check-failed of %s, with app-unhealthy:ticker among the checks and the first image, %s, booted",
					d.Index, shown.update(), u.OSUpdate.FailedChecks, shown.booted(), unhealthy, first)
			}
			t.Logf("device %d: %s after the release was set, its inventory names the OS update %s for %v with its first image booted",
				d.Index, time.Since(set).Round(time.Second), shown.update(), u.OSUpdate.FailedChecks)
			break
		}
		if time.Since(set) > failedCheckTimeout {
			logAgentJournals(t, devices[:1], 40)
			logHost(t, root, d)
			t.Fatalf("device %d: %s after its fleet was given a release whose OS image boots with ticker not healthy, the fleet service shows it as %s with the OS update %s and the booted image %q, want Online, RolledBack for health-check-failed, with %s booted",
				d.Index, failedCheckTimeout, shown.State, shown.update(), shown.booted(), first)
		}
		time.Sleep(10 * time.Second)
	}

	// The host itself runs its first image, in a boot after the one of the
	// image it left, and it was its host agent that left it, with one `bootc
	// rollback`, after the check.
	if now := bootedDigest(t, d); now != first {
		t.Errorf("device %d: its bootc names the booted image %s after the return, want the first image, %s", d.Index, now, first)
	}
	if got := marker(); got != "" {
		t.Errorf("device %d: after the return the host's %s holds %q, want no such file", d.Index, osMarkerPath, got)
	}
	if boot := bootID(); boot == thirdBoot {
		t.Errorf("device %d: after the return the id of the host's boot is still %q", d.Index, boot)
	}
	if state := onHost(t, d, "cat /var/lib/host-agent/os-update.json"); !strings.Contains(state, unhealthy) || !strings.Contains(state, "health-check-failed") {
		t.Errorf("device %d: the host agent's state file is %s, want the image %s recorded as left for health-check-failed", d.Index, state, unhealthy)
	}
	events := hostAgentEvents(t, d, -1)
	if occurrences(events, "post-boot-check") != 1 || occurrences(events, "post-boot-check-failed") != 1 || occurrences(events, "rolled-back") != 1 ||
		occurrences(events, "rollback-failed") != 0 || occurrences(events, "updated") != 0 {
		t.Errorf("device %d: in the boot of the image it left the host agent logged the events %v, want one post-boot-check, one post-boot-check-failed and one rolled-back, and neither rollback-failed nor updated", d.Index, events)
	}
	if !sawActivating {
		t.Logf("device %d: no inventory named the image booted with its OS update Activating", d.Index)
	}
	logHost(t, root, d)
}
