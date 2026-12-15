package device_test

// The metrics setting of a fleet and of a device as an operator switches it
// with fleetctl: it reaches the app agent with the desired state, the agent
// takes it in, switches the collection in QM and reports where it stands,
// a wait of fleetctl returns on that, and switching it starts, stops or
// restarts no app.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/testutil"
)

// keptUnitStates is what the stand-in for QM's systemctl runs before it
// answers from its table: it keeps the state of each unit of Performance
// Co-Pilot in a file beside it, active after a start or a restart and
// inactive after a stop, and answers is-active from it, as QM's systemd
// does for a unit that starts at once. Each start of a unit that is not
// active, and each restart, gives the unit's run a new id, which it answers
// the question for the unit's InvocationID with. Every call is recorded as
// any other.
const keptUnitStates = `dir=$(dirname "$0")
case "$1" in
start | restart | stop | is-active | show)
    for unit; do :; done
    case "$unit" in
    pmcd.service | pmlogger.service)
        case "$1" in
        start | restart)
            if [ "$1" = restart ] || [ "$(cat "$dir/.state-$unit" 2>/dev/null)" != active ]; then
                echo $(($(cat "$dir/.invocation-$unit" 2>/dev/null || echo 0) + 1)) >"$dir/.invocation-$unit"
            fi
            echo active >"$dir/.state-$unit"
            ;;
        stop) echo inactive >"$dir/.state-$unit" ;;
        show)
            if [ "$2" = --property=InvocationID ]; then
                printf '%s\n' "systemctl $*" >>"$dir/.calls"
                cat "$dir/.invocation-$unit" 2>/dev/null
                exit 0
            fi
            ;;
        is-active)
            printf '%s\n' "systemctl $*" >>"$dir/.calls"
            state=$(cat "$dir/.state-$unit" 2>/dev/null || echo inactive)
            echo "$state"
            [ "$state" = active ]
            exit
            ;;
        esac
        ;;
    esac
    ;;
esac
`

// KeepPCPUnitStates makes the device's stand-in for QM's systemctl keep the
// states of Performance Co-Pilot's units across the starts and stops it is
// called for (keptUnitStates). Both units are inactive until the first
// start.
func (d *device) KeepPCPUnitStates(t *testing.T) {
	t.Helper()
	shebang, rest, _ := strings.Cut(standIn(t), "\n")
	d.script(t, filepath.Join(d.StandIns, "systemctl"), shebang+"\n"+keptUnitStates+rest)
}

// metricsWaitLimit bounds one run of fleetctl that waits up to 60 s.
const metricsWaitLimit = 75 * time.Second

// FleetctlWaiting is Fleetctl for a command that waits: it runs the built
// fleetctl for at most metricsWaitLimit and returns its stdout, its exit
// code and how long it ran, without failing the test on the code.
func (c *cloud) FleetctlWaiting(t *testing.T, args ...string) (string, int, time.Duration) {
	t.Helper()
	args = append(args, "--endpoint-url", c.Endpoint, "--ca-file", c.CAFile, "--api-key", c.Service.AdminToken)
	began := time.Now()
	stdout, stderr, exit := testutil.Run(t, built.fleetctl, testutil.FleetctlEnv(t.TempDir()), nil, metricsWaitLimit, args...)
	took := time.Since(began)
	if exit != 0 {
		t.Logf("fleetctl %s: exit %d: %s", strings.Join(args[:len(args)-6], " "), exit, stderr)
	}
	return stdout, exit, took
}

// metricsSetting is a metrics setting as the fleet service shows it.
type metricsSetting struct {
	Enabled         bool  `json:"enabled"`
	IntervalSeconds int64 `json:"interval_seconds"`
}

// shownMetrics is a device as `fleetctl device show` prints it, as far as
// its metrics go: its own setting, null for none, its desired state with
// the setting it is given, and its last inventory.
type shownMetrics struct {
	MetricsOverride *metricsSetting `json:"metrics_override"`
	Desired         struct {
		Change  int64           `json:"change"`
		Metrics *metricsSetting `json:"metrics"`
	} `json:"desired"`
	Actual map[string]any `json:"actual"`
}

// showMetrics returns the device as `fleetctl device show` prints it.
func showMetrics(t *testing.T, c *cloud, did string) shownMetrics {
	t.Helper()
	var shown shownMetrics
	testutil.DecodeOneJSON(t, c.Fleetctl(t, "device", "show", did), &shown)
	return shown
}

