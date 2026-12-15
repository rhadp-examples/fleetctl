//go:build booted

// The checks of a booted device are unlinked: they drove devkit, which is
// gone, and the demo workload, which is no longer built
// (docs/adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md).
// They build only with -tags booted, and they move to the repository of
// examples with ticker.

package e2e_test

// The features of booted devices: `make e2e-device DEVICE_TYPE=<type>` boots
// two devices from the image of that device type, whose release lists the
// demo's feature, and has the operator grant and revoke the devices'
// entitlements to it. The app agent of each installs the feature with QM's
// own podman and systemd, which start and stop it as the device's signal
// says: `device-state set`, run on the host.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/testutil"
)

const (
	// demoFeature is the feature of the demo, and demoSignal the signal
	// its release names for it.
	demoFeature = "ticker-ondemand"
	demoSignal  = "accessory=connected"
	// demoSignalOff is the same signal with another value.
	demoSignalOff = "accessory=disconnected"

	// stageTimeout is how long a device has to pull a feature it was
	// granted, to put it in place and to say so.
	stageTimeout = 3 * time.Minute
	// switchTimeout is how long a device has to start or stop a feature
	// after its signal changed, and reportTimeout to say so after that.
	switchTimeout = 30 * time.Second
	reportTimeout = 60 * time.Second
	// removeTimeout is how long a device has to remove a feature whose
	// entitlement was revoked.
	removeTimeout = 2 * time.Minute
)

// bootedFeature is a feature of a device's inventory as `fleetctl device
// show` prints it.
type bootedFeature struct {
	Name      string  `json:"name"`
	State     string  `json:"state"`
	Reason    *string `json:"reason"`
	Signal    *string `json:"signal"`
	Revision  *string `json:"revision"`
	UnitState string  `json:"unit_state"`
}

// showFeature returns the feature name of the last inventory of the device
// did, and whether the inventory lists it.
func (o operator) showFeature(t *testing.T, did, name string) (bootedFeature, bool) {
	t.Helper()
	var shown struct {
		Actual *struct {
			Features []bootedFeature `json:"features"`
		} `json:"actual"`
	}
	testutil.DecodeOneJSON(t, o.Run(t, deviceMakeTimeout, "", "device", "show", did), &shown)
	if shown.Actual != nil {
		for _, feature := range shown.Actual.Features {
			if feature.Name == name {
				return feature, true
			}
		}
	}
	return bootedFeature{}, false
}

// awaitOn returns how long it took until pending answered "" for each of the
// devices, asked every 2 s; a device for which it still names something
// after limit fails the test with what it named.
func awaitOn(t *testing.T, devices []listedDevice, limit time.Duration, what string, pending func(d listedDevice) string) time.Duration {
	t.Helper()
	began := time.Now()
	for _, d := range devices {
		for {
			missing := pending(d)
			if missing == "" {
				break
			}
			if time.Since(began) > limit {
				logAgentJournals(t, devices, 40)
				t.Fatalf("device %d: %s after %s: %s", d.Index, limit, what, missing)
			}
			time.Sleep(2 * time.Second)
		}
	}
	return time.Since(began).Round(time.Second)
}

// featureUnit is what QM's systemd answers for the unit of the feature name
// on the device d, its load state and its active state ("loaded inactive"),
// and featureContainer the status of QM's container of that name, "none"
// when QM's Podman has no such container.
func featureUnit(t *testing.T, d listedDevice, name string) string {
	t.Helper()
	unit := name + ".service"
	return strings.Join(strings.Fields(inQM(t, d,
		"systemctl show "+unit+" --property=LoadState --value; systemctl show "+unit+" --property=ActiveState --value")), " ")
}

func featureContainer(t *testing.T, d listedDevice, name string) string {
	t.Helper()
	return inQM(t, d, "podman container inspect --format '{{.State.Status}}' "+name+" 2>/dev/null || echo none")
}

