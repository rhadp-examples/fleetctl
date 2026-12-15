//go:build booted

// The checks of a booted device are unlinked: they drove devkit, which is
// gone, and the demo workload, which is no longer built
// (docs/adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md).
// They build only with -tags booted, and they move to the repository of
// examples with ticker.

package e2e_test

// The apps of booted devices: `make e2e-device DEVICE_TYPE=<type>` boots two
// devices from the image of that device type and has the operator give them
// releases, which the app agent of each applies with QM's own podman and
// systemd. The images of the releases are built here from ticker's and
// pushed to a registry of the test's own, a container of this machine's
// Podman that a QEMU device reaches at the address of its host.

import (
	"encoding/base64"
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
	// registryImage is the registry the test runs.
	registryImage = "docker.io/library/registry:2"
	// deviceHost is the address at which a QEMU device finds this machine.
	deviceHost = "10.0.2.2"
	// appsFleet is the fleet the booted devices are members of.
	appsFleet = "e2e"
	// extraApp is the independent app the releases bring to the devices.
	extraApp = "clock"

	// firstReportTimeout is how long an approved device has to learn its
	// outcome, connect and report its first desired state as applied.
	firstReportTimeout = 4 * time.Minute
	// updateWait is how long `fleet set --wait` has, in seconds, for a
	// release whose image is pulled and healthy.
	updateWait = 300
	// rollbackWait is the same for a release whose image is not healthy: the
	// agent gives it its health timeout of 120 s before it goes back.
	rollbackWait = 480
)

// operator runs the built fleetctl against the local fleet service with the
// admin's token.
type operator struct {
	fleetctl, stateDir, token string
}

// Run returns what fleetctl printed for args, with stdin when it is not
// empty; an exit code other than 0 fails the test.
func (o operator) Run(t *testing.T, timeout time.Duration, stdin string, args ...string) string {
	t.Helper()
	args = append(args, "--endpoint-url", "https://localhost:8443",
		"--ca-file", filepath.Join(o.stateDir, "ca.crt"), "--api-key", o.token)
	stdout, stderr, exit := testutil.Run(t, o.fleetctl, testutil.FleetctlEnv(t.TempDir()), strings.NewReader(stdin), timeout, args...)
	if exit != 0 {
		t.Fatalf("fleetctl %s: exit %d: %s", strings.Join(args[:len(args)-6], " "), exit, stderr)
	}
	return stdout
}

// Create has the operator create an object of kind from its JSON.
func (o operator) Create(t *testing.T, kind string, object map[string]any) {
	t.Helper()
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatalf("encode the %s: %v", kind, err)
	}
	o.Run(t, deviceMakeTimeout, string(raw), kind, "create", "-")
}

// bootedApp is an app of a device's inventory as `fleetctl device show`
// prints it.
type bootedApp struct {
	Name          string  `json:"name"`
	Class         string  `json:"class"`
	Revision      *string `json:"revision"`
	ImageDigest   *string `json:"image_digest"`
	ImageRevision *string `json:"image_revision"`
	UnitState     string  `json:"unit_state"`
	Health        string  `json:"health"`
	Update        *struct {
		State          string  `json:"state"`
		Reason         *string `json:"reason"`
		Revision       *string `json:"revision"`
		FailedRevision *string `json:"failed_revision"`
	} `json:"update"`
}

// state is the state of the app's update, "" for an app without one.
func (a bootedApp) state() string {
	if a.Update == nil {
		return ""
	}
	return a.Update.State
}

// bootedDevice is a device as `fleetctl device show` prints it.
type bootedDevice struct {
	State   string `json:"state"`
	Desired *struct {
		Change int64 `json:"change"`
	} `json:"desired"`
	Actual *struct {
		DesiredChange int64       `json:"desired_change"`
		Apps          []bootedApp `json:"apps"`
	} `json:"actual"`
}

// App returns the app name of the device's last inventory; one the
// inventory does not list has no name.
func (d bootedDevice) App(name string) bootedApp {
	if d.Actual != nil {
		for _, app := range d.Actual.Apps {
			if app.Name == name {
				return app
			}
		}
	}
	return bootedApp{}
}