// reportsAtLeast waits until the fleet service holds an inventory of the
// device that names its desired state's change or a later one, for at most
// limit.
func reportsAtLeast(t *testing.T, c *cloud, did string, limit time.Duration) {
	t.Helper()
	eventually(t, limit, func() string {
		stored := c.Stored(t, did)
		reported, _ := stored.Actual["desired_change"].(float64)
		if stored.Desired.Change == 0 || int64(reported) < stored.Desired.Change {
			return fmt.Sprintf("the device reports the desired change %v, want %d or later", stored.Actual["desired_change"], stored.Desired.Change)
		}
		return ""
	})
}

// tookTheDesiredStateIn fails the test when actual, the device's inventory
// after what, lists a change of the kind desired-state: one the agent did not
// take in.
func tookTheDesiredStateIn(t *testing.T, after string, actual map[string]any) {
	t.Helper()
	changes, _ := actual["changes"].([]any)
	for _, change := range changes {
		if fields, _ := change.(map[string]any); fields["kind"] == "desired-state" {
			t.Errorf("%s the inventory lists the change %v: the agent did not take the desired state in", after, fields)
		}
	}
}

// appSwitches returns the calls of calls that stop, start or restart an app:
// those of Performance Co-Pilot's units, which the agent switches for the
// metrics, are no app's.
func appSwitches(calls []string) []string {
	var switched []string
	for _, call := range calls {
		if strings.HasSuffix(call, " pmcd.service") || strings.HasSuffix(call, " pmlogger.service") {
			continue
		}
		for _, verb := range []string{"systemctl start ", "systemctl stop ", "systemctl restart ", "podman start ", "podman stop ", "podman restart "} {
			if strings.HasPrefix(call, verb) {
				switched = append(switched, call)
			}
		}
	}
	return switched
}

func TestAnOperatorSwitchesMetricsOnForAFleetOffForOneDeviceAndBackWithoutAnAppRestarting(t *testing.T) {
	c := startCloud(t)
	c.CreateRelease(t, "r1", "a")
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c, "--health-timeout-seconds", "3")
	d.KeepPCPUnitStates(t)
	takenIn(t, c, d.DID, reconcileLimit)
	// The app's first activation has settled before the record is read, so
	// that a restart after it can only come of switching metrics.
	qm.Wait(t, 20*time.Second, "app-update", map[string]any{"app": "gateway", "state": "updated"})
	before := len(d.StandInCalls(t))

	// The operator switches collection on for the fleet at 5 s: the device
	// takes the desired state with the setting in and reports it.
	c.Fleetctl(t, "fleet", "metrics", "enable", fleetName, "--interval", "5")
	reportsAtLeast(t, c, d.DID, 30*time.Second)
	enabled := showMetrics(t, c, d.DID)
	if enabled.Desired.Metrics == nil || *enabled.Desired.Metrics != (metricsSetting{true, 5}) {
		t.Errorf("after the enable fleetctl device show prints desired.metrics %+v, want on at 5 s", enabled.Desired.Metrics)
	}
	if reported, _ := enabled.Actual["desired_change"].(float64); int64(reported) < enabled.Desired.Change {
		t.Errorf("after the enable the inventory names the change %v, want %d or later", enabled.Actual["desired_change"], enabled.Desired.Change)
	}
	tookTheDesiredStateIn(t, "after the enable", enabled.Actual)

	// The operator switches it off for the one device.
	c.Fleetctl(t, "device", "metrics", "disable", d.DID)
	disabled := showMetrics(t, c, d.DID)
	if disabled.MetricsOverride == nil || *disabled.MetricsOverride != (metricsSetting{false, 10}) {
		t.Errorf("after the disable fleetctl device show prints metrics_override %+v, want off at 10 s", disabled.MetricsOverride)
	}
	if disabled.Desired.Metrics == nil || disabled.Desired.Metrics.Enabled {
		t.Errorf("after the disable fleetctl device show prints desired.metrics %+v, want off", disabled.Desired.Metrics)
	}
	if disabled.Desired.Change <= enabled.Desired.Change {
		t.Errorf("after the disable the desired change is %d, want one after %d", disabled.Desired.Change, enabled.Desired.Change)
	}
	reportsAtLeast(t, c, d.DID, 30*time.Second)
	tookTheDesiredStateIn(t, "after the disable", showMetrics(t, c, d.DID).Actual)

	// The operator clears the override: the device follows its fleet again.
	c.Fleetctl(t, "device", "metrics", "clear", d.DID)
	cleared := showMetrics(t, c, d.DID)
	if cleared.MetricsOverride != nil {
		t.Errorf("after the clear fleetctl device show prints metrics_override %+v, want null", *cleared.MetricsOverride)
	}
	if cleared.Desired.Metrics == nil || *cleared.Desired.Metrics != (metricsSetting{true, 5}) {
		t.Errorf("after the clear fleetctl device show prints desired.metrics %+v, want on at 5 s, the fleet's", cleared.Desired.Metrics)
	}
	reportsAtLeast(t, c, d.DID, 30*time.Second)

	if switched := appSwitches(d.StandInCalls(t)[before:]); len(switched) != 0 {
		t.Errorf("switching metrics stopped, started or restarted an app: %v", switched)
	}
	noneDropped(t, c, qm)
}

