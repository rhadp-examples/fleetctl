package device_test

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/testutil"
)

const (
	// startLimit is how long a device program has to log its start.
	startLimit = 10 * time.Second
	// stopLimit is how long a device program has to end after SIGTERM.
	stopLimit = 5 * time.Second
)

// What a new device's stand-in for bootc names: the booted image and the one
// to roll back to, each with its digest and its version, and no staged one.
const (
	bootedImage     = "ghcr.io/ns/os:2"
	bootedDigest    = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	bootedVersion   = "2.0"
	rollbackImage   = "ghcr.io/ns/os:1"
	rollbackDigest  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	rollbackVersion = "1.0"
)

// bootcSlot is what `bootc status --json` prints for a slot that holds an
// image: the part of it the host agent reads, among what else bootc prints
// there.
func bootcSlot(image, digest, version string) map[string]any {
	return map[string]any{
		"image": map[string]any{
			"image":        map[string]any{"image": image, "transport": "registry"},
			"version":      version,
			"timestamp":    "2026-01-01T00:00:00Z",
			"imageDigest":  digest,
			"architecture": "arm64",
		},
		"cachedUpdate": nil, "incompatible": false, "pinned": false,
		"store": "ostreeContainer", "ostree": map[string]any{"checksum": "0f", "deploySerial": 0},
	}
}

// bootcStatus is what `bootc status --json` prints for a host with these
// three slots, each nil or a bootcSlot.
func bootcStatus(booted, staged, rollback map[string]any) string {
	slot := func(s map[string]any) any {
		if s == nil {
			return nil
		}
		return s
	}
	status, err := json.Marshal(map[string]any{
		"apiVersion": "org.containers.bootc/v1", "kind": "BootcHost",
		"metadata": map[string]any{"name": "host"},
		"spec":     map[string]any{"image": nil, "bootOrder": "default"},
		"status": map[string]any{
			"staged": slot(staged), "booted": slot(booted), "rollback": slot(rollback),
			"rollbackQueued": false, "type": "bootcHost",
		},
	})
	if err != nil {
		panic(err)
	}
	return string(status)
}

// printing is a shell script that prints text and exits 0: a stand-in for a
// program whose answer a test chooses.
func printing(text string) string {
	return "#!/bin/sh\ncat <<'END_OF_ANSWER'\n" + text + "\nEND_OF_ANSWER\n"
}

// standInFile reads a file of the stand-ins for the programs the agents run
// from testkit, which holds them once for the Rust tests and these.
func standInFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), "crates", "testkit", "src", name))
	if err != nil {
		t.Fatalf("read the stand-ins' %s: %v", name, err)
	}
	return string(raw)
}

// standIn is what the device's stand-ins for QM's podman and systemctl and
// for the host's bootc, systemctl and skopeo are, the same as testkit's for
// the Rust tests: it appends its name and its
// arguments to the record beside it, and answers with the row of the table
// whose call is the longest that begins this one, argument by argument. A
// row is an exit code, a delay in seconds, the call and a line of output,
// separated by tabs. A call without a row exits 0 and prints nothing.
func standIn(t *testing.T) string {
	t.Helper()
	return standInFile(t, "standin.sh")
}

// standInDefaults is the table of a new device's stand-ins: everything
// succeeds, a unit is active, and no image is in the storage yet.
func standInDefaults(t *testing.T) string {
	t.Helper()
	return standInFile(t, "standin-defaults.tsv")
}

// device is one test's device: a directory with what the device programs
// read and write, as testkit's Device is for the Rust tests.
type device struct {
	// DID is the device's id, the content of its machine-id file.
	DID string
	// Dir is the device's directory. It is under /tmp, so that the socket
	// paths stay within a Unix socket's limit.
	Dir string
	// SeedDir is where the app agent reads its seed, and StateDir where it
	// keeps its key and certificate.
	SeedDir  string
	StateDir string
	// UnitsDir is QM's units directory, empty on a new device, and StandIns
	// the directory of the stand-ins for QM's podman and systemctl, which is
	// first on the app agent's PATH.
	UnitsDir string
	StandIns string
	// ArchiveDir is where the app agent looks at the recording's archives in
	// place of QM's /var/log/pcp/pmlogger/fleet, so that no test reads or
	// deletes the machine's own. A new device does not have it.
	ArchiveDir string
	// HostStandIns is the directory of the stand-ins for the host's bootc,
	// systemctl and skopeo, which the host agent is told one by one, and
	// HostStateDir where the host agent keeps its state, which it makes
	// itself.
	HostStandIns string
	HostStateDir string
	// DeviceState and HostAgent are the device's host side as it was last
	// started, nil before.
	DeviceState *process
	HostAgent   *process
}