// Show returns the device did as the fleet service holds it.
func (o operator) Show(t *testing.T, did string) bootedDevice {
	t.Helper()
	var shown bootedDevice
	testutil.DecodeOneJSON(t, o.Run(t, deviceMakeTimeout, "", "device", "show", did), &shown)
	return shown
}

// SetAndWait has the operator set release for the fleet and wait up to
// seconds for its members to rest, and returns the updates the wait printed
// for each of the devices, each app's state by its name, without the one of
// the OS image. A wait that prints
// a member that is not done fails the test.
func (o operator) SetAndWait(t *testing.T, release string, seconds int, devices []listedDevice) map[string]map[string]string {
	t.Helper()
	var printed struct {
		Devices []struct {
			DID     string `json:"did"`
			State   string `json:"state"`
			Done    bool   `json:"done"`
			Updates []struct {
				Target string `json:"target"`
				State  string `json:"state"`
			} `json:"updates"`
		} `json:"devices"`
	}
	out := o.Run(t, time.Duration(seconds+60)*time.Second, "",
		"fleet", "set", appsFleet, "--release", release, "--wait", strconv.Itoa(seconds))
	testutil.DecodeOneJSON(t, out, &printed)
	updates := map[string]map[string]string{}
	for _, member := range printed.Devices {
		if !member.Done || member.State != "online" {
			logAgentJournals(t, devices, 40)
			t.Fatalf("fleet set --release %s --wait %d printed the member %+v, want it Online and done", release, seconds, member)
		}
		updates[member.DID] = map[string]string{}
		for _, update := range member.Updates {
			// The releases of these checks name an OS image no registry
			// holds, which a device reports as an update that failed: the
			// checks are about the apps.
			if update.Target == "os" {
				continue
			}
			updates[member.DID][update.Target] = update.State
		}
	}
	return updates
}

// inQM runs script with sh in QM of the device d and returns what it printed;
// a script that does not exit 0 fails the test.
func inQM(t *testing.T, d listedDevice, script string) string {
	t.Helper()
	// The script crosses two shells on its way: it travels as one word.
	command := "qmc exec -- sh -c 'echo " + base64.StdEncoding.EncodeToString([]byte(script)) + " | base64 -d | sh'"
	out, ok, err := onDevice(d.SSHPort, command)
	if err != nil || !ok {
		t.Fatalf("device %d: in QM, `%s` failed (error %v): %s", d.Index, script, err, out)
	}
	return strings.TrimSpace(out)
}

// startRegistry runs a registry as a container of this machine's Podman, on
// a port of its own, until the test ends, and returns the port.
func startRegistry(t *testing.T, podman string, env []string) (port string) {
	t.Helper()
	_, port, _ = strings.Cut(testutil.ClaimPort(t), ":")
	name := "fleet-e2e-registry-" + port
	t.Cleanup(func() {
		testutil.Run(t, podman, env, nil, deviceMakeTimeout, "rm", "--force", "--volumes", name)
	})
	_, stderr, exit := testutil.Run(t, podman, env, nil, imageBuildTimeout,
		"run", "--detach", "--name", name, "--publish", port+":5000", registryImage)
	if exit != 0 {
		t.Fatalf("podman run %s: exit %d: %s", registryImage, exit, lastLines(stderr, 10))
	}
	return port
}