// metricsWaited is what a metrics command with --wait prints of a device:
// whether the wait is done with it, and its entry metrics.qm.
type metricsWaited struct {
	DID     string         `json:"did"`
	Done    bool           `json:"done"`
	Metrics map[string]any `json:"metrics"`
}

// collectionEntry is the entry metrics.qm of a collection in state, with
// its interval and its reason, nil for null.
func collectionEntry(state string, interval any, reason any) map[string]any {
	return map[string]any{"state": state, "interval_seconds": interval, "reason": reason}
}

// pcpSwitches returns the calls of calls that start, restart or stop a unit
// of Performance Co-Pilot, leaving out the looks at one: whether it is
// active, and whether QM's systemd has loaded it.
func pcpSwitches(calls []string) []string {
	var switched []string
	for _, call := range calls {
		if strings.HasPrefix(call, "systemctl is-active ") || strings.HasPrefix(call, "systemctl show ") {
			continue
		}
		if strings.HasSuffix(call, " pmcd.service") || strings.HasSuffix(call, " pmlogger.service") {
			switched = append(switched, call)
		}
	}
	return switched
}

func TestAnOperatorSwitchesCollectionOnToAnotherIntervalAndOffAndWaitsForEach(t *testing.T) {
	const app = "ticker-extra"
	c := startCloud(t)
	c.CreateReleaseOf(t, "r1", independentApp(app, appImage(app, "a"), "message = \"one\"\n"))
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c, "--health-timeout-seconds", "3")
	d.KeepPCPUnitStates(t)
	takenIn(t, c, d.DID, reconcileLimit)
	// The app runs before the operator switches anything.
	qm.Wait(t, 20*time.Second, "app-update", map[string]any{"app": app, "state": "updated"})
	before := len(d.StandInCalls(t))

	for _, step := range []struct {
		args []string
		want map[string]any
	}{
		{[]string{"enable", d.DID, "--interval", "5"}, collectionEntry("active", float64(5), nil)},
		{[]string{"enable", d.DID, "--interval", "2"}, collectionEntry("active", float64(2), nil)},
		{[]string{"disable", d.DID}, collectionEntry("inactive", nil, nil)},
	} {
		command := "fleetctl device metrics " + strings.Join(step.args, " ") + " --wait 60"
		stdout, exit, took := c.FleetctlWaiting(t, append(append([]string{"device", "metrics"}, step.args...), "--wait", "60")...)
		if exit != 0 || took > 60*time.Second {
			t.Fatalf("%s exited %d after %s, want 0 within 60 s; it printed %s", command, exit, took.Round(time.Millisecond), stdout)
		}
		var printed struct {
			Devices []metricsWaited `json:"devices"`
		}
		testutil.DecodeOneJSON(t, stdout, &printed)
		if len(printed.Devices) != 1 || printed.Devices[0].DID != d.DID || !printed.Devices[0].Done ||
			!reflect.DeepEqual(printed.Devices[0].Metrics, step.want) {
			t.Errorf("%s printed the devices %+v, want %s done with the metrics %v", command, printed.Devices, d.DID, step.want)
		}
	}

	calls := d.StandInCalls(t)[before:]
	want := []string{
		"systemctl start --no-block pmcd.service", "systemctl start --no-block pmlogger.service",
		"systemctl restart --no-block pmlogger.service",
		"systemctl stop pmlogger.service", "systemctl stop pmcd.service",
	}
	if switched := pcpSwitches(calls); !reflect.DeepEqual(switched, want) {
		t.Errorf("the stand-ins were told %v of Performance Co-Pilot's units, want %v", switched, want)
	}
	// Every inventory lists the app with what it reads of QM: its image, its
	// unit and its health. Nothing else is asked of it, and nothing changes
	// it.
	looks := []string{
		inspectCall(appImage(app, "a")),
		"systemctl is-active " + app + ".service",
		"podman healthcheck run " + app,
	}
	for _, call := range calls {
		if strings.Contains(call, app) && !slices.Contains(looks, call) {
			t.Errorf("the stand-ins were called for %s after the first command began with %q, which is no look at it", app, call)
		}
	}
	if switched := appSwitches(calls); len(switched) != 0 {
		t.Errorf("switching metrics stopped, started or restarted an app: %v", switched)
	}

	shown := showMetrics(t, c, d.DID)
	entry, _ := json.Marshal(shown.Actual["metrics"])
	if want, _ := json.Marshal(map[string]any{"qm": collectionEntry("inactive", nil, nil), "host": map[string]any{"state": "inactive"}}); string(entry) != string(want) {
		t.Errorf("fleetctl device show prints actual.metrics %s, want %s", entry, want)
	}
	noneDropped(t, c, qm)
}