func TestAnEntitledFeatureIsStagedOnBootedDevicesRunsWhileTheirSignalIsOnAndIsGoneAfterTheRevoke(t *testing.T) {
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

	// The feature is ticker under another name, from an image of the test's
	// registry. QM's containers share QM's network, so it answers its
	// health check on another port than ticker.
	buildDeviceImage(t, env, root, deviceType)
	port := startRegistry(t, podman, env)
	image, digest := pushAppImage(t, podman, env, port, "e2e/"+demoFeature, "demand", `["/usr/bin/ticker", "health"]`)

	stateDir, token := startFleetService(t, env, fleetd)
	op := operator{fleetctl: fleetctl, stateDir: stateDir, token: token}
	op.Create(t, "device-type", map[string]any{
		"name": deviceType, "os_image_repository": "ghcr.io/ns/" + deviceType + "-os", "architecture": arch,
	})
	op.Create(t, "release", map[string]any{
		"name": "r0", "device_type": deviceType, "os_image_digest": "sha256:" + strings.Repeat("a", 64),
		"apps": []map[string]any{
			tickerWith("zero"),
			{
				"name": demoFeature, "class": "feature-on-demand", "activation": "restart", "image": image, "signal": demoSignal,
				"config_files": []map[string]any{{
					"path":    "/etc/ticker/config.toml",
					"content": "name = \"" + demoFeature + "\"\nmessage = \"on demand\"\nhealth_listen = \"127.0.0.1:8082\"\n",
				}},
			},
		},
	})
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

	// Each device applies the fleet's release. Nobody added the feature and
	// no device is entitled to it: nothing of it is brought to a device.
	took := awaitOn(t, devices, firstReportTimeout, "it was approved", func(d listedDevice) string {
		shown := op.Show(t, *d.DID)
		if shown.State == "online" && shown.Desired != nil && shown.Actual != nil &&
			shown.Actual.DesiredChange == shown.Desired.Change && shown.App("ticker").state() == "updated" {
			return ""
		}
		return fmt.Sprintf("the fleet service shows it as %s with the apps %+v, want Online with ticker Updated", shown.State, shown.Actual)
	})
	t.Logf("both devices showed ticker Updated at r0 %s after they were approved", took)
	for _, d := range devices {
		if listed, ok := op.showFeature(t, *d.DID, demoFeature); ok {
			t.Errorf("device %d: before the grant fleetctl device show prints the feature as %+v, want no entry", d.Index, listed)
		}
		if unit, container := featureUnit(t, d, demoFeature), featureContainer(t, d, demoFeature); unit != "not-found inactive" || container != "none" {
			t.Errorf("device %d: before the grant QM's systemd answers %q for the feature's unit and its container is %q, want \"not-found inactive\" and none",
				d.Index, unit, container)
		}
	}

	// The operator grants the feature: each device pulls its image and
	// writes its unit, which QM's systemd reads and does not start.
	for _, d := range devices {
		op.Run(t, deviceMakeTimeout, "", "entitlement", "grant", *d.DID, demoFeature)
	}
	took = awaitOn(t, devices, stageTimeout, "the grant", func(d listedDevice) string {
		if listed, ok := op.showFeature(t, *d.DID, demoFeature); !ok || listed.State != "staged" {
			return fmt.Sprintf("fleetctl device show prints the feature as %+v (listed: %v), want Staged", listed, ok)
		}
		return ""
	})
	t.Logf("both devices showed the feature Staged %s after the grant", took)
	for _, d := range devices {
		listed, _ := op.showFeature(t, *d.DID, demoFeature)
		if text(listed.Signal) != demoSignal || listed.Revision == nil || listed.UnitState != "inactive" {
			t.Errorf("device %d: fleetctl device show prints the staged feature as %+v, want the signal %s, a revision and the unit state inactive",
				d.Index, listed, demoSignal)
		}
		if unit, container := featureUnit(t, d, demoFeature), featureContainer(t, d, demoFeature); unit != "loaded inactive" || container != "none" {
			t.Fatalf("device %d: QM's systemd answers %q for the unit of the staged feature and its container is %q, want \"loaded inactive\" and none",
				d.Index, unit, container)
		}
		if held := inQM(t, d, "podman image inspect --format '{{.Digest}}' "+image); held != digest {
			t.Errorf("device %d: QM's Podman holds the feature's image with the digest %q, want %s", d.Index, held, digest)
		}
	}

	// The signal turns on, on the device: QM's systemd starts the feature's
	// container, and the device says so.
	running := func(d listedDevice) string {
		if unit, container := featureUnit(t, d, demoFeature), featureContainer(t, d, demoFeature); unit != "loaded active" || container != "running" {
			return fmt.Sprintf("QM's systemd answers %q for the feature's unit and its container is %q, want \"loaded active\" and running", unit, container)
		}
		return ""
	}
	active := func(d listedDevice) string {
		if listed, _ := op.showFeature(t, *d.DID, demoFeature); listed.State != "active" || listed.UnitState != "active" {
			return fmt.Sprintf("fleetctl device show prints the feature as %+v, want Active with the unit state active", listed)
		}
		return ""
	}
	for _, d := range devices {
		onHost(t, d, "device-state set "+demoSignal)
	}
	took = awaitOn(t, devices, switchTimeout, "device-state set "+demoSignal, running)
	t.Logf("the feature's container ran on both devices %s after device-state set %s", took, demoSignal)
	awaitOn(t, devices, reportTimeout, "the feature was started", active)
	for _, d := range devices {
		if held := inQM(t, d, "podman container inspect --format '{{.ImageDigest}}' "+demoFeature); held != digest {
			t.Errorf("device %d: the feature's container runs the image %q, want %s", d.Index, held, digest)
		}
		if line := inQM(t, d, "podman logs --tail 1 "+demoFeature); line != demoFeature+": on demand" {
			t.Errorf("device %d: the last line of the feature is %q, want %q", d.Index, line, demoFeature+": on demand")
		}
	}

	// The signal turns off: the feature stops and stays installed.
	for _, d := range devices {
		onHost(t, d, "device-state set "+demoSignalOff)
	}
	took = awaitOn(t, devices, switchTimeout, "device-state set "+demoSignalOff, func(d listedDevice) string {
		if unit, container := featureUnit(t, d, demoFeature), featureContainer(t, d, demoFeature); unit != "loaded inactive" || container == "running" {
			return fmt.Sprintf("QM's systemd answers %q for the feature's unit and its container is %q, want \"loaded inactive\" and no running container", unit, container)
		}
		return ""
	})
	t.Logf("the feature's container was stopped on both devices %s after device-state set %s", took, demoSignalOff)
	awaitOn(t, devices, reportTimeout, "the feature was stopped", func(d listedDevice) string {
		if listed, _ := op.showFeature(t, *d.DID, demoFeature); listed.State != "staged" || listed.UnitState != "inactive" {
			return fmt.Sprintf("fleetctl device show prints the feature as %+v, want Staged with the unit state inactive", listed)
		}
		return ""
	})

	// It runs again when the signal turns on again, and the operator revokes
	// the entitlement while it runs: nothing of the feature stays on a
	// device. The signal is still on and the release still lists the
	// feature, so a device may list it as one it is not entitled to.
	for _, d := range devices {
		onHost(t, d, "device-state set "+demoSignal)
	}
	awaitOn(t, devices, switchTimeout, "device-state set "+demoSignal+" for the second time", running)
	awaitOn(t, devices, reportTimeout, "the feature was started for the second time", active)
	for _, d := range devices {
		op.Run(t, deviceMakeTimeout, "", "entitlement", "revoke", *d.DID, demoFeature)
	}
	took = awaitOn(t, devices, removeTimeout, "the revoke", func(d listedDevice) string {
		if listed, ok := op.showFeature(t, *d.DID, demoFeature); ok && (listed.State != "not-entitled" || listed.Revision != nil || listed.UnitState != "") {
			return fmt.Sprintf("fleetctl device show prints the feature as %+v, want no installed feature", listed)
		}
		if unit, container := featureUnit(t, d, demoFeature), featureContainer(t, d, demoFeature); unit != "not-found inactive" || container != "none" {
			return fmt.Sprintf("QM's systemd answers %q for the feature's unit and its container is %q, want \"not-found inactive\" and none", unit, container)
		}
		return ""
	})
	t.Logf("nothing of the feature was left on both devices %s after the revoke", took)
	for _, d := range devices {
		if left := inQM(t, d, "podman image exists "+image+" && echo held || echo none"); left != "none" {
			t.Errorf("device %d: QM's Podman still holds the feature's image %s after the revoke", d.Index, image)
		}
		if left := inQM(t, d, "podman volume exists "+demoFeature+"-data && echo held || echo none"); left != "none" {
			t.Errorf("device %d: QM's Podman still holds the volume %s-data after the revoke", d.Index, demoFeature)
		}
		if left := inQM(t, d, "test -e /etc/containers/systemd/"+demoFeature+".container && echo held || echo none"); left != "none" {
			t.Errorf("device %d: the unit file of the feature is still in QM after the revoke", d.Index)
		}
		if ticker := featureContainer(t, d, "ticker"); ticker != "running" {
			t.Errorf("device %d: ticker's container is %q after the feature was removed, want running", d.Index, ticker)
		}
	}
}
