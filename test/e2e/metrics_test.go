//go:build booted

// The checks of a booted device are unlinked: they drove devkit, which is
// gone, and the demo workload, which is no longer built
// (docs/adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md).
// They build only with -tags booted, and they move to the repository of
// examples with ticker.

package e2e_test

// The metrics of booted devices: the image holds Performance Co-Pilot in QM,
// stopped and disabled, with a logger that reads the configuration the app
// agent writes and records into a directory of QM's own, and the operator
// switches it on and off with the built fleetctl. The recording converts to
// OpenTelemetry metrics in QM, and outlives a reboot and an OS update.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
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

	"github.com/rhadp/fleetctl/internal/testutil"
)

const (
	// metricsConfig is the configuration of Performance Co-Pilot's logger
	// that the app agent writes, at the same path in QM and in its container.
	metricsConfig = "/var/lib/app-agent/metrics/pmlogger.config"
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

// partition is where on a device a recording of metrics is kept, QM or the
// host itself: name says it in a message, label is the value of the label
// partition its recording carries, and run runs a script there and returns
// what it printed, failing the test unless the script exits 0.
type partition struct {
	name, label string
	run         func(t *testing.T, d listedDevice, script string) string
}

var (
	inTheQM   = partition{name: "in QM", label: "qm", run: inQM}
	onTheHost = partition{name: "on the host", label: "host", run: onHost}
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
	// singularLine is the value of a metric without instances in what
	// pmdumplog prints, beside the metric's id and name.
	singularLine = regexp.MustCompile(`^\s*[\d.]+ \([^)]+\): value `)
)

// recordedSamples reads what pmdumplog printed of one metric of an archive:
// each record and the instances it holds a value of, the one of a metric
// without instances named "".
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
		} else if singularLine.MatchString(line) && len(samples) > 0 {
			samples[len(samples)-1].instances[""] = true
		}
	}
	return samples
}

// sampledEvery says why samples do not hold at least ten values of an
// instance that of accepts, the last ten of them seconds apart, or "" when
// they do.
func sampledEvery(samples []recordedSample, seconds float64, of func(instance string) bool) string {
	return sampledAtLeast(samples, 10, seconds, of)
}