// rollCall is the call of the stand-in for QM's systemctl with which the
// agent has the logger end its archive and begin a new one.
const rollCall = "systemctl kill --kill-whom=main --signal=SIGUSR2 pmlogger.service"

// standInLogger stands in for Performance Co-Pilot's logger of a device
// whose stand-in keeps the units' states (KeepPCPUnitStates): while
// pmlogger.service is active it writes an archive of 1 MB, its metadata,
// its index and its first volume, every second, and it begins the next one
// at once when the record shows that the agent asked for a new archive.
type standInLogger struct {
	d    *device
	stop chan struct{}
	done chan struct{}

	mu sync.Mutex
	// written are the base names of the archives it wrote, in order, and
	// last when it last wrote one.
	written []string
	last    time.Time
}

// startStandInLogger starts the stand-in for the logger of d. It stops
// when the test ends, unless the test stopped it before.
func startStandInLogger(t *testing.T, d *device) *standInLogger {
	t.Helper()
	if err := os.MkdirAll(d.ArchiveDir, 0o755); err != nil {
		t.Fatalf("make the archive directory: %v", err)
	}
	l := &standInLogger{d: d, stop: make(chan struct{}), done: make(chan struct{})}
	go l.run(t)
	t.Cleanup(l.Stop)
	return l
}

func (l *standInLogger) run(t *testing.T) {
	defer close(l.done)
	rolls := 0
	next := time.Now()
	for {
		select {
		case <-l.stop:
			return
		case <-time.After(50 * time.Millisecond):
		}
		state, _ := os.ReadFile(filepath.Join(l.d.StandIns, ".state-pmlogger.service"))
		if strings.TrimSpace(string(state)) != "active" {
			continue
		}
		asked := 0
		for _, call := range standInCalls(t, l.d.StandIns) {
			if call == rollCall {
				asked++
			}
		}
		if asked == rolls && time.Now().Before(next) {
			continue
		}
		rolls, next = asked, time.Now().Add(time.Second)
		l.write(t)
	}
}

// write writes the next archive of 1 MB.
func (l *standInLogger) write(t *testing.T) {
	l.mu.Lock()
	defer l.mu.Unlock()
	base := fmt.Sprintf("20261213.10.%04d", len(l.written))
	for part, size := range map[string]int64{"meta": 0, "index": 0, "0": 1_000_000} {
		path := filepath.Join(l.d.ArchiveDir, base+"."+part)
		f, err := os.Create(path)
		if err == nil {
			err = f.Truncate(size)
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
		}
		if err != nil {
			t.Errorf("the stand-in for the logger: %v", err)
			return
		}
	}
	l.written = append(l.written, base)
	l.last = time.Now()
}

// Stop stops the stand-in for the logger and waits until it has.
func (l *standInLogger) Stop() {
	select {
	case <-l.stop:
	default:
		close(l.stop)
	}
	<-l.done
}