// newDevice makes a device with a DID of its own, the device-type file of
// an image of deviceType, a boot id of its host, and stand-ins for the host's bootc, systemctl and
// skopeo that record their calls and answer from a table: `bootc status`
// names bootedImage as booted, rollbackImage as the rollback and no staged
// image, `systemctl is-active` calls QM active, and every other call exits 0
// and prints nothing. For the app agent it has
// an empty units directory and stand-ins for QM's podman and systemctl that
// succeed at everything and record their calls. It has no seed and runs no
// program yet; its directory is removed when the test ends.
func newDevice(t *testing.T) *device {
	t.Helper()
	build(t)
	dir, err := os.MkdirTemp("/tmp", "dev")
	if err != nil {
		t.Fatalf("make the device's directory: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		t.Fatalf("make a DID: %v", err)
	}
	d := &device{
		DID: hex.EncodeToString(id), Dir: dir,
		SeedDir: filepath.Join(dir, "seed"), StateDir: filepath.Join(dir, "state"),
		UnitsDir: filepath.Join(dir, "units"), StandIns: filepath.Join(dir, "qm"),
		ArchiveDir:   filepath.Join(dir, "archives"),
		HostStandIns: filepath.Join(dir, "host"), HostStateDir: filepath.Join(dir, "host-state"),
	}
	if err := os.Mkdir(d.UnitsDir, 0o755); err != nil {
		t.Fatalf("make the units directory: %v", err)
	}
	for _, name := range []string{"podman", "systemctl"} {
		d.write(t, filepath.Join(d.StandIns, name), standIn(t), 0o755)
	}
	d.write(t, filepath.Join(d.StandIns, ".calls"), "", 0o644)
	d.write(t, filepath.Join(d.StandIns, ".answers"), standInDefaults(t), 0o644)
	d.write(t, d.path("machine-id"), d.DID+"\n", 0o444)
	d.write(t, d.path("device-type"), deviceType+"\n", 0o644)
	d.NewBootID(t)
	for _, name := range []string{"bootc", "systemctl", "skopeo"} {
		d.write(t, filepath.Join(d.HostStandIns, name), standIn(t), 0o755)
	}
	d.write(t, filepath.Join(d.HostStandIns, ".calls"), "", 0o644)
	d.write(t, filepath.Join(d.HostStandIns, ".answers"), standInDefaults(t), 0o644)
	d.AnswerHostStandIn(t, "bootc status", 0, bootcStatus(
		bootcSlot(bootedImage, bootedDigest, bootedVersion), nil,
		bootcSlot(rollbackImage, rollbackDigest, rollbackVersion)))
	return d
}

// NewBootID gives the host of the device another boot id, as a reboot does:
// the one line of the file the host agent reads it from, which is the
// kernel's /proc/sys/kernel/random/boot_id on a device.
func (d *device) NewBootID(t *testing.T) {
	t.Helper()
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		t.Fatalf("make a boot id: %v", err)
	}
	d.write(t, d.path("boot-id"), hex.EncodeToString(id)+"\n", 0o644)
}

// SetBootc makes script the whole of the device's stand-in for bootc, which
// then records nothing and reads no table: what the host agent runs with
// `status --json`.
func (d *device) SetBootc(t *testing.T, script string) {
	t.Helper()
	d.script(t, filepath.Join(d.HostStandIns, "bootc"), script)
}

// SetSystemctl makes script the whole of the device's stand-in for the
// host's systemctl, which then records nothing and reads no table: what the
// host agent runs with `is-active qm.service`.
func (d *device) SetSystemctl(t *testing.T, script string) {
	t.Helper()
	d.script(t, filepath.Join(d.HostStandIns, "systemctl"), script)
}

