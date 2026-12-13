package e2e_test

// The metrics of booted devices: the image holds Performance Co-Pilot in QM,
// stopped and disabled, with a logger that reads the configuration the QM
// agent writes and records into a directory of QM's own, and the operator
// switches it on and off with the built fleetctl.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
	// tickerGroup is the control group of ticker's unit as QM sees it.
	tickerGroup = "/system.slice/ticker.service"
	// metricsWaitTimeout bounds one run of fleetctl that waits up to 120 s.
	metricsWaitTimeout = 150 * time.Second
	// recordedInterval is the interval the test records at, in seconds.
	recordedInterval = 2
)

// recordedSample is one record of an archive that holds a metric: its time
// of day, in seconds, and the instances it holds a value of.
type recordedSample struct {
	at        float64
	instances map[string]bool
}

var (
	// recordLine begins a record in what pmdumplog prints: its time of day
	// and how many metrics it holds.
	recordLine = regexp.MustCompile(`^(\d\d):(\d\d):(\d\d(?:\.\d+)?)\s+\d+ metrics?\s*$`)
	// instanceLine is the value of one instance in what pmdumplog prints.
	instanceLine = regexp.MustCompile(`inst \[\d+ or "([^"]*)"\] value`)
)

// recordedSamples reads what pmdumplog printed of one metric of an archive:
// each record and the instances it holds a value of.
func recordedSamples(dumped string) []recordedSample {
	var samples []recordedSample
	for _, line := range strings.Split(dumped, "\n") {
		if m := recordLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			hours, _ := strconv.Atoi(m[1])
			minutes, _ := strconv.Atoi(m[2])
			seconds, _ := strconv.ParseFloat(m[3], 64)
			samples = append(samples, recordedSample{at: float64(hours*3600+minutes*60) + seconds, instances: map[string]bool{}})
			continue
		}
		if m := instanceLine.FindStringSubmatch(line); m != nil && len(samples) > 0 {
			samples[len(samples)-1].instances[m[1]] = true
		}
	}
	return samples
}

// sampledEvery says why samples do not hold at least ten values of an
// instance that of accepts, the last ten of them seconds apart, or "" when
// they do.
func sampledEvery(samples []recordedSample, seconds float64, of func(instance string) bool) string {
	var times []float64
	for _, sample := range samples {
		for instance := range sample.instances {
			if of(instance) {
				times = append(times, sample.at)
				break
			}
		}
	}
	if len(times) < 10 {
		return fmt.Sprintf("%d samples, want at least 10", len(times))
	}
	last := times[len(times)-10:]
	for i := 1; i < len(last); i++ {
		gap := last[i] - last[i-1]
		if gap < 0 {
			gap += 24 * 3600
		}
		if gap < seconds-0.5 || gap > seconds+0.5 {
			return fmt.Sprintf("samples %.3f s apart, want %v s: %v", gap, seconds, last)
		}
	}
	return ""
}

// instancesOf lists the instances samples hold a value of, for a message.
func instancesOf(samples []recordedSample) []string {
	seen := map[string]bool{}
	var names []string
	for _, sample := range samples {
		for instance := range sample.instances {
			if !seen[instance] {
				seen[instance] = true
				names = append(names, instance)
			}
		}
	}
	return names
}

// qmAsAWhole accepts the instance of QM's own control group, the root of
// the groups QM sees, for a metric per group or per group and device.
func qmAsAWhole(instance string) bool {
	return instance == "/" || strings.HasPrefix(instance, "/::")
}

// ofTicker accepts the instance of the control group of ticker's unit.
func ofTicker(instance string) bool {
	return instance == tickerGroup
}

// anyInstance accepts every instance, as of the interfaces QM sees.
func anyInstance(string) bool { return true }