// Holding returns what the directory holds while the logger writes
// nothing: the base names of its archives, in the order they were written,
// how many bytes its files take together, the names of every archive the
// logger wrote, in order, and when it last wrote one.
func (l *standInLogger) Holding(t *testing.T) (left []string, bytes int64, written []string, last time.Time) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	entries, err := os.ReadDir(l.d.ArchiveDir)
	if err != nil {
		t.Fatalf("read the archive directory: %v", err)
	}
	bases := map[string]bool{}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		bytes += info.Size()
		bases[strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))] = true
	}
	for _, base := range l.written {
		if bases[base] {
			left = append(left, base)
		}
	}
	return left, bytes, slices.Clone(l.written), l.last
}

// collectionShown returns the entry metrics.qm `fleetctl device show`
// prints of the device.
func collectionShown(t *testing.T, c *cloud, did string) map[string]any {
	t.Helper()
	metrics, _ := showMetrics(t, c, did).Actual["metrics"].(map[string]any)
	entry, _ := metrics["qm"].(map[string]any)
	return entry
}

func TestAnOperatorSeesTheRecordingCutBackToItsLimitWhileOnAndGoneOnceItPassesItsAgeAfterOff(t *testing.T) {
	c := startCloud(t)
	c.CreateRelease(t, "r1", "a")
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c, "--health-timeout-seconds", "3",
		"--metrics-max-megabytes", "12", "--metrics-max-age-seconds", "20", "--metrics-look-seconds", "1")
	d.KeepPCPUnitStates(t)
	takenIn(t, c, d.DID, reconcileLimit)
	before := len(d.StandInCalls(t))
	logger := startStandInLogger(t, d)

	waited := func(args ...string) metricsWaited {
		t.Helper()
		command := "fleetctl device metrics " + strings.Join(args, " ") + " --wait 60"
		stdout, exit, took := c.FleetctlWaiting(t, append(append([]string{"device", "metrics"}, args...), "--wait", "60")...)
		if exit != 0 || took > 60*time.Second {
			t.Fatalf("%s exited %d after %s, want 0 within 60 s; it printed %s", command, exit, took.Round(time.Millisecond), stdout)
		}
		var printed struct {
			Devices []metricsWaited `json:"devices"`
		}
		testutil.DecodeOneJSON(t, stdout, &printed)
		if len(printed.Devices) != 1 {
			t.Fatalf("%s printed the devices %+v, want %s alone", command, printed.Devices, d.DID)
		}
		return printed.Devices[0]
	}

	active := collectionEntry("active", float64(1), nil)
	if on := waited("enable", d.DID, "--interval", "1"); !on.Done || !reflect.DeepEqual(on.Metrics, active) {
		t.Fatalf("the enable printed %+v, want done with the metrics %v", on, active)
	}

	// For 15 s the logger writes an archive of 1 MB a second: the directory
	// never holds more than 12 MB, and the collection stays Active.
	const limit = 12_000_000
	began := time.Now()
	for tick := 0; time.Since(began) < 15*time.Second; tick++ {
		if _, bytes, _, _ := logger.Holding(t); bytes > limit {
			t.Fatalf("after %s the archive directory holds %d bytes, more than %d", time.Since(began).Round(time.Millisecond), bytes, limit)
		}
		if tick%10 == 0 {
			if shown := collectionShown(t, c, d.DID); !reflect.DeepEqual(shown, active) {
				t.Fatalf("after %s fleetctl device show prints actual.metrics.qm %v, want %v", time.Since(began).Round(time.Millisecond), shown, active)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	left, _, written, _ := logger.Holding(t)
	if len(written) < 10 {
		t.Fatalf("the stand-in for the logger wrote %d archives in 15 s, want 10 or more", len(written))
	}
	if len(left) == 0 || !slices.Equal(left, written[len(written)-len(left):]) {
		t.Errorf("of the archives %v the directory holds %v, want the youngest", written, left)
	}
	calls := d.StandInCalls(t)[before:]
	for _, call := range calls {
		if call == "systemctl stop pmlogger.service" || call == "systemctl restart --no-block pmlogger.service" {
			t.Errorf("while collection was on the stand-ins were told %q", call)
		}
	}

	inactive := collectionEntry("inactive", nil, nil)
	if off := waited("disable", d.DID); !off.Done || !reflect.DeepEqual(off.Metrics, inactive) {
		t.Fatalf("the disable printed %+v, want done with the metrics %v", off, inactive)
	}
	// The logger is stopped: what it wrote stays until it is 20 s old.
	left, _, _, last := logger.Holding(t)
	if len(left) == 0 {
		t.Fatalf("right after the disable the archive directory holds no archive")
	}
	eventually(t, 30*time.Second, func() string {
		if left, _, _, _ := logger.Holding(t); len(left) != 0 {
			return fmt.Sprintf("the archive directory still holds %v", left)
		}
		return ""
	})
	if gone := time.Since(last); gone > 25*time.Second {
		t.Errorf("the archives were gone %s after the last was written, want within 25 s", gone.Round(time.Millisecond))
	}
	if shown := collectionShown(t, c, d.DID); !reflect.DeepEqual(shown, inactive) {
		t.Errorf("after the disable fleetctl device show prints actual.metrics.qm %v, want %v", shown, inactive)
	}
	for _, line := range qm.Events("metrics-failed", nil) {
		t.Errorf("the app agent logged %s", line.Text)
	}
	noneDropped(t, c, qm)
}

// loggerQuestion is the call with which the host agent asks the host's
// systemctl whether the host's logger runs.
const loggerQuestion = "systemctl is-active pmlogger.service"

// connectedDeviceWithHostMetrics starts a device as connectedDevice does,
// from an image whose host-metrics file holds value and on a host whose
// systemctl says that the host's logger is active, and returns it with its
// app agent once the agent is connected.
func connectedDeviceWithHostMetrics(t *testing.T, c *cloud, value string) (*device, *process) {
	t.Helper()
	d := newDevice(t)
	d.SetHostMetrics(t, value)
	d.AnswerHostStandIn(t, loggerQuestion, 0, "active")
	d.WriteSeed(t, c.Endpoint, c.CAFile, c.Token(t).Token)
	d.StartHost(t)
	qm := d.StartQM(t, "--outcome-interval-seconds", "1")
	qm.Wait(t, requestLimit, "enrollment-requested", nil)
	c.Fleetctl(t, "enrollment", "approve", d.DID)
	qm.Wait(t, connectLimit, "connected", map[string]any{"did": d.DID})
	return d, qm
}

// showsMetrics waits until `fleetctl device show` prints actual.metrics of
// the device as want, for at most 30 s.
func showsMetrics(t *testing.T, c *cloud, d *device, what string, want map[string]any) {
	t.Helper()
	eventually(t, 30*time.Second, func() string {
		if shown := showMetrics(t, c, d.DID).Actual["metrics"]; !reflect.DeepEqual(shown, any(want)) {
			return fmt.Sprintf("%s: fleetctl device show prints actual.metrics %v, want %v", what, shown, want)
		}
		return ""
	})
}

func TestAnOperatorSeesInTheInventoryWhetherTheHostOfEachDeviceRecords(t *testing.T) {
	c := startCloud(t)
	on, onQM := connectedDeviceWithHostMetrics(t, c, "on")
	off, offQM := connectedDeviceWithHostMetrics(t, c, "off")
	qm := collectionEntry("inactive", nil, nil)
	host := func(state string) map[string]any {
		return map[string]any{"qm": qm, "host": map[string]any{"state": state}}
	}

	showsMetrics(t, c, on, "the device built with host metrics", host("active"))
	showsMetrics(t, c, off, "the device built without", host("inactive"))

	// The host's logger stops.
	on.AnswerHostStandIn(t, loggerQuestion, 3, "inactive")
	showsMetrics(t, c, on, "after its logger stopped", host("inactive"))

	for _, call := range off.HostStandInCalls(t) {
		if strings.Contains(call, "pmlogger.service") {
			t.Errorf("the host agent of the device built without host metrics ran %q", call)
		}
	}
	asked := 0
	for _, call := range on.HostStandInCalls(t) {
		if strings.Contains(call, "pmlogger.service") || strings.Contains(call, "pmcd.service") {
			if call != loggerQuestion {
				t.Errorf("the host agent of the device built with host metrics ran %q", call)
			}
			asked++
		}
	}
	if asked == 0 {
		t.Errorf("the host agent of the device built with host metrics never asked %q", loggerQuestion)
	}
	for _, d := range []*device{on, off} {
		for _, call := range d.HostStandInCalls(t) {
			for _, verb := range []string{"start", "stop", "restart", "enable", "disable"} {
				if strings.HasPrefix(call, "systemctl "+verb+" ") {
					t.Errorf("the host agent of %s ran %q", d.DID, call)
				}
			}
		}
	}
	noneDropped(t, c, onQM)
	noneDropped(t, c, offQM)
}