// script writes a script that can be run and puts it at path in one step: a
// host agent that runs it meanwhile runs the old one or the new one, never
// half of either.
func (d *device) script(t *testing.T, path, script string) {
	t.Helper()
	d.write(t, d.path(".script"), script, 0o755)
	if err := os.Rename(d.path(".script"), path); err != nil {
		t.Fatalf("put the script at %s: %v", path, err)
	}
}

// StandInCalls returns every call of the stand-ins for QM's podman and
// systemctl so far, in order: the program's name and its arguments,
// separated by one space each.
func (d *device) StandInCalls(t *testing.T) []string {
	t.Helper()
	return standInCalls(t, d.StandIns)
}

// HostStandInCalls returns every call of the stand-ins for the host's bootc,
// systemctl and skopeo so far, as StandInCalls does for QM's.
func (d *device) HostStandInCalls(t *testing.T) []string {
	t.Helper()
	return standInCalls(t, d.HostStandIns)
}

// standInCalls reads the record of the stand-ins in dir.
func standInCalls(t *testing.T, dir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, ".calls"))
	if err != nil {
		t.Fatalf("read the stand-ins' record: %v", err)
	}
	record := strings.TrimSuffix(string(raw), "\n")
	if record == "" {
		return nil
	}
	return strings.Split(record, "\n")
}

// AnswerStandIn makes every call of a stand-in for QM's programs that begins
// with call, the program's name and its leading arguments (`podman pull`),
// exit with code after printing output as one line, or nothing when it is
// empty. Of two rows that begin a call the longer one answers it.
func (d *device) AnswerStandIn(t *testing.T, call string, code int, output string) {
	t.Helper()
	d.answer(t, d.StandIns, call, code, output)
}

// AnswerHostStandIn is AnswerStandIn for the stand-ins for the host's bootc,
// systemctl and skopeo (`bootc switch`, `skopeo inspect`).
func (d *device) AnswerHostStandIn(t *testing.T, call string, code int, output string) {
	t.Helper()
	d.answer(t, d.HostStandIns, call, code, output)
}

// answer writes a row into the table of the stand-ins in dir.
func (d *device) answer(t *testing.T, dir, call string, code int, output string) {
	t.Helper()
	table := filepath.Join(dir, ".answers")
	raw, err := os.ReadFile(table)
	if err != nil {
		t.Fatalf("read the stand-ins' table: %v", err)
	}
	var rows []string
	for _, row := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		if fields := strings.Split(row, "\t"); len(fields) >= 3 && fields[2] != call {
			rows = append(rows, row)
		}
	}
	rows = append(rows, strings.Join([]string{strconv.Itoa(code), "0", call, output}, "\t"))
	// In one step: a stand-in that reads the table meanwhile reads the old
	// one or the new one.
	d.write(t, table+".new", strings.Join(rows, "\n")+"\n", 0o644)
	if err := os.Rename(table+".new", table); err != nil {
		t.Fatalf("put the stand-ins' table in its place: %v", err)
	}
}

// Set sets signals of the device with `device-state set`, each a name=value.
func (d *device) Set(t *testing.T, pairs ...string) {
	t.Helper()
	args := append(append([]string{"set"}, pairs...), "--socket", d.path("d.sock"))
	if out, err := exec.Command(program("device-state"), args...).CombinedOutput(); err != nil {
		t.Fatalf("device-state set %s: %v: %s", strings.Join(pairs, " "), err, out)
	}
}

func (d *device) path(name string) string { return filepath.Join(d.Dir, name) }

func (d *device) write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("make %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// WriteSeed gives the device its seed: the fleet service's endpoint, the CA
// certificate of caFile and an enrollment token, as a device's first boot
// copies them.
func (d *device) WriteSeed(t *testing.T, endpoint, caFile, token string) {
	t.Helper()
	ca, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatalf("read the CA certificate: %v", err)
	}
	d.write(t, filepath.Join(d.SeedDir, "endpoint"), endpoint+"\n", 0o644)
	d.write(t, filepath.Join(d.SeedDir, "ca.crt"), string(ca), 0o644)
	d.write(t, filepath.Join(d.SeedDir, "token"), token+"\n", 0o600)
}

