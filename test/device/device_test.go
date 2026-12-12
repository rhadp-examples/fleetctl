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
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	// startLimit is how long a device program has to log its start.
	startLimit = 10 * time.Second
	// stopLimit is how long a device program has to end after SIGTERM.
	stopLimit = 5 * time.Second
)

// device is one test's device: a directory with what the device programs
// read and write, as testkit's Device is for the Rust tests.
type device struct {
	// DID is the device's id, the content of its machine-id file.
	DID string
	// Dir is the device's directory. It is under /tmp, so that the socket
	// paths stay within a Unix socket's limit.
	Dir string
	// SeedDir is where the QM agent reads its seed, and StateDir where it
	// keeps its key and certificate.
	SeedDir  string
	StateDir string
}

// newDevice makes a device with a DID of its own and the device-type file of
// an image of deviceType. It has no seed and runs no program yet; its
// directory is removed when the test ends.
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
	}
	d.write(t, d.path("machine-id"), d.DID+"\n", 0o444)
	d.write(t, d.path("device-type"), deviceType+"\n", 0o644)
	return d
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

// State reads a file of the QM agent's state directory, and fails the test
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

// HasState says whether the QM agent's state directory holds the file name.
func (d *device) HasState(name string) bool {
	_, err := os.Stat(filepath.Join(d.StateDir, name))
	return err == nil
}

// StartHost starts the device's host side, the device-state service and the
// host agent, waits until both have logged their start, and returns them.
// They stop when the test ends, unless the test stopped them before.
func (d *device) StartHost(t *testing.T) (state, host *process) {
	t.Helper()
	state = start(t, "device-state", "serve", "--socket", d.path("d.sock"))
	state.Wait(t, startLimit, "started", nil)
	host = start(t, "host-agent",
		"--socket", d.path("l.sock"),
		"--device-state-socket", d.path("d.sock"),
		"--machine-id-file", d.path("machine-id"),
		"--device-type-file", d.path("device-type"))
	host.Wait(t, startLimit, "started", nil)
	return state, host
}

// StartQM starts the QM agent on the device's socket, seed and state
// directory, with args after them: the waits a test shortens. It is stopped
// when the test ends, unless the test stopped it before.
func (d *device) StartQM(t *testing.T, args ...string) *process {
	t.Helper()
	return start(t, "qm-agent", append([]string{
		"--socket", d.path("l.sock"), "--seed-dir", d.SeedDir, "--state-dir", d.StateDir,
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
	build(t)
	p := &process{name: name, cmd: exec.Command(program(name), args...), read: make(chan struct{}), done: make(chan struct{})}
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