// pushAppImage builds an image of ticker whose health check is the command
// health, a JSON array, with the revision label revision, pushes it to the
// registry on port as <repository>:<revision>, and returns the reference a
// device pulls it by, pinned by the digest the registry reported, and that
// digest.
func pushAppImage(t *testing.T, podman string, env []string, port, repository, revision, health string) (reference, digest string) {
	t.Helper()
	dir := t.TempDir()
	containerfile := "FROM localhost/fleet-ticker:latest\n" +
		"LABEL org.opencontainers.image.revision=" + revision + "\n" +
		"HEALTHCHECK --interval=30s --start-period=5s CMD " + health + "\n"
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte(containerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	local := "localhost:" + port + "/" + repository + ":" + revision
	untagAfter(t, podman, env, local)
	// Only an image in Docker's format holds a health check.
	_, stderr, exit := testutil.Run(t, podman, env, nil, imageBuildTimeout,
		"build", "--pull=never", "--format", "docker", "--tag", local, dir)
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
	return deviceHost + ":" + port + "/" + repository + "@" + digest, digest
}

// tickerWith is ticker as an app of a release, with a config of its own
// whose message is message, read again on SIGHUP.
func tickerWith(message string) map[string]any {
	return map[string]any{
		"name": "ticker", "class": "platform-bound", "activation": "reload",
		"config_files": []map[string]any{{"path": "/etc/ticker/config.toml", "content": "message = \"" + message + "\"\n"}},
	}
}

// extraWith is the independent app of a release, run from image with a
// config whose message is message. QM's containers share QM's network, so
// the app answers its health check on another port than ticker.
func extraWith(image, message string) map[string]any {
	return map[string]any{
		"name": extraApp, "class": "independent", "activation": "restart", "image": image,
		"config_files": []map[string]any{{
			"path":    "/etc/ticker/config.toml",
			"content": "name = \"" + extraApp + "\"\nmessage = \"" + message + "\"\nhealth_listen = \"127.0.0.1:8081\"\n",
		}},
	}
}

// text is what s points to, "<null>" for nil.
func text(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}

func TestAnOperatorAssignsAReleaseWithANewAppImageAndConfigToBootedDevicesAndSeesItUpdatedThenAnUnhealthyOneRolledBack(t *testing.T) {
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

	// The image leaves ticker's image in Podman's storage, which the images
	// of the releases are built from: one that answers its health check, and
	// one whose health check always fails.
	buildDeviceImage(t, env, root, deviceType)
	port := startRegistry(t, podman, env)
	repository := "e2e/" + extraApp
	good, goodDigest := pushAppImage(t, podman, env, port, repository, "good", `["/usr/bin/ticker", "health"]`)
	bad, _ := pushAppImage(t, podman, env, port, repository, "bad", `["/usr/bin/false"]`)

	stateDir, token := startFleetService(t, env, fleetd)
	op := operator{fleetctl: fleetctl, stateDir: stateDir, token: token}
	// The fleet's first release gives ticker a config file already: the
	// first one is shown to the app by a drop-in of its unit, which takes a
	// restart. From then on a change of the file's content is a reload.
	op.Create(t, "device-type", map[string]any{
		"name": deviceType, "os_image_repository": "ghcr.io/ns/" + deviceType + "-os", "architecture": arch,
	})
	release := func(name string, apps ...map[string]any) {
		t.Helper()
		op.Create(t, "release", map[string]any{
			"name": name, "device_type": deviceType, "os_image_digest": "sha256:" + strings.Repeat("a", 64), "apps": apps,
		})
	}
	release("r0", tickerWith("zero"))
	release("r1", tickerWith("one"), extraWith(good, "good"))
	release("r2", tickerWith("one"), extraWith(bad, "bad"))
	op.Create(t, "fleet", map[string]any{"name": appsFleet, "device_type": deviceType, "release": "r0"})

	devices, started := bootTwoDevices(t, env, root, vmDir, deviceType, stateDir, token)
	awaitEnrollmentRequests(t, fleetctl, stateDir, token, deviceType, devices, started)
	for _, d := range devices {
		// The registry of the test speaks no TLS, which QM's Podman takes
		// only from a registry it was told to.
		inQM(t, d, fmt.Sprintf("printf '[[registry]]\\nlocation = \"%s:%s\"\\ninsecure = true\\n' >/etc/containers/registries.conf.d/50-fleet-e2e.conf",
			deviceHost, port))
		op.Run(t, deviceMakeTimeout, "", "enrollment", "approve", *d.DID)
	}

	// Each device learns that it was approved, connects, and brings ticker
	// to the config of the fleet's release.
	approved := time.Now()
	for _, d := range devices {
		for {
			shown := op.Show(t, *d.DID)
			if shown.State == "online" && shown.Desired != nil && shown.Actual != nil &&
				shown.Actual.DesiredChange == shown.Desired.Change && shown.App("ticker").state() == "updated" {
				break
			}
			if failed := shown.App("ticker").state() == "failed"; failed || time.Since(approved) > firstReportTimeout {
				logAgentJournals(t, devices, 40)
				t.Fatalf("device %d: %s after it was approved, the fleet service shows it as %s with the apps %+v, want Online with ticker Updated",
					d.Index, time.Since(approved).Round(time.Second), shown.State, shown.Actual)
			}
			time.Sleep(5 * time.Second)
		}
	}
	t.Logf("both devices showed ticker Updated at r0 %s after they were approved", time.Since(approved).Round(time.Second))
	tickerStarted := map[int]string{}
	for _, d := range devices {
		tickerStarted[d.Index] = inQM(t, d, "systemctl show ticker.service --property=ActiveEnterTimestampMonotonic --value")
	}

	// A release with a new app and another config for ticker: both end
	// Updated on both devices.
	updates := op.SetAndWait(t, "r1", updateWait, devices)
	revisionOne := map[int]string{}
	for _, d := range devices {
		if got := updates[*d.DID]; got["ticker"] != "updated" || got[extraApp] != "updated" || len(got) != 2 {
			logAgentJournals(t, devices, 40)
			t.Fatalf("device %d: fleet set --release r1 --wait printed the updates %v, want ticker and %s Updated", d.Index, got, extraApp)
		}
		extra := op.Show(t, *d.DID).App(extraApp)
		if extra.Class != "independent" || text(extra.ImageDigest) != goodDigest || text(extra.ImageRevision) != "good" ||
			extra.UnitState != "active" || extra.Health != "healthy" || extra.Revision == nil {
			t.Errorf("device %d: fleetctl device show prints %s as %+v, want independent, active and healthy, with the image digest %s and the image revision good",
				d.Index, extraApp, extra, goodDigest)
		}
		revisionOne[d.Index] = text(extra.Revision)

		// QM runs the app from the image of the release, with its config.
		if image := inQM(t, d, "podman container inspect --format '{{.ImageDigest}} {{.State.Status}}' "+extraApp); image != goodDigest+" running" {
			t.Errorf("device %d: QM's container %s has the image digest and the status %q, want %q", d.Index, extraApp, image, goodDigest+" running")
		}
		if line := inQM(t, d, "podman logs --tail 1 "+extraApp); line != extraApp+": good" {
			t.Errorf("device %d: the last line of %s is %q, want %q", d.Index, extraApp, line, extraApp+": good")
		}
		// ticker read its new config without a restart. It writes a line
		// every 10 s, so the new message follows within that.
		deadline := time.Now().Add(30 * time.Second)
		for {
			line := inQM(t, d, "podman logs --tail 1 ticker")
			if line == "ticker: one" {
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("device %d: 30 s after r1 was applied the last line of ticker is %q, want %q", d.Index, line, "ticker: one")
				break
			}
			time.Sleep(2 * time.Second)
		}
		if now := inQM(t, d, "systemctl show ticker.service --property=ActiveEnterTimestampMonotonic --value"); now != tickerStarted[d.Index] {
			t.Errorf("device %d: ticker.service was started again for a change of its config's content (active since %s, before r1 since %s)",
				d.Index, now, tickerStarted[d.Index])
		}
	}

	// A release whose image is not healthy: the app ends RolledBack, and the
	// first revision runs again.
	updates = op.SetAndWait(t, "r2", rollbackWait, devices)
	for _, d := range devices {
		if got := updates[*d.DID]; got["ticker"] != "updated" || got[extraApp] != "rolled-back" || len(got) != 2 {
			logAgentJournals(t, devices, 40)
			t.Fatalf("device %d: fleet set --release r2 --wait printed the updates %v, want ticker Updated and %s RolledBack", d.Index, got, extraApp)
		}
		extra := op.Show(t, *d.DID).App(extraApp)
		if extra.state() != "rolled-back" || text(extra.Update.Reason) != "health-check-failed" ||
			text(extra.Revision) != revisionOne[d.Index] || text(extra.Update.FailedRevision) == revisionOne[d.Index] ||
			extra.Update.FailedRevision == nil || text(extra.ImageDigest) != goodDigest {
			t.Errorf("device %d: fleetctl device show prints %s as %+v with the update %+v, want RolledBack for health-check-failed, at the revision %s with the image digest %s",
				d.Index, extraApp, extra, extra.Update, revisionOne[d.Index], goodDigest)
		}
		if image := inQM(t, d, "podman container inspect --format '{{.ImageDigest}} {{.State.Status}}' "+extraApp); image != goodDigest+" running" {
			t.Errorf("device %d: after the return, QM's container %s has the image digest and the status %q, want %q",
				d.Index, extraApp, image, goodDigest+" running")
		}
	}
}