// State reads a file of the app agent's state directory, and fails the test
// when it is missing or readable by anyone but its owner.
func (d *device) State(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join(d.StateDir, name)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("the state directory holds no %s: %v", name, err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("%s has the mode %04o, want 0600", path, mode)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

// HasState says whether the app agent's state directory holds the file name.
func (d *device) HasState(name string) bool {
	_, err := os.Stat(filepath.Join(d.StateDir, name))
	return err == nil
}

// StartHost starts the device's host side, the device-state service and the
// host agent, waits until both have logged their start, and returns them.
// They stop when the test ends, unless the test stopped them before.
func (d *device) StartHost(t *testing.T) (state, host *process) {
	t.Helper()
	return d.StartDeviceState(t), d.StartHostAgent(t)
}

// StartDeviceState starts the device-state service on the device's socket
// for it and waits until it has logged its start. It stops when the test
// ends, unless the test stopped it before.
func (d *device) StartDeviceState(t *testing.T) *process {
	t.Helper()
	d.DeviceState = start(t, "device-state", "serve", "--socket", d.path("d.sock"))
	d.DeviceState.Wait(t, startLimit, "started", nil)
	return d.DeviceState
}

// SetHostMetrics writes the file that says whether the device's image was
// built with host metrics, value on one line (`on` or `off`), as the image
// holds it at /usr/lib/fleet/host-metrics. A new device has none, and the
// host agent reads it once, when it starts.
func (d *device) SetHostMetrics(t *testing.T, value string) {
	t.Helper()
	d.write(t, d.path("host-metrics"), value+"\n", 0o644)
}

// StartHostAgent starts the host agent on the device's paths, with the
// device's stand-ins for bootc, systemctl and skopeo, a state directory of
// the device's own and the device's file of its boot id, with args after them: the waits a test shortens. It
// waits until the agent has logged its start. It stops when the test ends,
// unless the test stopped it before.
func (d *device) StartHostAgent(t *testing.T, args ...string) *process {
	t.Helper()
	d.HostAgent = start(t, "host-agent", append([]string{
		"--socket", d.path("l.sock"),
		"--device-state-socket", d.path("d.sock"),
		"--machine-id-file", d.path("machine-id"),
		"--device-type-file", d.path("device-type"),
		"--host-metrics-file", d.path("host-metrics"),
		"--bootc", filepath.Join(d.HostStandIns, "bootc"),
		"--systemctl", filepath.Join(d.HostStandIns, "systemctl"),
		"--skopeo", filepath.Join(d.HostStandIns, "skopeo"),
		"--state-dir", d.HostStateDir,
		"--boot-id-file", d.path("boot-id"),
		"--auth-file", filepath.Join(d.path("ostree"), "auth.json"),
	}, args...)...)
	d.HostAgent.Wait(t, startLimit, "started", nil)
	return d.HostAgent
}

// StartQM starts the app agent on the device's socket, seed, state directory,
// units directory and archive directory, with args after them: the waits a
// test shortens. The device's stand-ins for podman and systemctl are first
// on its PATH, so that no test runs the machine's own. It is stopped when
// the test ends, unless the test stopped it before.
func (d *device) StartQM(t *testing.T, args ...string) *process {
	t.Helper()
	env := append(os.Environ(), "PATH="+d.StandIns+string(os.PathListSeparator)+os.Getenv("PATH"))
	return startWith(t, env, "app-agent", append([]string{
		"--socket", d.path("l.sock"), "--seed-dir", d.SeedDir, "--state-dir", d.StateDir,
		"--units-dir", d.UnitsDir, "--metrics-dir", d.ArchiveDir,
		"--runtime-dir", d.path("run"),
	}, args...)...)
}

// logged is one line a device program wrote to stderr.
type logged struct {
	// At is when the line arrived.
	At time.Time
	// Text is the line and Fields what it holds when it is a JSON object, as
	// every line of a device program's log is.
	Text   string
	Fields map[string]any
}

// process is a running device program and what it logged.
type process struct {
	name string
	cmd  *exec.Cmd
	// Started is when the program was started.
	Started time.Time

	mu    sync.Mutex
	lines []logged
	// read is closed when the program's stderr has ended, and done when the
	// program has; code is its exit code then, -1 when a signal ended it.
	read chan struct{}
	done chan struct{}
	code int
}

// start starts the device program name with args and collects its log. The
// program is killed when the test ends, if it still runs then.
func start(t *testing.T, name string, args ...string) *process {
	t.Helper()
	return startWith(t, nil, name, args...)
}

// startWith is start with the program's environment, the test's own when
// env is nil.
func startWith(t *testing.T, env []string, name string, args ...string) *process {
	t.Helper()
	build(t)
	p := &process{name: name, cmd: exec.Command(program(name), args...), read: make(chan struct{}), done: make(chan struct{})}
	p.cmd.Env = env
	stderr, err := p.cmd.StderrPipe()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	p.Started = time.Now()
	go func() {
		defer close(p.read)
		lines := bufio.NewScanner(stderr)
		lines.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for lines.Scan() {
			line := logged{At: time.Now(), Text: lines.Text()}
			_ = json.Unmarshal([]byte(line.Text), &line.Fields)
			p.mu.Lock()
			p.lines = append(p.lines, line)
			p.mu.Unlock()
		}
	}()
	go func() {
		// Wait closes the pipe, so the log is read to its end first.
		<-p.read
		err := p.cmd.Wait()
		var exited *exec.ExitError
		switch {
		case err == nil:
			p.code = 0
		case errors.As(err, &exited):
			p.code = exited.ExitCode()
		default:
			p.code = -1
		}
		close(p.done)
	}()
	t.Cleanup(func() {
		if p.Running() {
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	})
	return p
}

// Running says whether the program still runs.
func (p *process) Running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// Stop sends the program SIGTERM and returns its exit code, -1 when a signal
// ended it. A program that has not ended after stopLimit fails the test.
func (p *process) Stop(t *testing.T) int {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send %s SIGTERM: %v", p.name, err)
	}
	select {
	case <-p.done:
		return p.code
	case <-time.After(stopLimit):
		t.Fatalf("%s still runs %s after SIGTERM; its log:\n%s", p.name, stopLimit, p.Log())
		return -1
	}
}

// Log is everything the program logged so far.
func (p *process) Log() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	for _, line := range p.lines {
		b.WriteString(line.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

// Events returns the lines logged so far whose event is name and that hold
// every field of want, in order.
func (p *process) Events(name string, want map[string]any) []logged {
	p.mu.Lock()
	defer p.mu.Unlock()
	var found []logged
	for _, line := range p.lines {
		if line.Fields["event"] != name {
			continue
		}
		holds := true
		for key, value := range want {
			if line.Fields[key] != value {
				holds = false
			}
		}
		if holds {
			found = append(found, line)
		}
	}
	return found
}

// Wait returns the first line whose event is name and that holds every field
// of want, and fails the test when there is none within limit from now.
func (p *process) Wait(t *testing.T, limit time.Duration, name string, want map[string]any) logged {
	t.Helper()
	return p.WaitCount(t, limit, 1, name, want)[0]
}

// WaitCount returns the first count lines whose event is name and that hold
// every field of want, and fails the test when there are fewer within limit
// from now.
func (p *process) WaitCount(t *testing.T, limit time.Duration, count int, name string, want map[string]any) []logged {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		if found := p.Events(name, want); len(found) >= count {
			return found[:count]
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s logged fewer than %d lines with the event %s and %v within %s; its log:\n%s",
				p.name, count, name, want, limit, p.Log())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// eventually polls check until it returns "", and fails the test with what
// it last returned when it has not within limit.
func eventually(t *testing.T, limit time.Duration, check func() string) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		missing := check()
		if missing == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %s: %s", limit, missing)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// backOffLate is how much later than its wait an attempt may be seen: the
// agent never tries before its wait is over, and on a loaded machine the
// attempt itself and the reading of its line take time.
const backOffLate = 3 * time.Second

// waitedBackOff fails t unless gap, the time between two lines of an agent
// that waited want seconds between them, shows that wait. A line's time is
// when the test read it, so a gap may be a little short of the wait; it is
// not held to the wait from above beyond backOffLate. What the waits are is
// asserted from the `retry_seconds` the agent logs, not from the clock.
func waitedBackOff(t *testing.T, what string, gap time.Duration, want float64) {
	t.Helper()
	wait := time.Duration(want * float64(time.Second))
	if gap < wait-500*time.Millisecond || gap > wait+backOffLate {
		t.Errorf("%s came %s after the one before, want %v s, at most %s late", what, gap, want, backOffLate)
	}
}