// sampledAtLeast says why samples do not hold at least n values of an
// instance that of accepts, the last n of them seconds apart, or "" when
// they do.
func sampledAtLeast(samples []recordedSample, n int, seconds float64, of func(instance string) bool) string {
	var times []float64
	for _, sample := range samples {
		for instance := range sample.instances {
			if of(instance) {
				times = append(times, sample.at)
				break
			}
		}
	}
	if len(times) < n {
		return fmt.Sprintf("%d samples, want at least %d", len(times), n)
	}
	last := times[len(times)-n:]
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
		"name": deviceType, "os_image_repository": "ghcr.io/ns/" + deviceType + "-os", "architecture": arch,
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
		if shown.State == "online" && shown.Desired != nil && shown.Actual != nil &&
			shown.Actual.DesiredChange == shown.Desired.Change && shown.App("ticker").state() == "updated" {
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
		inQM(t, d, "setpriv --reuid=pcp --regid=pcp --clear-groups test -x /var/lib/app-agent")
	}

	// The operator switches metrics on for one device at 2 s and waits for
	// it: Performance Co-Pilot records in its QM, at that interval, and no
	// app is restarted for it.
	d := devices[0]
	did := *d.DID
	containers := "podman ps --format '{{.Names}} {{.StartedAt}}' | grep -E '^(ticker|app-agent) ' | sort"
	before := inQM(t, d, containers)
	if len(strings.Split(before, "\n")) != 2 {
		t.Fatalf("device %d: in QM, podman ps lists\n%s\nwant ticker and app-agent", d.Index, before)
	}
	waitForMetrics(t, op, did, collectionEntry("active", recordedInterval, nil),
		"enable", did, "--interval", strconv.Itoa(recordedInterval))
	if active := inQM(t, d, "systemctl is-active pmlogger.service; true"); active != "active" {
		t.Errorf("device %d: in QM, systemctl is-active pmlogger.service prints %q, want active", d.Index, active)
	}
	if written := inQM(t, d, "cat "+metricsConfig); !strings.Contains(written, fmt.Sprintf("every %d sec", recordedInterval)) {
		t.Errorf("device %d: in QM, %s is\n%s\nwant every %d sec", d.Index, metricsConfig, written, recordedInterval)
	}

	time.Sleep(30 * time.Second)
	archive := newestArchive(t, inTheQM, d)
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
	waitForMetrics(t, op, did, collectionEntry("inactive", nil, nil), "disable", did)
	if active := strings.Fields(inQM(t, d, "systemctl is-active pmcd.service pmlogger.service; true")); strings.Join(active, " ") != "inactive inactive" {
		t.Errorf("device %d: in QM, systemctl is-active pmcd.service pmlogger.service prints %q after the disable, want inactive twice", d.Index, active)
	}
	left := strings.Fields(inQM(t, d, "ls "+metricsArchive))
	for _, file := range strings.Fields(files) {
		if !slices.Contains(left, file) {
			t.Errorf("device %d: in QM, %s/%s is gone after the disable; the directory holds %v", d.Index, metricsArchive, file, left)
		}
	}

	// The operator switches it on again, at 1 s, and after 30 s of
	// recording converts the archive being written to OpenTelemetry metrics
	// in QM, with the command the device's documentation gives. A sample
	// of ticker's unit and one of QM as a whole, as Performance Co-Pilot's
	// own dump prints them, are data points of the conversion with their
	// name, unit, value and time, their control group and the partition.
	waitForMetrics(t, op, did, collectionEntry("active", convertedInterval, nil),
		"enable", did, "--interval", strconv.Itoa(convertedInterval))
	time.Sleep(35 * time.Second)
	archive = newestArchive(t, inTheQM, d)
	converted := convertRecording(t, inTheQM, d, archive)
	for _, want := range []struct {
		what string
		of   func(string) bool
	}{
		{"the memory of ticker's unit", ofTicker},
		{"the memory of QM as a whole", qmAsAWhole},
	} {
		convertedSample(t, inTheQM, d, archive, "cgroup.memory.current", want.what, want.of, converted)
	}

	// The operator reboots the device: the archives of before are there
	// with their sizes, and once the device is Online again the collection
	// is Active again within 120 s and writes a new archive beside them.
	recorded, writing := listArchives(t, inTheQM, d)
	rebootAndWait(t, d)
	online := time.Now()
	for shown := op.Show(t, did); shown.State != "online"; shown = op.Show(t, did) {
		if time.Since(online) > firstReportTimeout {
			logAgentJournals(t, devices[:1], 40)
			t.Fatalf("device %d: %s after its reboot the fleet service shows it as %s, want Online", d.Index, firstReportTimeout, shown.State)
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("device %d: Online %s after it answered from its new boot", d.Index, time.Since(online).Round(time.Second))
	keepsTheRecording(t, op, d, "after the reboot", recorded, writing)
}

// convertedInterval is the interval, in seconds, of the recording the test
// converts.
const convertedInterval = 1

const (
	// convertCommand is how docs/device.md has an operator convert an
	// archive of the recording to OpenTelemetry metrics in JSON: every
	// metric the collection records, raw, one object per line and sample.
	convertCommand = "fleet-pcp2opentelemetry -a %s -r cgroup network"
	// rebootTimeout is how long a device has, after `systemctl reboot`, to
	// answer from its new boot.
	rebootTimeout = 5 * time.Minute
	// collectionAgainTimeout is how long the collection has to be Active
	// again, and a new archive written, after the device is Online.
	collectionAgainTimeout = 120 * time.Second
)

// otelAttribute is an attribute of OpenTelemetry metrics in JSON, with the
// string value an exporter of Performance Co-Pilot gives every one.
type otelAttribute struct {
	Key   string `json:"key"`
	Value struct {
		StringValue *string `json:"stringValue"`
	} `json:"value"`
}

// otelPoints are the data points of a metric's sum or gauge.
type otelPoints struct {
	DataPoints []struct {
		AsInt        json.Number     `json:"asInt"`
		AsDouble     json.Number     `json:"asDouble"`
		TimeUnixNano json.Number     `json:"timeUnixNano"`
		Attributes   []otelAttribute `json:"attributes"`
	} `json:"dataPoints"`
}

// otelMetrics is one object of OpenTelemetry metrics in JSON, the shape of
// an OTLP export request.
type otelMetrics struct {
	ResourceMetrics []struct {
		Resource struct {
			Attributes []otelAttribute `json:"attributes"`
		} `json:"resource"`
		ScopeMetrics []struct {
			Scope struct {
				Name string `json:"name"`
			} `json:"scope"`
			Metrics []struct {
				Name  string      `json:"name"`
				Unit  string      `json:"unit"`
				Sum   *otelPoints `json:"sum"`
				Gauge *otelPoints `json:"gauge"`
			} `json:"metrics"`
		} `json:"scopeMetrics"`
	} `json:"resourceMetrics"`
}

// convertedPoint is one data point of a conversion, with what names it.
type convertedPoint struct {
	metric, unit, value string
	// at is its time in nanoseconds of the Epoch.
	at int64
	// attributes are the data point's own, resource the ones of its
	// resource, each by its key.
	attributes, resource map[string]string
}

// attributeValues returns the string value of each attribute by its key.
func attributeValues(list []otelAttribute) map[string]string {
	values := map[string]string{}
	for _, a := range list {
		if a.Value.StringValue != nil {
			values[a.Key] = *a.Value.StringValue
		}
	}
	return values
}

// convertRecording runs the documented conversion of archive in the
// partition where of the device d, fails the test unless it exits 0 and every
// line it prints parses as OpenTelemetry metrics in JSON, and returns every
// data point it holds.
func convertRecording(t *testing.T, where partition, d listedDevice, archive string) []convertedPoint {
	t.Helper()
	command := fmt.Sprintf(convertCommand, archive)
	out := where.run(t, d, command+" 2>/tmp/fleet-e2e-convert.err || { code=$?; cat /tmp/fleet-e2e-convert.err; exit $code; }")
	var points []convertedPoint
	lines := strings.Split(out, "\n")
	for n, line := range lines {
		var parsed otelMetrics
		if err := json.Unmarshal([]byte(line), &parsed); err != nil || len(parsed.ResourceMetrics) == 0 {
			t.Fatalf("device %d: %s, line %d of what `%s` printed is no OpenTelemetry metrics in JSON (%v): %s", d.Index, where.name, n+1, command, err, firstLines(line, 1))
		}
		for _, rm := range parsed.ResourceMetrics {
			resource := attributeValues(rm.Resource.Attributes)
			if len(rm.ScopeMetrics) == 0 {
				t.Fatalf("device %d: %s, line %d of what `%s` printed holds a resource without scope metrics", d.Index, where.name, n+1, command)
			}
			for _, sm := range rm.ScopeMetrics {
				if sm.Scope.Name == "" {
					t.Fatalf("device %d: %s, line %d of what `%s` printed holds scope metrics without a scope", d.Index, where.name, n+1, command)
				}
				for _, m := range sm.Metrics {
					if m.Name == "" || (m.Sum == nil) == (m.Gauge == nil) {
						t.Fatalf("device %d: %s, `%s` printed a metric without its name or with other than one sum or gauge: %+v", d.Index, where.name, command, m)
					}
					series := m.Gauge
					if m.Sum != nil {
						series = m.Sum
					}
					for _, p := range series.DataPoints {
						at, err := strconv.ParseInt(p.TimeUnixNano.String(), 10, 64)
						if err != nil {
							t.Fatalf("device %d: %s, `%s` printed a data point of %s whose time is %q", d.Index, where.name, command, m.Name, p.TimeUnixNano)
						}
						value := p.AsInt.String()
						if value == "" {
							value = p.AsDouble.String()
						}
						points = append(points, convertedPoint{metric: m.Name, unit: m.Unit, value: value, at: at,
							attributes: attributeValues(p.Attributes), resource: resource})
					}
				}
			}
		}
	}
	first := lines[0]
	if len(first) > 2000 {
		first = first[:2000] + "..."
	}
	t.Logf("device %d: %s, `%s` printed %d lines of OpenTelemetry metrics, %d data points; the first line begins\n%s", d.Index, where.name, command, len(lines), len(points), first)
	return points
}

// dumpedRecord is one record of an archive as `pmdumplog -xxx` prints it:
// its time in nanoseconds of the Epoch and each instance's value.
type dumpedRecord struct {
	at     int64
	values map[string]string
}

var (
	// dumpedRecordLine begins a record in what `pmdumplog -xxx` prints: its
	// date and time of day, with the fraction of its second, its offset
	// from the archive's start, its seconds of the Epoch and how many
	// metrics it holds.
	dumpedRecordLine = regexp.MustCompile(`^\S+ \S+ +\d+ \d\d:\d\d:\d\d\.(\d+) \d{4} \([-\d.]+\) (\d+) +\d+ metrics?$`)
	// dumpedValueLine is the value of one instance in what pmdumplog prints.
	dumpedValueLine = regexp.MustCompile(`inst \[\d+ or "([^"]*)"\] value (\S+)`)
	// dumpedUnits is the units of a metric in what `pmdumplog -d` prints.
	dumpedUnits = regexp.MustCompile(`Units: (.+)$`)
	// otelUnits is the unit OpenTelemetry names, in UCUM, for the units
	// Performance Co-Pilot prints.
	otelUnits = map[string]string{"byte": "By", "Kbyte": "KiBy", "Mbyte": "MiBy", "nanosec": "ns", "microsec": "us", "millisec": "ms", "sec": "s", "count": "{count}", "none": "1"}
)

// dumpedRecords reads what `pmdumplog -xxx` printed of one metric of an
// archive: each record and the values it holds.
func dumpedRecords(dumped string) []dumpedRecord {
	var records []dumpedRecord
	for _, line := range strings.Split(dumped, "\n") {
		if m := dumpedRecordLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			seconds, _ := strconv.ParseInt(m[2], 10, 64)
			fraction, _ := strconv.ParseInt((m[1] + "000000000")[:9], 10, 64)
			records = append(records, dumpedRecord{at: seconds*1_000_000_000 + fraction, values: map[string]string{}})
			continue
		}
		if m := dumpedValueLine.FindStringSubmatch(line); m != nil && len(records) > 0 {
			records[len(records)-1].values[m[1]] = m[2]
		}
	}
	return records
}

// convertedSample takes a sample of metric of an instance that of accepts
// from archive in the partition where of the device d, the middle one of the
// records that hold one, with Performance Co-Pilot's own dump, and fails the
// test unless points hold a data point of it: of a metric of that name, with
// the unit of its units, its value, its time to the millisecond, an
// attribute that names its instance, the control group, and the attribute or
// resource attribute partition with the partition's label.
func convertedSample(t *testing.T, where partition, d listedDevice, archive, metric, what string, of func(string) bool, points []convertedPoint) {
	t.Helper()
	described := where.run(t, d, "pmdumplog -d "+archive+" "+metric)
	units := dumpedUnits.FindStringSubmatch(strings.TrimSpace(described))
	if units == nil {
		t.Fatalf("device %d: %s, pmdumplog -d names no units of %s:\n%s", d.Index, where.name, metric, described)
	}
	unit, ok := otelUnits[strings.TrimSpace(units[1])]
	if !ok {
		t.Fatalf("device %d: %s has the units %q, which the test knows no OpenTelemetry unit of", d.Index, metric, units[1])
	}
	dumped := where.run(t, d, "pmdumplog -xxx "+archive+" "+metric)
	var holding []dumpedRecord
	for _, r := range dumpedRecords(dumped) {
		for instance := range r.values {
			if of(instance) {
				holding = append(holding, r)
				break
			}
		}
	}
	if len(holding) == 0 {
		t.Fatalf("device %d: the archive %s holds no record of %s (%s); pmdumplog printed, first:\n%s", d.Index, archive, what, metric, firstLines(dumped, 30))
	}
	sample := holding[len(holding)/2]
	var instance string
	for name := range sample.values {
		if of(name) {
			instance = name
		}
	}
	value := sample.values[instance]
	var near []string
	for _, p := range points {
		if p.metric != metric || !slices.Contains(slices.Collect(maps.Values(p.attributes)), instance) {
			continue
		}
		// The same time to the millisecond: the conversion carries the
		// sample's time as a float, some hundred nanoseconds off, so a
		// sample just past a millisecond's start may come out just before it.
		if gap := p.at - sample.at; gap <= -1_000_000 || gap >= 1_000_000 {
			if gap := p.at - sample.at; gap > -2_000_000_000 && gap < 2_000_000_000 {
				near = append(near, fmt.Sprintf("%d (%s)", p.at, p.value))
			}
			continue
		}
		partition, ok := p.attributes["partition"]
		if !ok {
			partition = p.resource["partition"]
		}
		if p.unit != unit || p.value != value || partition != where.label {
			t.Errorf("device %d: the conversion of %s holds of %s (%s, instance %q) at %d ns the data point with the unit %q, the value %s and the partition %q, want %q, %s and %s as pmdumplog prints; its attributes are %v, its resource's %v",
				d.Index, archive, what, metric, instance, sample.at, p.unit, p.value, partition, unit, value, where.label, p.attributes, p.resource)
			return
		}
		t.Logf("device %d: the sample of %s (%s, instance %q) at %d ns, %s %s, is the data point at %d ns with the attributes %v and the resource's %v",
			d.Index, what, metric, instance, sample.at, value, unit, p.at, p.attributes, p.resource)
		return
	}
	t.Errorf("device %d: the conversion of %s holds no data point of %s (%s, instance %q) at %d ns, the time of its sample %s that pmdumplog prints; the data points within 2 s of it are at %v",
		d.Index, archive, what, metric, instance, sample.at, value, near)
}

// newestArchive is the base name, with its directory, of the archive of the
// recording in the partition where of the device d last written to.
func newestArchive(t *testing.T, where partition, d listedDevice) string {
	t.Helper()
	archive := where.run(t, d, "ls -t "+metricsArchive+"/*.meta | head -n 1 | sed 's/[.]meta$//'")
	if archive == "" {
		t.Fatalf("device %d: %s, %s holds no archive: %s", d.Index, where.name, metricsArchive, where.run(t, d, "ls -l "+metricsArchive))
	}
	return archive
}

// archiveFile matches a file of an archive: its base name and what follows,
// its metadata, its index or one of its volumes.
var archiveFile = regexp.MustCompile(`^(.+)[.](meta|index|[0-9]+)$`)

// archiveFiles lists the files of the archives in the partition where of the
// device d, each with its size, by its name.
func archiveFiles(t *testing.T, where partition, d listedDevice) map[string]int64 {
	t.Helper()
	files := map[string]int64{}
	for _, line := range strings.Split(where.run(t, d, "cd "+metricsArchive+" && ls | grep -E '[.](meta|index|[0-9]+)$' | xargs -r stat -c '%n %s'"), "\n") {
		if name, size, ok := strings.Cut(line, " "); ok {
			n, err := strconv.ParseInt(size, 10, 64)
			if err != nil {
				t.Fatalf("device %d: %s, stat printed %q of a file of %s", d.Index, where.name, line, metricsArchive)
			}
			files[name] = n
		}
	}
	return files
}

// listArchives lists the files of the recording in the partition where of
// the device d with their sizes, and names the archive the logger is
// writing, whose files may still grow; it fails the test when there is none.
func listArchives(t *testing.T, where partition, d listedDevice) (files map[string]int64, writing string) {
	t.Helper()
	writing = filepath.Base(newestArchive(t, where, d))
	files = archiveFiles(t, where, d)
	t.Logf("device %d: %s, %s holds %v; the logger writes %s", d.Index, where.name, metricsArchive, files, writing)
	return files, writing
}

// rebootAndWait reboots the host of the device d and returns once it
// answers from another boot.
func rebootAndWait(t *testing.T, d listedDevice) {
	t.Helper()
	const bootID = "cat /proc/sys/kernel/random/boot_id"
	before := onHost(t, d, bootID)
	// The connection may end with the host before the command does.
	_, _, _ = onDevice(d.SSHPort, "systemctl reboot")
	began := time.Now()
	for {
		time.Sleep(5 * time.Second)
		if out, ok, err := onDevice(d.SSHPort, bootID); err == nil && ok {
			if boot := strings.TrimSpace(out); boot != "" && boot != before {
				t.Logf("device %d: answered from its new boot %s after systemctl reboot", d.Index, time.Since(began).Round(time.Second))
				return
			}
		}
		if time.Since(began) > rebootTimeout {
			t.Fatalf("device %d: %s after systemctl reboot it does not answer from another boot", d.Index, rebootTimeout)
		}
	}
}

// collection is the entry metrics.qm of the device did's last inventory as
// `fleetctl device show` prints it, as JSON with its keys in order: null
// when there is none.
func (o operator) collection(t *testing.T, did string) string {
	t.Helper()
	_, metrics := o.shownMetrics(t, did)
	var qm any
	if raw := metrics["qm"]; raw != nil {
		if err := json.Unmarshal(raw, &qm); err != nil {
			t.Fatalf("fleetctl device show prints metrics.qm %s: %v", raw, err)
		}
	}
	entry, _ := json.Marshal(qm)
	return string(entry)
}

// keepsTheRecording fails the test unless the files of recorded, listed in
// QM of the device d before when, are there with the sizes they had, the
// ones of the archive the logger was writing then at least as large, and
// unless, within 120 s, `fleetctl device show` prints metrics.qm Active at
// 1 s and the logger writes a new archive beside them.
func keepsTheRecording(t *testing.T, op operator, d listedDevice, when string, recorded map[string]int64, writing string) {
	t.Helper()
	keptArchives(t, inTheQM, d, when, recorded, writing)

	want, _ := json.Marshal(collectionEntry("active", convertedInterval, nil))
	began := time.Now()
	for {
		entry := op.collection(t, *d.DID)
		active := inQM(t, d, "systemctl is-active pmlogger.service; true")
		newest := filepath.Base(newestArchive(t, inTheQM, d))
		_, listed := recorded[newest+".meta"]
		var missing string
		switch {
		case entry != string(want):
			missing = "fleetctl device show prints metrics.qm " + entry + ", want " + string(want)
		case active != "active":
			missing = "in QM, systemctl is-active pmlogger.service prints " + active
		case listed:
			missing = "the newest archive in QM is " + newest + ", one from before"
		default:
			size := func() string {
				return inQM(t, d, "cat "+metricsArchive+"/"+newest+".* | wc -c")
			}
			first := size()
			time.Sleep(3 * time.Second)
			if grown := size(); grown != first {
				t.Logf("device %d: %s, metrics.qm is Active and the logger writes the new archive %s (%s bytes, then %s) %s after the check began",
					d.Index, when, newest, first, grown, time.Since(began).Round(time.Second))
				return
			}
			missing = "the new archive " + newest + " does not grow"
		}
		if time.Since(began) > collectionAgainTimeout {
			logAgentJournals(t, []listedDevice{d}, 40)
			t.Fatalf("device %d: %s %s after the device was Online: %s", d.Index, when, collectionAgainTimeout, missing)
		}
		time.Sleep(5 * time.Second)
	}
}

// keptArchives fails the test unless the files of recorded, listed in the
// partition where of the device d before when, are there with the sizes they
// had, the ones of the archive the logger was writing then at least as
// large.
func keptArchives(t *testing.T, where partition, d listedDevice, when string, recorded map[string]int64, writing string) {
	t.Helper()
	files := archiveFiles(t, where, d)
	for name, size := range recorded {
		got, ok := files[name]
		m := archiveFile.FindStringSubmatch(name)
		switch {
		case !ok:
			t.Errorf("device %d: %s, %s/%s is gone %s; the directory holds %q", d.Index, where.name, metricsArchive, name, when, strings.Fields(where.run(t, d, "ls "+metricsArchive)))
		case m != nil && m[1] == writing && got < size:
			t.Errorf("device %d: %s, %s/%s of the archive being written has %d bytes %s, want at least the %d it had", d.Index, where.name, metricsArchive, name, got, when, size)
		case (m == nil || m[1] != writing) && got != size:
			t.Errorf("device %d: %s, %s/%s has %d bytes %s, want the %d it had", d.Index, where.name, metricsArchive, name, got, when, size)
		}
	}
	t.Logf("device %d: %s, %s holds %v %s", d.Index, where.name, metricsArchive, files, when)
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

const (
	// hostInterval is the interval, in seconds, the host of an image built
	// with HOST_METRICS=on records at.
	hostInterval = 10
	// hostSamples is how many samples the test reads of each metric of the
	// host's recording.
	hostSamples = 5
	// hostMetricsTimeout is how long, after the device is Online, its host's
	// collection has to be Active and its units active.
	hostMetricsTimeout = 120 * time.Second
	// hostUnits are the units of the host's collection: the collector, the
	// logger and the keeper of its limits.
	hostUnits = "pmcd.service pmlogger.service metrics-keeper.service"
)

// shownMetrics is the entry metrics of the device did's last inventory as
// `fleetctl device show` prints it, with each partition's entry as JSON, and
// the device's state.
func (o operator) shownMetrics(t *testing.T, did string) (state string, metrics map[string]json.RawMessage) {
	t.Helper()
	var shown struct {
		State  string `json:"state"`
		Actual *struct {
			Metrics map[string]json.RawMessage `json:"metrics"`
		} `json:"actual"`
	}
	testutil.DecodeOneJSON(t, o.Run(t, deviceMakeTimeout, "", "device", "show", did), &shown)
	if shown.Actual == nil {
		return shown.State, nil
	}
	return shown.State, shown.Actual.Metrics
}

// awaitHostMetrics waits until the fleet service shows the device d Online,
// and then up to hostMetricsTimeout until `fleetctl device show` prints
// metrics.host as want with metrics.qm Inactive, and until ready says ""
// of the device; it fails the test when it does not, saying why.
func awaitHostMetrics(t *testing.T, op operator, d listedDevice, want string, ready func() string) {
	t.Helper()
	began := time.Now()
	var online time.Time
	for {
		state, metrics := op.shownMetrics(t, *d.DID)
		missing := ""
		switch {
		case state != "online":
			missing = "the fleet service shows it as " + state + ", want Online"
		default:
			if online.IsZero() {
				online = time.Now()
				t.Logf("device %d: Online %s after the check began", d.Index, online.Sub(began).Round(time.Second))
			}
			var qm struct {
				State string `json:"state"`
			}
			_ = json.Unmarshal(metrics["qm"], &qm)
			host := compacted(metrics["host"])
			switch {
			case host != want:
				missing = fmt.Sprintf("fleetctl device show prints metrics.host %s, want %s", host, want)
			case qm.State != "inactive":
				missing = fmt.Sprintf("fleetctl device show prints metrics.qm %s, want it Inactive", metrics["qm"])
			default:
				missing = ready()
			}
		}
		if missing == "" {
			if !online.IsZero() {
				t.Logf("device %d: metrics.host is %s %s after the device was Online", d.Index, want, time.Since(online).Round(time.Second))
			}
			return
		}
		switch {
		case online.IsZero() && time.Since(began) > firstReportTimeout:
			logAgentJournals(t, []listedDevice{d}, 40)
			t.Fatalf("device %d: %s after the check began: %s", d.Index, firstReportTimeout, missing)
		case !online.IsZero() && time.Since(online) > hostMetricsTimeout:
			logAgentJournals(t, []listedDevice{d}, 40)
			for _, command := range []string{"systemctl status --no-pager " + hostUnits, "journalctl -b --no-pager -o cat -u pmlogger -u pmcd -u metrics-keeper | tail -n 40"} {
				out, _, err := onDevice(d.SSHPort, command)
				t.Logf("device %d: `%s` (error %v):\n%s", d.Index, command, err, strings.TrimSpace(out))
			}
			t.Fatalf("device %d: %s after it was Online: %s", d.Index, hostMetricsTimeout, missing)
		}
		time.Sleep(5 * time.Second)
	}
}

// compacted is entry as JSON without the spaces fleetctl prints it with.
func compacted(entry json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, entry); err != nil {
		return string(entry)
	}
	return b.String()
}

// hostUnitsActive says why systemctl on the host of the device d does not
// print the collector, the logger and the keeper active, or "" when it
// does.
func hostUnitsActive(t *testing.T, d listedDevice) func() string {
	return func() string {
		if active := strings.Fields(onHost(t, d, "systemctl is-active "+hostUnits+"; true")); strings.Join(active, " ") != "active active active" {
			return fmt.Sprintf("on the host, systemctl is-active %s prints %q, want active three times", hostUnits, active)
		}
		return ""
	}
}

// ofGroup accepts the instance of the control group group.
func ofGroup(group string) func(string) bool {
	return func(instance string) bool { return instance == group }
}

func TestTheHostOfABootedDeviceRecordsFromBootOnlyWhenItsImageWasBuiltWithHostMetrics(t *testing.T) {
	deviceType := os.Getenv(deviceTypeEnv)
	if deviceType == "" {
		t.Skipf("%s is not set: no device image is built and no device booted", deviceTypeEnv)
	}
	recording := os.Getenv(hostMetricsEnv) == "on"
	op, d := bootAnEnrolledDevice(t, deviceType)

	if !recording {
		hostRecordsNothing(t, op, d)
		return
	}

	// Built with the option: within 120 s of the device being Online, the
	// inventory says the host records while QM does not, and the host runs
	// the collector, the logger and the keeper, which looks at the host's
	// archive directory.
	awaitHostMetrics(t, op, d, `{"state":"active"}`, hostUnitsActive(t, d))
	if keeper := onHost(t, d, "journalctl -b --no-pager -o cat -u metrics-keeper | grep '\"started\"' | head -n 1"); !strings.Contains(keeper, `"dir":"`+metricsArchive+`"`) {
		t.Errorf("device %d: on the host, metrics-keeper logged no start looking at %s: %q", d.Index, metricsArchive, keeper)
	}

	// 60 s later Performance Co-Pilot's own tool reads from the host's
	// archive samples 10 s apart of the host as a whole and of the control
	// groups of QM's unit and of the host agent's.
	archive, qmGroup := hostRecordsSamples(t, d)

	// The documented conversion exits 0 on the host's archive, and a sample
	// of the memory of QM's unit, as the dump prints it, is a data point of
	// it with its value and time, its control group and the partition host.
	converted := convertRecording(t, onTheHost, d, archive)
	convertedSample(t, onTheHost, d, archive, "cgroup.memory.current", "the memory of qm.service", ofGroup(qmGroup), converted)

	// After a reboot the archives of before are there with their sizes, and
	// within 120 s of the device being Online the host's collection is
	// Active again and its logger writes a new archive beside them.
	hostKeepsRecordingOverAReboot(t, op, d)
}

// bootAnEnrolledDevice builds the image of deviceType as the run says,
// starts the fleet service, boots two devices of the image and approves
// their enrollment, in no fleet: nothing asks them for metrics, and no
// desired state. It returns the operator and the first device.
func bootAnEnrolledDevice(t *testing.T, deviceType string) (operator, listedDevice) {
	t.Helper()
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
	arch, ok := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[runtime.GOARCH]
	if !ok {
		t.Fatalf("no device image is built on %s", runtime.GOARCH)
	}
	env := testutil.MakeEnv(deviceMakeSettings)

	// The image is built as the run says, and its devices are enrolled in no
	// fleet: nothing asks them for metrics, and no desired state.
	buildDeviceImage(t, env, root, deviceType)
	stateDir, token := startFleetService(t, env, fleetd)
	op := operator{fleetctl: fleetctl, stateDir: stateDir, token: token}
	op.Create(t, "device-type", map[string]any{
		"name": deviceType, "os_image_repository": "ghcr.io/ns/" + deviceType + "-os", "architecture": arch,
	})
	devices, started := bootTwoDevices(t, env, root, vmDir, deviceType, stateDir, token)
	awaitEnrollmentRequests(t, fleetctl, stateDir, token, deviceType, devices, started)
	for _, d := range devices {
		op.Run(t, deviceMakeTimeout, "", "enrollment", "approve", *d.DID)
	}
	return op, devices[0]
}

// hostRecordsNothing fails the test unless, on the device d of an image
// built without the option, nothing of Performance Co-Pilot is on the
// host, the inventory says the host does not record, and QM holds its own
// collection disabled, as before.
func hostRecordsNothing(t *testing.T, op operator, d listedDevice) {
	t.Helper()
	awaitHostMetrics(t, op, d, `{"state":"inactive"}`, func() string { return "" })
	if out, installed, err := onDevice(d.SSHPort, "rpm -q pcp"); err != nil || installed || !strings.Contains(out, "not installed") {
		t.Errorf("device %d: on the host, rpm -q pcp printed %q (exit 0: %t, error %v), want the package not installed", d.Index, strings.TrimSpace(out), installed, err)
	}
	if loaded := strings.Fields(onHost(t, d, "systemctl show -p LoadState --value "+hostUnits)); strings.Join(loaded, " ") != "not-found not-found not-found" {
		t.Errorf("device %d: on the host, systemctl show -p LoadState %s prints %q, want not-found three times", d.Index, hostUnits, loaded)
	}
	if out, exists, err := onDevice(d.SSHPort, "ls -d /var/log/pcp"); err != nil || exists {
		t.Errorf("device %d: on the host, /var/log/pcp exists (error %v): %s", d.Index, err, strings.TrimSpace(out))
	}
	if enabled := strings.Fields(inQM(t, d, "systemctl is-enabled pmcd.service pmlogger.service; true")); strings.Join(enabled, " ") != "disabled disabled" {
		t.Errorf("device %d: in QM, systemctl is-enabled pmcd.service pmlogger.service prints %q, want disabled twice", d.Index, enabled)
	}
	if active := strings.Fields(inQM(t, d, "systemctl is-active pmcd.service pmlogger.service; true")); strings.Join(active, " ") != "inactive inactive" {
		t.Errorf("device %d: in QM, systemctl is-active pmcd.service pmlogger.service prints %q, want inactive twice", d.Index, active)
	}
}

// hostRecordsSamples waits 60 s and fails the test unless the host's newest
// archive on the device d then holds, as pmdumplog reads it, samples 10 s
// apart of the host as a whole and of the control groups of QM's unit and
// of the host agent's. It returns the archive and QM's control group.
func hostRecordsSamples(t *testing.T, d listedDevice) (archive, qmGroup string) {
	t.Helper()
	time.Sleep(60 * time.Second)
	group := func(unit string) string {
		g := onHost(t, d, "systemctl show -p ControlGroup --value "+unit)
		if g == "" {
			t.Fatalf("device %d: on the host, systemd names no control group of %s", d.Index, unit)
		}
		return g
	}
	qmGroup = group("qm.service")
	agentGroup := group("host-agent.service")
	archive = newestArchive(t, onTheHost, d)
	for _, want := range []struct {
		what, metric string
		of           func(string) bool
	}{
		{"the CPU of the host", "kernel.all.cpu.user", anyInstance},
		{"the memory of the host", "mem.util.used", anyInstance},
		{"the disk reads of the host", "disk.all.read_bytes", anyInstance},
		{"the disk writes of the host", "disk.all.write_bytes", anyInstance},
		{"the network of the host, in", "network.interface.in.bytes", anyInstance},
		{"the network of the host, out", "network.interface.out.bytes", anyInstance},
		{"the CPU of qm.service", "cgroup.cpu.stat.usage", ofGroup(qmGroup)},
		{"the memory of qm.service", "cgroup.memory.current", ofGroup(qmGroup)},
		{"the CPU of host-agent.service", "cgroup.cpu.stat.usage", ofGroup(agentGroup)},
		{"the memory of host-agent.service", "cgroup.memory.current", ofGroup(agentGroup)},
	} {
		dumped := onHost(t, d, "pmdumplog -z "+archive+" "+want.metric)
		samples := recordedSamples(dumped)
		if why := sampledAtLeast(samples, hostSamples, hostInterval, want.of); why != "" {
			t.Errorf("device %d: the host's archive %s holds of %s (%s) %s; its instances are %q; pmdumplog printed, first:\n%s",
				d.Index, archive, want.what, want.metric, why, instancesOf(samples), firstLines(dumped, 30))
		} else {
			t.Logf("device %d: the host's archive %s holds %d records of %s (%s)", d.Index, archive, len(samples), want.what, want.metric)
		}
	}
	return archive, qmGroup
}

// hostKeepsRecordingOverAReboot reboots the device d and fails the test
// unless the host's archives of before are there with their sizes, and,
// within 120 s of the device being Online, the host's collection is Active
// again and its logger writes a new archive beside them.
func hostKeepsRecordingOverAReboot(t *testing.T, op operator, d listedDevice) {
	t.Helper()
	recorded, writing := listArchives(t, onTheHost, d)
	rebootAndWait(t, d)
	keptArchives(t, onTheHost, d, "after the reboot", recorded, writing)
	awaitHostMetrics(t, op, d, `{"state":"active"}`, func() string {
		if why := hostUnitsActive(t, d)(); why != "" {
			return why
		}
		newest := filepath.Base(newestArchive(t, onTheHost, d))
		if _, listed := recorded[newest+".meta"]; listed {
			return "the newest archive on the host is " + newest + ", one from before"
		}
		size := func() string { return onHost(t, d, "cat "+metricsArchive+"/"+newest+".* | wc -c") }
		first := size()
		time.Sleep(hostInterval*time.Second + 2*time.Second)
		if grown := size(); grown == first {
			return "the new archive " + newest + " does not grow"
		}
		return ""
	})
}