// waitForMetrics runs `fleetctl device metrics <args> --wait 120` for the
// device did and fails the test unless it prints the device done with the
// entry want.
func waitForMetrics(t *testing.T, op operator, did string, want map[string]any, args ...string) {
	t.Helper()
	command := append(append([]string{"device", "metrics"}, args...), "--wait", "120")
	began := time.Now()
	stdout := op.Run(t, metricsWaitTimeout, "", command...)
	var printed struct {
		Devices []struct {
			DID     string         `json:"did"`
			Done    bool           `json:"done"`
			Metrics map[string]any `json:"metrics"`
		} `json:"devices"`
	}
	testutil.DecodeOneJSON(t, stdout, &printed)
	got, _ := json.Marshal(printed.Devices)
	wanted, _ := json.Marshal([]map[string]any{{"did": did, "done": true, "metrics": want}})
	if string(got) != string(wanted) {
		t.Fatalf("fleetctl %s printed the devices %s, want %s", strings.Join(command, " "), got, wanted)
	}
	t.Logf("fleetctl %s returned after %s", strings.Join(command, " "), time.Since(began).Round(time.Second))
}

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

	// The operator switches metrics on for one device at 2 s and waits for
	// it: Performance Co-Pilot records in its QM, at that interval, and no
	// app is restarted for it.
	d := devices[0]
	did := *d.DID
	containers := "podman ps --format '{{.Names}} {{.StartedAt}}' | grep -E '^(ticker|qm-agent) ' | sort"
	before := inQM(t, d, containers)
	if len(strings.Split(before, "\n")) != 2 {
		t.Fatalf("device %d: in QM, podman ps lists\n%s\nwant ticker and qm-agent", d.Index, before)
	}
	waitForMetrics(t, op, did, collectionEntry("Active", recordedInterval, nil),
		"enable", did, "--interval", strconv.Itoa(recordedInterval))
	if active := inQM(t, d, "systemctl is-active pmlogger.service; true"); active != "active" {
		t.Errorf("device %d: in QM, systemctl is-active pmlogger.service prints %q, want active", d.Index, active)
	}
	if written := inQM(t, d, "cat "+metricsConfig); !strings.Contains(written, fmt.Sprintf("every %d sec", recordedInterval)) {
		t.Errorf("device %d: in QM, %s is\n%s\nwant every %d sec", d.Index, metricsConfig, written, recordedInterval)
	}

	time.Sleep(30 * time.Second)
	archive := inQM(t, d, "ls -t "+metricsArchive+"/*.meta | head -n 1 | sed 's/[.]meta$//'")
	if archive == "" {
		t.Fatalf("device %d: in QM, %s holds no archive: %s", d.Index, metricsArchive, inQM(t, d, "ls -l "+metricsArchive))
	}
	for _, want := range []struct {
		what, metric string
		of           func(string) bool
	}{
		{"the CPU of QM as a whole", "cgroup.cpu.stat.usage", qmAsAWhole},
		{"the memory of QM as a whole", "cgroup.memory.current", qmAsAWhole},
		{"the disk reads of QM as a whole", "cgroup.io.stat.rbytes", qmAsAWhole},
		{"the disk writes of QM as a whole", "cgroup.io.stat.wbytes", qmAsAWhole},
		{"the network QM sees, in", "network.interface.in.bytes", anyInstance},
		{"the network QM sees, out", "network.interface.out.bytes", anyInstance},
		{"the CPU of ticker's unit", "cgroup.cpu.stat.usage", ofTicker},
		{"the memory of ticker's unit", "cgroup.memory.current", ofTicker},
	} {
		dumped := inQM(t, d, "pmdumplog -z "+archive+" "+want.metric)
		samples := recordedSamples(dumped)
		if why := sampledEvery(samples, recordedInterval, want.of); why != "" {
			t.Errorf("device %d: the archive %s holds of %s (%s) %s; its instances are %q; pmdumplog printed, first:\n%s",
				d.Index, archive, want.what, want.metric, why, instancesOf(samples), firstLines(dumped, 30))
		} else {
			t.Logf("device %d: the archive %s holds %d records of %s (%s)", d.Index, archive, len(samples), want.what, want.metric)
		}
	}
	if after := inQM(t, d, containers); after != before {
		t.Errorf("device %d: in QM, podman ps lists\n%s\nafter the enable, want the start times from before it\n%s", d.Index, after, before)
	}

	// The operator switches it off again: both units stop, and the
	// recording stays.
	// The archive's own files: its volumes, its index and its metadata.
	files := inQM(t, d, "ls "+metricsArchive+" | grep -E '[.](meta|index|[0-9]+)$'")
	waitForMetrics(t, op, did, collectionEntry("Inactive", nil, nil), "disable", did)
	if active := strings.Fields(inQM(t, d, "systemctl is-active pmcd.service pmlogger.service; true")); strings.Join(active, " ") != "inactive inactive" {
		t.Errorf("device %d: in QM, systemctl is-active pmcd.service pmlogger.service prints %q after the disable, want inactive twice", d.Index, active)
	}
	left := strings.Fields(inQM(t, d, "ls "+metricsArchive))
	for _, file := range strings.Fields(files) {
		if !slices.Contains(left, file) {
			t.Errorf("device %d: in QM, %s/%s is gone after the disable; the directory holds %v", d.Index, metricsArchive, file, left)
		}
	}
}

// collectionEntry is the entry metrics.qm of a collection in state, with
// its interval and its reason, nil for null.
func collectionEntry(state string, interval any, reason any) map[string]any {
	return map[string]any{"state": state, "interval_seconds": interval, "reason": reason}
}

// firstLines returns the first n lines of s.
func firstLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}
