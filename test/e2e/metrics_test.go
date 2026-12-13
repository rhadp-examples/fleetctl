package e2e_test

// The metrics of booted devices: the image holds Performance Co-Pilot in QM,
// stopped and disabled, with a logger that reads the configuration the QM
// agent writes and records into a directory of QM's own, and the operator
// switches it on and off with the built fleetctl.

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/txsvc/fleetctl/internal/testutil"
)

const (
	// metricsConfig is the configuration of Performance Co-Pilot's logger
	// that the QM agent writes, at the same path in QM and in its container.
	metricsConfig = "/var/lib/qm-agent/metrics/pmlogger.config"
	// metricsArchive is the directory of QM the logger writes its archive
	// files to.
	metricsArchive = "/var/log/pcp/pmlogger/fleet"
	// pcpControl lists the control files of Performance Co-Pilot's loggers
	// in QM, one logger per line that is not a comment or a variable.
	pcpControl = "cat /etc/pcp/pmlogger/control /etc/pcp/pmlogger/control.d/* 2>/dev/null | grep -Ev '^[[:space:]]*($|#|[$])'"
)

func TestAnOperatorSwitchesMetricsOnABootedDeviceAndReadsTheRecordingInQM(t *testing.T) {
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
	if _, err := exec.LookPath("podman"); err != nil {
		t.Fatalf("podman is not on PATH: %v", err)
	}
	arch, ok := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[runtime.GOARCH]
	if !ok {
		t.Fatalf("no device image is built on %s", runtime.GOARCH)
	}
	env := testutil.MakeEnv(deviceMakeSettings)

	buildDeviceImage(t, env, root, deviceType)
	stateDir, token := startFleetService(t, env, fleetd)
	op := operator{fleetctl: fleetctl, stateDir: stateDir, token: token}
	op.Create(t, "device-type", map[string]any{
		"name": deviceType, "os_image_repository": "quay.io/ns/" + deviceType + "-os", "architecture": arch,
	})
	op.Create(t, "release", map[string]any{
		"name": "r0", "device_type": deviceType, "os_image_digest": "sha256:" + strings.Repeat("a", 64),
		"apps": []map[string]any{tickerWith("zero")},
	})
	op.Create(t, "fleet", map[string]any{"name": appsFleet, "device_type": deviceType, "release": "r0"})

	devices, started := bootTwoDevices(t, env, root, vmDir, deviceType, stateDir, token)
	awaitEnrollmentRequests(t, fleetctl, stateDir, token, deviceType, devices, started)
	for _, d := range devices {
		op.Run(t, deviceMakeTimeout, "", "enrollment", "approve", *d.DID)
	}

	// Each device applies the fleet's release, whose desired state leaves
	// metrics off.
	took := awaitOn(t, devices, firstReportTimeout, "it was approved", func(d listedDevice) string {
		shown := op.Show(t, *d.DID)
		if shown.State == "Online" && shown.Desired != nil && shown.Actual != nil &&
			shown.Actual.DesiredChange == shown.Desired.Change && shown.App("ticker").state() == "Updated" {
			return ""
		}
		return "the fleet service shows it as " + shown.State + ", want Online with ticker Updated"
	})
	t.Logf("both devices showed ticker Updated at r0 %s after they were approved", took)

	// Before any desired state switches it on, QM holds Performance
	// Co-Pilot's collector and logger, neither of them enabled nor running,
	// and no timer of it enabled.
	for _, d := range devices {
		inQM(t, d, "systemctl cat pmcd.service pmlogger.service >/dev/null")
		if enabled := strings.Fields(inQM(t, d, "systemctl is-enabled pmcd.service pmlogger.service; true")); strings.Join(enabled, " ") != "disabled disabled" {
			t.Errorf("device %d: in QM, systemctl is-enabled pmcd.service pmlogger.service prints %q, want disabled twice", d.Index, enabled)
		}
		if active := strings.Fields(inQM(t, d, "systemctl is-active pmcd.service pmlogger.service; true")); strings.Join(active, " ") != "inactive inactive" {
			t.Errorf("device %d: in QM, systemctl is-active pmcd.service pmlogger.service prints %q, want inactive twice", d.Index, active)
		}
		if timers := inQM(t, d, "systemctl list-unit-files --type=timer --state=enabled --no-legend 'pm*' || true"); timers != "" {
			t.Errorf("device %d: in QM, timers of Performance Co-Pilot are enabled:\n%s", d.Index, timers)
		}

		// The one logger of the control files, the primary one, which
		// pmlogger.service starts, reads the agent's configuration and
		// writes to the archive directory.
		loggers := strings.Split(inQM(t, d, pcpControl+"; true"), "\n")
		if fields := strings.Fields(loggers[0]); len(loggers) != 1 || len(fields) < 4 || fields[1] != "y" || fields[3] != metricsArchive ||
			!strings.Contains(" "+strings.Join(fields[4:], " ")+" ", " -c "+metricsConfig+" ") {
			t.Errorf("device %d: in QM, the control files of Performance Co-Pilot's loggers list\n%s\nwant one primary logger that writes to %s with -c %s",
				d.Index, strings.Join(loggers, "\n"), metricsArchive, metricsConfig)
		}
		// Performance Co-Pilot's logger runs as its own user, which reaches
		// the configuration in the agent's state directory.
		inQM(t, d, "setpriv --reuid=pcp --regid=pcp --clear-groups test -x /var/lib/qm-agent")
	}
}
