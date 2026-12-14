package devkit_test

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/devkit"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/local"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/testutil"
)

// localFleet is a fleet service as `make cloud-up` leaves one: behind a TLS
// proxy whose certificate is of the CA in a state directory.
type localFleet struct {
	svc      *fleetdtest.Service
	stateDir string
	tlsPort  int
}

// startLocalFleet starts a fleet service behind a TLS proxy on a free
// loopback port, with a new CA in a new state directory. Both stop when the
// test ends.
func startLocalFleet(t *testing.T) *localFleet {
	t.Helper()
	svc := fleetdtest.Start(t)
	stateDir := t.TempDir()
	ca := newCA(t, stateDir)
	return &localFleet{svc: svc, stateDir: stateDir, tlsPort: serveTLS(t, svc, ca)}
}

// newCA writes a new CA to dir as a state directory holds it.
func newCA(t *testing.T, dir string) *pki.KeyPair {
	t.Helper()
	ca, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatalf("make CA: %v", err)
	}
	if err := ca.Write(filepath.Join(dir, local.CACertFile), filepath.Join(dir, local.CAKeyFile)); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	return ca
}

// serveTLS puts a TLS proxy with a server certificate of ca in front of svc,
// on a free loopback port, which it returns. The proxy stops when the test
// ends.
func serveTLS(t *testing.T, svc *fleetdtest.Service, ca *pki.KeyPair) int {
	t.Helper()
	cert, err := pki.NewServerCert(ca, time.Now(), []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make server certificate: %v", err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, local.ServerCertFile), filepath.Join(dir, local.ServerKeyFile)
	if err := cert.Write(certFile, keyFile); err != nil {
		t.Fatalf("write server certificate: %v", err)
	}
	proxy, err := local.ListenProxy(local.ProxyOptions{
		Listen:   "127.0.0.1:0",
		Upstream: strings.TrimPrefix(svc.URL, "http://"),
		CertFile: certFile,
		KeyFile:  keyFile,
		// A caller that does not trust the certificate is part of a test.
		ErrorLog: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- proxy.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = proxy.Shutdown(ctx)
		if err := <-served; err != nil {
			t.Errorf("the TLS proxy: %v", err)
		}
	})
	_, port, err := net.SplitHostPort(proxy.Addr())
	if err != nil {
		t.Fatalf("proxy address %q: %v", proxy.Addr(), err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("proxy port %q: %v", port, err)
	}
	return n
}

// credential makes a user of the fleet service and returns a token of theirs
// that carries permissions.
func (f *localFleet) credential(t *testing.T, permissions ...string) string {
	t.Helper()
	return f.svc.CreateToken(t, f.svc.CreateLocalUser(t, "operator"), permissions...)
}

// tokenStates are the states of the enrollment tokens the fleet service
// holds.
func (f *localFleet) tokenStates(t *testing.T) []string {
	t.Helper()
	status, raw := f.svc.Do(t, http.MethodGet, "/api/v1/enrollment-tokens", f.svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list enrollment tokens: status %d: %s", status, raw)
	}
	var page struct {
		Items []struct {
			State string `json:"state"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, raw, &page)
	var states []string
	for _, item := range page.Items {
		states = append(states, item.State)
	}
	return states
}

// vmUpArgs are the arguments of a `devkit vm up` of count devices of demo-a
// against f. The run watches its devices for a second and not for the five
// of the default: the stand-ins for air that stay have started within
// milliseconds, and every test that starts devices would wait the rest out.
func (f *localFleet) vmUpArgs(count string) []string {
	return []string{"vm", "up", "--start-watch-seconds", "1", "--count", count, "--device-type", "demo-a",
		"--state-dir", f.stateDir, "--tls-port", strconv.Itoa(f.tlsPort)}
}

// qemuName is the QEMU binary of the machine the tests run on.
func qemuName() string { return "qemu-system-" + imageArch() }

// standInQEMU writes a script named as QEMU's binary into a new directory,
// to be put on PATH, and returns the directory. Nothing starts it: devkit
// asks only whether it is there, and air is a stand-in too.
func standInQEMU(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, qemuName()), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write QEMU stand-in: %v", err)
	}
	return dir
}

// standInAir writes a script that stands in for air and returns its path and
// the log it appends each call's arguments to. It prints a line as a booting
// device does and stays until it is stopped, with a child as air has QEMU;
// a call whose arguments hold failFor, when that is not empty, prints why and
// exits 1 a second later, when the other calls have noted their processes.
// Every process it started is killed when the test ends.
func standInAir(t *testing.T, failFor string) (air, callLog string) {
	t.Helper()
	return standInAirDeafTo(t, failFor, "")
}

// standInAirDeafTo is standInAir where a call whose arguments hold deafFor,
// when that is not empty, ignores SIGTERM, and its child with it. Every other
// call ends at SIGTERM as air does: it notes its process id in the log
// terminatedBy reads and takes its child along. The child does not hold the
// process id file open, as QEMU does not hold air's.
func standInAirDeafTo(t *testing.T, failFor, deafFor string) (air, callLog string) {
	t.Helper()
	dir := t.TempDir()
	callLog = filepath.Join(dir, "calls.log")
	air = filepath.Join(dir, "air")
	fail := ""
	if failFor != "" {
		fail = "case \"$*\" in *'" + failFor + "'*) sleep 1; echo 'air: no firmware found' >&2; exit 1 ;; esac\n"
	}
	deaf := ""
	if deafFor != "" {
		deaf = "case \"$*\" in *'" + deafFor + "'*) trap '' TERM ;; esac\n"
	}
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> '" + callLog + "'\n" +
		"echo \"air: booting $*\"\n" +
		fail +
		"trap 'echo $$ >> \"" + callLog + ".terminated\"; kill $child 2>/dev/null; exit 143' TERM\n" +
		deaf +
		"sleep 300 3>&- &\n" +
		"child=$!\n" +
		"echo \"$$ $child\" >> '" + callLog + ".pids'\n" +
		"wait\n"
	if err := os.WriteFile(air, []byte(script), 0o755); err != nil {
		t.Fatalf("write air stand-in: %v", err)
	}
	t.Cleanup(func() {
		for _, p := range airProcesses(t, callLog) {
			// The group first, which is the stand-in's own when it leads a
			// session, then each process, whatever group it is in.
			_ = syscall.Kill(-p.air, syscall.SIGKILL)
			_ = syscall.Kill(p.air, syscall.SIGKILL)
			_ = syscall.Kill(p.child, syscall.SIGKILL)
		}
	})
	return air, callLog
}

// terminatedBy are the process ids of the air stand-ins that ended at a
// SIGTERM.
func terminatedBy(t *testing.T, callLog string) []int {
	t.Helper()
	var pids []int
	for _, line := range logged(t, callLog+".terminated") {
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil {
			t.Fatalf("the air stand-in noted the SIGTERM of %q", line)
		}
		pids = append(pids, pid)
	}
	return pids
}

// recordedPID is the process id the device with the index i has in its
// process id file under dir.
func recordedPID(t *testing.T, dir string, i int) int {
	t.Helper()
	pidFile := filepath.Join(dir, ".vms", strconv.Itoa(i), "pid")
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, pidFile)))
	if err != nil || pid <= 1 {
		t.Fatalf("%s records %q, want a process id", pidFile, readFile(t, pidFile))
	}
	return pid
}

// listed is a device as `devkit vm list` prints one, decoded: did is the
// device's DID, or nil while its serial log names none.
func listed(index int, did any, state string) map[string]any {
	return map[string]any{
		"index":    float64(index),
		"did":      did,
		"state":    state,
		"ssh_port": float64(2221 + index),
		"log":      ".vms/" + strconv.Itoa(index) + "/serial.log",
	}
}

// devicesOf decodes what `devkit vm list` printed: one JSON array and
// nothing else.
func devicesOf(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	var devices []map[string]any
	dec := json.NewDecoder(strings.NewReader(stdout))
	if err := dec.Decode(&devices); err != nil {
		t.Fatalf("stdout is no JSON array (%v): %q", err, stdout)
	}
	if dec.More() {
		t.Fatalf("stdout holds more than one JSON array: %q", stdout)
	}
	if devices == nil {
		t.Fatalf("stdout is null, want an array: %q", stdout)
	}
	return devices
}

// airProcess is a stand-in for air that stays: its process and the child
// it started.
type airProcess struct{ air, child int }

// airProcesses are the stand-ins for air that stay, as each noted itself
// once it had started its child.
func airProcesses(t *testing.T, callLog string) []airProcess {
	t.Helper()
	var out []airProcess
	for _, line := range logged(t, callLog+".pids") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("the air stand-in noted %q, want two process ids", line)
		}
		var p airProcess
		var err1, err2 error
		p.air, err1 = strconv.Atoi(fields[0])
		p.child, err2 = strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || p.air <= 1 || p.child <= 1 {
			t.Fatalf("the air stand-in noted the process ids %q", line)
		}
		out = append(out, p)
	}
	return out
}

// alive says whether a process with the id pid exists.
func alive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// goneWithin waits until none of pids exists, at most for d, and returns the
// ones that still do.
func goneWithin(pids []int, d time.Duration) []int {
	deadline := time.Now().Add(d)
	for {
		var left []int
		for _, pid := range pids {
			if alive(pid) {
				left = append(left, pid)
			}
		}
		if len(left) == 0 || time.Now().After(deadline) {
			return left
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// vmEnv is the environment of a `devkit vm up`: without what devkit and
// fleetctl read, with the built fleetctl and the directories of tools on
// PATH before the system's, and extra added last.
func vmEnv(t *testing.T, tools []string, extra ...string) []string {
	t.Helper()
	path := strings.Join(append(tools, fleetctlDir, "/usr/bin", "/bin"), string(os.PathListSeparator))
	var env []string
	for _, kv := range testutil.FleetctlEnv(t.TempDir()) {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains([]string{"PATH", "container", "DEVKIT_BUILDER", "DEVKIT_AIR", "XDG_CONFIG_HOME"}, name) {
			env = append(env, kv)
		}
	}
	return append(append(env, "PATH="+path), extra...)
}

// vmWorkDir makes the directory a test starts devices in: it holds the image
// of demo-a, a small file, and returns the image's path too.
func vmWorkDir(t *testing.T) (dir, image string) {
	t.Helper()
	dir = t.TempDir()
	image = filepath.Join(dir, filepath.FromSlash(imagePath("demo-a")))
	if err := os.MkdirAll(filepath.Dir(image), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(image, []byte("the image of demo-a\n"), 0o644); err != nil {
		t.Fatalf("write image: %v", err)
	}
	// An old modification time, so that a write to the image shows.
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(image, old, old); err != nil {
		t.Fatalf("set the image's time: %v", err)
	}
	return dir, image
}

// earlierLog is the serial log of a device of an earlier run.
const earlierLog = "fleet-device did=0123456789abcdef0123456789abcdef\n"

// earlierDevice leaves a device of an earlier run in dir, as .vms/1 with the
// serial log earlierLog and nothing else, and returns the log's path.
func earlierDevice(t *testing.T, dir string) string {
	t.Helper()
	log := filepath.Join(dir, ".vms", "1", "serial.log")
	if err := os.MkdirAll(filepath.Dir(log), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, []byte(earlierLog), 0o644); err != nil {
		t.Fatal(err)
	}
	return log
}

// needsTheSSHPorts skips a test that starts count devices where one of their
// SSH ports is taken on the machine, as by devices that run on it: devkit
// refuses to start a device there, and nothing a test sets changes the ports.
func needsTheSSHPorts(t *testing.T, count int) {
	t.Helper()
	if err := devkit.CheckSSHPorts(count); err != nil {
		t.Skipf("the SSH ports of %d devices are not free on this machine: %v", count, err)
	}
}

// refusedVMUp is a `devkit vm up` that a test expects to be refused before
// anything is created.
type refusedVMUp struct {
	f *localFleet
	// dir is the directory devkit ran in, and airLog the log of the air
	// stand-in it was given.
	dir, airLog string
	// wantExit and wantType are the exit code and the type of the refusal.
	wantExit int
	wantType string
}

// check asserts that the run was refused with the one line
// `devkit: <type>: ...` and the exit code, printed nothing else, started no
// device, created no enrollment token and left no .vms/.
func (r refusedVMUp) check(t *testing.T, stdout, stderr string, exit int) {
	t.Helper()
	if exit != r.wantExit {
		t.Errorf("exit = %d, want %d; stderr: %s", exit, r.wantExit, stderr)
	}
	if !strings.HasPrefix(stderr, "devkit: "+r.wantType+": ") || strings.Count(stderr, "\n") != 1 {
		t.Errorf("stderr is not the one line `devkit: %s: ...`: %s", r.wantType, stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want nothing", stdout)
	}
	if calls := logged(t, r.airLog); len(calls) != 0 {
		t.Errorf("air was called: %v", calls)
	}
	if states := r.f.tokenStates(t); len(states) != 0 {
		t.Errorf("the fleet service holds enrollment tokens: %v", states)
	}
	if _, err := os.Stat(filepath.Join(r.dir, ".vms")); !os.IsNotExist(err) {
		t.Errorf(".vms/ exists after the refusal: %v", err)
	}
}

// devkitRun is how one run of devkit ended.
type devkitRun struct {
	stdout, stderr string
	exit           int
}

// startDevkit starts devkit with args in the directory dir and returns a
// function that waits for its end. A run that has not ended after
// devkitTimeout is killed, and the test's end waits for it in any case.
func startDevkit(t *testing.T, dir string, env []string, args ...string) (wait func() devkitRun) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), devkitTimeout)
	cmd := exec.CommandContext(ctx, devkitBin, args...)
	cmd.Dir = dir
	cmd.Env = env
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start devkit %v: %v", args, err)
	}
	var ended bool
	var run devkitRun
	wait = func() devkitRun {
		if !ended {
			// The exit code says how the run ended, also for one that was killed.
			_ = cmd.Wait()
			ended = true
			run = devkitRun{stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()}
		}
		return run
	}
	t.Cleanup(func() {
		cancel()
		wait()
	})
	return wait
}

// seedOfCall is the seed directory a call of air names: the argument of
// --sharedir, or the directory of the drive QEMU is given.
func seedOfCall(t *testing.T, call string) string {
	t.Helper()
	fields := strings.Fields(call)
	for i, f := range fields {
		if f == "--sharedir" && i+1 < len(fields) {
			return fields[i+1]
		}
		if _, rest, ok := strings.Cut(f, "file.dir="); ok {
			dir, _, _ := strings.Cut(rest, ",")
			return dir
		}
	}
	t.Fatalf("the air call names no seed directory: %s", call)
	return ""
}

// readFile reads a file of a test's directory.
func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// checkDevices asserts what a `vm up` of count devices in dir left and
// started: for each device, counted from 1, its own copy of the image, its
// serial log with what air printed, its seed and one call of air with its
// SSH port and its seed directory; that no two devices share a token; and
// that the fleet service holds count tokens, all unused.
func checkDevices(t *testing.T, f *localFleet, dir, image, airLog string, count int) {
	t.Helper()
	calls := logged(t, airLog)
	if len(calls) != count {
		t.Fatalf("air was called %d times, want %d:\n%s", len(calls), count, strings.Join(calls, "\n"))
	}
	entries, err := os.ReadDir(filepath.Join(dir, ".vms"))
	if err != nil {
		t.Fatalf("read .vms/: %v", err)
	}
	// Beside the devices' directories, .vms/ holds the lock of the run.
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(entries) != count+1 || !slices.Contains(names, "lock") {
		t.Errorf(".vms/ holds %q, want the directories of %d devices and the file lock", names, count)
	}

	imageBytes := readFile(t, image)
	caPEM := readFile(t, filepath.Join(f.stateDir, local.CACertFile))
	disks, logs, ports, tokens := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i := 1; i <= count; i++ {
		// Paths as devkit names them, relative to the directory it runs in.
		vm := ".vms/" + strconv.Itoa(i)
		disk, serial := vm+"/disk.qcow2", vm+"/serial.log"
		port := strconv.Itoa(2221 + i)

		var call string
		for _, c := range calls {
			if slices.Contains(strings.Fields(c), disk) {
				call = c
			}
		}
		if call == "" {
			t.Errorf("no air call names %s:\n%s", disk, strings.Join(calls, "\n"))
			continue
		}
		if !hasWords(call, "--ssh-port", port) {
			t.Errorf("device %d: the air call does not forward SSH port %s: %s", i, port, call)
		}
		if !hasWords(call, "--nographics") {
			t.Errorf("device %d: the air call has no --nographics: %s", i, call)
		}
		seed := seedOfCall(t, call)
		if runtime.GOOS == "linux" && !hasWords(call, "--sharedir", seed) {
			t.Errorf("device %d: the air call shares no directory with --sharedir: %s", i, call)
		}
		if !filepath.IsAbs(seed) {
			t.Errorf("device %d: the seed directory %q is not an absolute path", i, seed)
		}
		want, err := os.Stat(filepath.Join(dir, vm, "seed"))
		if err != nil {
			t.Errorf("device %d: %v", i, err)
			continue
		}
		if got, err := os.Stat(seed); err != nil || !os.SameFile(got, want) {
			t.Errorf("device %d: the air call names the seed directory %q, want %s/seed (%v)", i, seed, vm, err)
		}

		if got := readFile(t, filepath.Join(dir, disk)); got != imageBytes {
			t.Errorf("device %d: disk.qcow2 is not a copy of the image", i)
		}
		if got := readFile(t, filepath.Join(dir, serial)); !strings.Contains(got, "air: booting") || !strings.Contains(got, disk) {
			t.Errorf("device %d: serial.log does not hold what its air printed: %q", i, got)
		}
		wantEndpoint := "https://10.0.2.2:" + strconv.Itoa(f.tlsPort)
		if got := readFile(t, filepath.Join(seed, "endpoint")); strings.TrimSuffix(got, "\n") != wantEndpoint {
			t.Errorf("device %d: seed/endpoint = %q, want %q", i, got, wantEndpoint)
		}
		if got := readFile(t, filepath.Join(seed, "ca.crt")); got != caPEM {
			t.Errorf("device %d: seed/ca.crt is not the state directory's CA certificate", i)
		}
		token := strings.TrimSpace(readFile(t, filepath.Join(seed, "token")))
		if token == "" {
			t.Errorf("device %d: seed/token is empty", i)
		}
		disks[disk], logs[serial], ports[port], tokens[token] = true, true, true, true
	}
	for what, distinct := range map[string]map[string]bool{"disks": disks, "serial logs": logs, "SSH ports": ports, "tokens": tokens} {
		if len(distinct) != count {
			t.Errorf("%d devices have %d different %s, want %d", count, len(distinct), what, count)
		}
	}

	states := f.tokenStates(t)
	if len(states) != count || slices.ContainsFunc(states, func(s string) bool { return s != "unused" }) {
		t.Errorf("the fleet service holds the enrollment tokens %v, want %d unused ones", states, count)
	}
}

func TestVMUpStartsEachDeviceWithItsOwnDiskLogPortAndSeed(t *testing.T) {
	needsTheSSHPorts(t, 2)
	f := startLocalFleet(t)
	dir, image := vmWorkDir(t)
	air, airLog := standInAir(t, "")
	env := vmEnv(t, []string{standInQEMU(t)},
		"DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+f.credential(t, "enrollments:write"))

	stdout, stderr, exit := runDevkit(t, dir, env, f.vmUpArgs("2")...)
	if exit != 0 {
		t.Fatalf("devkit vm up exit = %d, want 0; stderr: %s", exit, stderr)
	}
	checkDevices(t, f, dir, image, airLog, 2)

	// The command ends by printing the devices it started, as `vm list`
	// prints them: neither has written its DID to its serial log yet.
	want := []map[string]any{listed(1, nil, "Running"), listed(2, nil, "Running")}
	if got := devicesOf(t, stdout); !reflect.DeepEqual(got, want) {
		t.Errorf("devkit vm up printed\n%v\nwant\n%v", got, want)
	}
	if list, listErr, exit := runDevkit(t, dir, env, "vm", "list"); exit != 0 || list != stdout {
		t.Errorf("devkit vm list: exit %d, printed\n%s\nwant what vm up printed:\n%s\nstderr: %s", exit, list, stdout, listErr)
	}

	// The devices keep running after the command returned, each in a
	// session of its own, and each recorded by a process id file it holds
	// locked for as long as it runs.
	started := airProcesses(t, airLog)
	if len(started) != 2 {
		t.Fatalf("%d air stand-ins stay, want 2", len(started))
	}
	var leaders []string
	for _, p := range started {
		if !alive(p.air) || !alive(p.child) {
			t.Errorf("air (pid %d) or its child (pid %d) is gone after vm up returned", p.air, p.child)
			continue
		}
		if pgid, err := syscall.Getpgid(p.air); err != nil || pgid != p.air {
			t.Errorf("air (pid %d) leads no process group of its own: group %d, %v", p.air, pgid, err)
		}
		leaders = append(leaders, strconv.Itoa(p.air))
	}
	slices.Sort(leaders)
	var recorded []string
	for _, i := range []string{"1", "2"} {
		pidFile := filepath.Join(dir, ".vms", i, "pid")
		recorded = append(recorded, strings.TrimSpace(readFile(t, pidFile)))
		file, err := os.Open(pidFile)
		if err != nil {
			t.Fatalf("open %s: %v", pidFile, err)
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err == nil {
			t.Errorf("device %s: no running process holds the lock of its process id file", i)
		}
		file.Close()
	}
	slices.Sort(recorded)
	if !reflect.DeepEqual(recorded, leaders) {
		t.Errorf("the process id files record %v, want the air processes %v", recorded, leaders)
	}

	// While they exist, a second run starts nothing more.
	_, stderr, exit = runDevkit(t, dir, env, f.vmUpArgs("1")...)
	if exit != 1 || !strings.Contains(stderr, "devkit: devices-exist: ") {
		t.Errorf("a second devkit vm up: exit %d, want 1 and devices-exist; stderr: %s", exit, stderr)
	}
	checkDevices(t, f, dir, image, airLog, 2)
}

func TestVMUpGivesEightDevicesDifferentDisksLogsPortsAndTokens(t *testing.T) {
	needsTheSSHPorts(t, 8)
	f := startLocalFleet(t)
	dir, image := vmWorkDir(t)
	before, err := os.Stat(image)
	if err != nil {
		t.Fatal(err)
	}
	imageBytes := readFile(t, image)
	air, airLog := standInAir(t, "")
	env := vmEnv(t, []string{standInQEMU(t)},
		"DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+f.credential(t, "enrollments:write"))

	_, stderr, exit := runDevkit(t, dir, env, f.vmUpArgs("8")...)
	if exit != 0 {
		t.Fatalf("devkit vm up --count 8 exit = %d, want 0; stderr: %s", exit, stderr)
	}
	// Eight devices have the SSH ports 2222 to 2229.
	checkDevices(t, f, dir, image, airLog, 8)

	after, err := os.Stat(image)
	if err != nil {
		t.Fatalf("the image is gone: %v", err)
	}
	if readFile(t, image) != imageBytes || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("the image changed: modified %s, was %s", after.ModTime(), before.ModTime())
	}
}

func TestVMUpRefusesACountThatIsNotOneToEight(t *testing.T) {
	f := startLocalFleet(t)
	credential := f.credential(t, "enrollments:write")
	refused := []struct{ count, wantType string }{
		{"9", "too-many-devices"},
		{"100", "too-many-devices"},
		{"0", "invalid-count"},
		{"-1", "invalid-count"},
		{"x", "invalid-count"},
		{"1.5", "invalid-count"},
		{"", "invalid-count"},
	}
	for _, tt := range refused {
		t.Run("count "+tt.count, func(t *testing.T) {
			dir, _ := vmWorkDir(t)
			air, airLog := standInAir(t, "")
			env := vmEnv(t, []string{standInQEMU(t)}, "DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+credential)

			stdout, stderr, exit := runDevkit(t, dir, env, f.vmUpArgs(tt.count)...)
			refusedVMUp{f: f, dir: dir, airLog: airLog, wantExit: 2, wantType: tt.wantType}.check(t, stdout, stderr, exit)
		})
	}

	// The counts at both ends of the rule get past it: with no image built,
	// the refusal is the missing image's and not the count's.
	for _, count := range []string{"1", "8"} {
		t.Run("count "+count, func(t *testing.T) {
			air, _ := standInAir(t, "")
			env := vmEnv(t, []string{standInQEMU(t)}, "DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+credential)

			_, stderr, exit := runDevkit(t, t.TempDir(), env, f.vmUpArgs(count)...)
			if exit != 1 || !strings.HasPrefix(stderr, "devkit: no-image: ") {
				t.Errorf("exit = %d, want 1 for the missing image, the count being accepted; stderr: %s", exit, stderr)
			}
		})
	}
}

func TestVMUpRefusesWithoutQEMUAnImageAFleetServiceOrWithDevices(t *testing.T) {
	f := startLocalFleet(t)
	credential := f.credential(t, "enrollments:write")
	// A port nothing listens on, and one where a fleet service answers with
	// a certificate of another CA than the state directory's.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	silentPort := free.Addr().(*net.TCPAddr).Port
	free.Close()
	strangerPort := serveTLS(t, f.svc, newCA(t, t.TempDir()))

	tests := []struct {
		name string
		// noQEMU leaves QEMU's binary off PATH, noImage builds no image,
		// tlsPort is another port than the fleet service's, and earlier
		// leaves a device of an earlier run in .vms/.
		noQEMU, noImage bool
		tlsPort         int
		earlier         bool
		wantType        string
		wantNamed       []string
	}{
		{name: "QEMU is not on PATH", noQEMU: true, wantType: "missing-tool", wantNamed: []string{qemuName()}},
		{name: "no image is built for the device type", noImage: true, wantType: "no-image",
			wantNamed: []string{imagePath("demo-a"), "make image"}},
		{name: "nothing answers on the TLS port", tlsPort: silentPort, wantType: "no-fleet-service",
			wantNamed: []string{"make cloud-up"}},
		{name: "what answers is not of the state directory's CA", tlsPort: strangerPort, wantType: "no-fleet-service",
			wantNamed: []string{"make cloud-up"}},
		{name: "devices of an earlier run exist", earlier: true, wantType: "devices-exist",
			wantNamed: []string{"make vm-down"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, image := vmWorkDir(t)
			if tt.noImage {
				if err := os.Remove(image); err != nil {
					t.Fatal(err)
				}
			}
			var tools []string
			if !tt.noQEMU {
				tools = append(tools, standInQEMU(t))
			}
			var earlier string
			if tt.earlier {
				earlier = earlierDevice(t, dir)
			}
			air, airLog := standInAir(t, "")
			env := vmEnv(t, tools, "DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+credential)
			args := f.vmUpArgs("2")
			if tt.tlsPort != 0 {
				args[len(args)-1] = strconv.Itoa(tt.tlsPort)
			}

			stdout, stderr, exit := runDevkit(t, dir, env, args...)
			if exit != 1 {
				t.Errorf("exit = %d, want 1; stderr: %s", exit, stderr)
			}
			if !strings.HasPrefix(stderr, "devkit: "+tt.wantType+": ") {
				t.Errorf("stderr does not start with `devkit: %s: `: %s", tt.wantType, stderr)
			}
			for _, named := range tt.wantNamed {
				if !strings.Contains(stderr, named) {
					t.Errorf("stderr does not name `%s`: %s", named, stderr)
				}
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if calls := logged(t, airLog); len(calls) != 0 {
				t.Errorf("air was called: %v", calls)
			}
			if states := f.tokenStates(t); len(states) != 0 {
				t.Errorf("the fleet service holds enrollment tokens: %v", states)
			}

			// .vms/ is as it was: missing, or holding the earlier device alone.
			if !tt.earlier {
				if _, err := os.Stat(filepath.Join(dir, ".vms")); !os.IsNotExist(err) {
					t.Errorf(".vms/ exists after a refused start: %v", err)
				}
				return
			}
			var left []string
			err := filepath.WalkDir(filepath.Join(dir, ".vms"), func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					left = append(left, path)
				}
				return err
			})
			if err != nil || !reflect.DeepEqual(left, []string{earlier}) || readFile(t, earlier) != earlierLog {
				t.Errorf(".vms/ holds %v (%v), want the earlier device's serial.log as it was", left, err)
			}
		})
	}
}

func TestVMUpPassesOnTheRefusalOfACredentialWithoutEnrollmentsWrite(t *testing.T) {
	needsTheSSHPorts(t, 2)
	f := startLocalFleet(t)
	dir, _ := vmWorkDir(t)
	air, airLog := standInAir(t, "")
	env := vmEnv(t, []string{standInQEMU(t)},
		"DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+f.credential(t, "devices:read"))

	stdout, stderr, exit := runDevkit(t, dir, env, f.vmUpArgs("2")...)
	if exit != 1 {
		t.Errorf("exit = %d, want 1; stderr: %s", exit, stderr)
	}
	if !strings.Contains(stderr, `"forbidden"`) {
		t.Errorf("stderr does not hold the fleet service's error type forbidden: %s", stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want nothing", stdout)
	}
	if calls := logged(t, airLog); len(calls) != 0 {
		t.Errorf("air was called: %v", calls)
	}
	if _, err := os.Stat(filepath.Join(dir, ".vms")); !os.IsNotExist(err) {
		t.Errorf(".vms/ exists after the refusal: %v", err)
	}
	if states := f.tokenStates(t); len(states) != 0 {
		t.Errorf("the fleet service holds enrollment tokens: %v", states)
	}
}

func TestVMUpUndoesTheRunWhenADeviceEndsAtOnce(t *testing.T) {
	needsTheSSHPorts(t, 3)
	f := startLocalFleet(t)
	dir, _ := vmWorkDir(t)
	// The second device's air ends a second after it started, and the run
	// watches for thirty: the last of an option's values counts. The run ends
	// when the device does, long before its watch, also on a loaded machine.
	air, airLog := standInAir(t, ".vms/2/disk.qcow2")
	env := vmEnv(t, []string{standInQEMU(t)},
		"DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+f.credential(t, "enrollments:write"))

	start := time.Now()
	stdout, stderr, exit := runDevkit(t, dir, env, append(f.vmUpArgs("3"), "--start-watch-seconds", "30")...)
	if exit != 1 {
		t.Errorf("exit = %d, want 1; stderr: %s", exit, stderr)
	}
	if took := time.Since(start); took >= 20*time.Second {
		t.Errorf("devkit vm up took %s, want it to end with the device and not with the watch of 30 s", took.Round(time.Millisecond))
	}
	var line string
	for _, l := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(l, "devkit: start-failed: ") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("stderr holds no `devkit: start-failed: ` line: %s", stderr)
	}
	// The line names the device and holds the end of its serial log, which
	// is what its air printed.
	for _, want := range []string{"device 2", "within 30s of its start", "air: booting", "air: no firmware found"} {
		if !strings.Contains(line, want) {
			t.Errorf("the start-failed line does not hold %q: %s", want, line)
		}
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want nothing", stdout)
	}

	// The first device was started, and neither its air nor air's child
	// is left.
	if calls := strings.Join(logged(t, airLog), "\n"); !strings.Contains(calls, ".vms/1/disk.qcow2") {
		t.Fatalf("the first device was never started:\n%s", calls)
	}
	started := airProcesses(t, airLog)
	if len(started) != 2 {
		t.Fatalf("%d air stand-ins stayed until the second device ended, want the first and the third", len(started))
	}
	var pids []int
	for _, p := range started {
		pids = append(pids, p.air, p.child)
	}
	if left := goneWithin(pids, 5*time.Second); len(left) != 0 {
		t.Errorf("processes of the run are left: %v of %v", left, pids)
	}
	if _, err := os.Stat(filepath.Join(dir, ".vms")); !os.IsNotExist(err) {
		t.Errorf(".vms/ exists after the failed start: %v", err)
	}
}

func TestAirArgumentsShareTheSeedAsTheOperatingSystemCan(t *testing.T) {
	tests := []struct {
		name, goos, seed string
		want             []string
	}{
		{
			name: "a shared directory where air can share one",
			goos: "linux", seed: "/work/.vms/1/seed",
			want: []string{"--nographics", "--ssh-port", "2222", "--sharedir", "/work/.vms/1/seed", ".vms/1/disk.qcow2"},
		},
		{
			name: "a read-only drive QEMU makes of the directory elsewhere",
			goos: "darwin", seed: "/work/.vms/1/seed",
			want: []string{"--nographics", "--ssh-port", "2222", ".vms/1/disk.qcow2", "-drive",
				"if=virtio,format=raw,readonly=on,file.driver=vvfat,file.dir=/work/.vms/1/seed,file.label=FLEETSEED"},
		},
		{
			name: "a comma in the directory's path, which separates QEMU's options",
			goos: "darwin", seed: "/work,a/.vms/1/seed",
			want: []string{"--nographics", "--ssh-port", "2222", ".vms/1/disk.qcow2", "-drive",
				"if=virtio,format=raw,readonly=on,file.driver=vvfat,file.dir=/work,,a/.vms/1/seed,file.label=FLEETSEED"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := devkit.AirArguments(tt.goos, ".vms/1/disk.qcow2", 2222, tt.seed)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("AirArguments(%s) =\n%q\nwant\n%q", tt.goos, got, tt.want)
			}
		})
	}
}

func TestMakeVMUpRunsDevkitWithTheCountAndTheDeviceType(t *testing.T) {
	drop := append([]string{"N", "STATE_DIR"}, makeSettings...)
	env := testutil.MakeEnv(drop, "PATH="+os.Getenv("PATH"))
	stdout, stderr, exit := testutil.RunMake(t, env, devkitTimeout, "-n", "vm-up", "N=2", "DEVICE_TYPE=demo-a")
	if exit != 0 {
		t.Fatalf("make -n vm-up exit = %d, want 0; stderr: %s", exit, stderr)
	}
	// devkit runs the built fleetctl, which it finds on PATH.
	for _, built := range []string{"-o bin/devkit ./cmd/devkit", "-o bin/fleetctl ./cmd/fleetctl"} {
		if !strings.Contains(stdout, built) {
			t.Errorf("make -n vm-up does not build `%s`:\n%s", built, stdout)
		}
	}
	var run string
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, "bin/devkit vm up") {
			run = strings.ReplaceAll(line, `"`, "")
		}
	}
	if run == "" {
		t.Fatalf("make -n vm-up runs no `bin/devkit vm up`:\n%s", stdout)
	}
	for _, words := range [][]string{{"--count", "2"}, {"--device-type", "demo-a"}, {"--state-dir", ".fleetd"}} {
		if !hasWords(run, words...) {
			t.Errorf("`%s` does not hold `%s`", run, strings.Join(words, " "))
		}
	}
	root := testutil.RepoRoot(t)
	if !strings.Contains(run, "PATH="+filepath.Join(root, "bin")+":") {
		t.Errorf("`%s` does not put %s first on PATH", run, filepath.Join(root, "bin"))
	}
}

func TestVMListPrintsEachDeviceWithItsDIDStateSSHPortAndLog(t *testing.T) {
	needsTheSSHPorts(t, 2)
	f := startLocalFleet(t)
	dir, _ := vmWorkDir(t)
	air, _ := standInAir(t, "")
	env := vmEnv(t, []string{standInQEMU(t)},
		"DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+f.credential(t, "enrollments:write"))
	if _, stderr, exit := runDevkit(t, dir, env, f.vmUpArgs("2")...); exit != 0 {
		t.Fatalf("devkit vm up exit = %d, want 0; stderr: %s", exit, stderr)
	}

	// The first device has booted and written its DID to its console; the
	// second one's process has ended.
	const did = "0123456789abcdef0123456789abcdef"
	serial, err := os.OpenFile(filepath.Join(dir, ".vms", "1", "serial.log"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := serial.WriteString("fleet-device did=" + did + "\n"); err != nil {
		t.Fatal(err)
	}
	serial.Close()
	second := recordedPID(t, dir, 2)
	if err := syscall.Kill(second, syscall.SIGKILL); err != nil {
		t.Fatalf("end the second device's process %d: %v", second, err)
	}
	if left := goneWithin([]int{second}, 5*time.Second); len(left) != 0 {
		t.Fatalf("the second device's process %d did not end", second)
	}

	stdout, stderr, exit := runDevkit(t, dir, env, "vm", "list")
	if exit != 0 {
		t.Fatalf("devkit vm list exit = %d, want 0; stderr: %s", exit, stderr)
	}
	want := []map[string]any{listed(1, did, "Running"), listed(2, nil, "Stopped")}
	if got := devicesOf(t, stdout); !reflect.DeepEqual(got, want) {
		t.Errorf("devkit vm list printed\n%v\nwant\n%v", got, want)
	}
}

func TestVMListReadsADevicesDIDFromTheLastLineOfItsSerialLogThatNamesOne(t *testing.T) {
	const first, last = "ffffffffffffffffffffffffffffffff", "0123456789abcdef0123456789abcdef"
	// Each serial log is that of the device with its index, counted from 1;
	// none of the devices has a process.
	logs := []struct {
		name, log string
		want      any
	}{
		{"no line names a DID", "air: booting\n[  OK  ] Reached target Multi-User System.\n", nil},
		{"one line names it", "air: booting\nfleet-device did=" + last + "\nlogin: ", last},
		{"the console ends its lines with a carriage return", "fleet-device did=" + last + "\r\nlogin: \r\n", last},
		{"every boot wrote a line", "fleet-device did=" + first + "\nrebooting\nfleet-device did=" + last + "\n", last},
		{"the line holds no machine id yet", "fleet-device did=\n", nil},
		{"the line holds something shorter than a machine id", "fleet-device did=0123456789abcdef\n", nil},
		{"the line holds something longer than a machine id", "fleet-device did=" + last + "0\n", nil},
	}
	dir := t.TempDir()
	var want []map[string]any
	for i, l := range logs {
		vm := filepath.Join(dir, ".vms", strconv.Itoa(i+1))
		if err := os.MkdirAll(vm, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vm, "serial.log"), []byte(l.log), 0o644); err != nil {
			t.Fatal(err)
		}
		want = append(want, listed(i+1, l.want, "Stopped"))
	}
	// A device without a serial log has no DID either, and what is no
	// device's directory is no device.
	if err := os.MkdirAll(filepath.Join(dir, ".vms", strconv.Itoa(len(logs)+1)), 0o755); err != nil {
		t.Fatal(err)
	}
	want = append(want, listed(len(logs)+1, nil, "Stopped"))
	if err := os.WriteFile(filepath.Join(dir, ".vms", "notes.txt"), []byte("fleet-device did="+last+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, exit := runDevkit(t, dir, vmEnv(t, nil), "vm", "list")
	if exit != 0 {
		t.Fatalf("devkit vm list exit = %d, want 0; stderr: %s", exit, stderr)
	}
	got := devicesOf(t, stdout)
	if len(got) != len(want) {
		t.Fatalf("devkit vm list printed %d devices, want %d:\n%s", len(got), len(want), stdout)
	}
	for i := range want {
		name := "a device without a serial log"
		if i < len(logs) {
			name = logs[i].name
		}
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("%s: devkit vm list printed\n%v\nwant\n%v", name, got[i], want[i])
		}
	}
}

func TestVMListAndVMDownDoNothingWhereNoDeviceExists(t *testing.T) {
	dir := t.TempDir()
	env := vmEnv(t, nil)

	stdout, stderr, exit := runDevkit(t, dir, env, "vm", "list")
	if exit != 0 {
		t.Errorf("devkit vm list exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if strings.TrimSpace(stdout) != "[]" {
		t.Errorf("devkit vm list printed %q, want []", stdout)
	}

	stdout, stderr, exit = runDevkit(t, dir, env, "vm", "down")
	if exit != 0 {
		t.Errorf("devkit vm down exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if stdout != "" || stderr != "" {
		t.Errorf("devkit vm down printed %q and, on stderr, %q, want nothing", stdout, stderr)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("%s exists after a vm list and a vm down without devices", e.Name())
	}
}

func TestVMDownStopsEveryDeviceAndDeletesTheirFiles(t *testing.T) {
	needsTheSSHPorts(t, 3)
	f := startLocalFleet(t)
	dir, image := vmWorkDir(t)
	before, err := os.Stat(image)
	if err != nil {
		t.Fatal(err)
	}
	imageBytes := readFile(t, image)
	// The second device's air ignores SIGTERM, and so does its child.
	air, airLog := standInAirDeafTo(t, "", ".vms/2/disk.qcow2")
	env := vmEnv(t, []string{standInQEMU(t)},
		"DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+f.credential(t, "enrollments:write"))
	if _, stderr, exit := runDevkit(t, dir, env, f.vmUpArgs("3")...); exit != 0 {
		t.Fatalf("devkit vm up exit = %d, want 0; stderr: %s", exit, stderr)
	}
	started := airProcesses(t, airLog)
	if len(started) != 3 {
		t.Fatalf("%d air stand-ins stay, want 3", len(started))
	}
	first, second, third := recordedPID(t, dir, 1), recordedPID(t, dir, 2), recordedPID(t, dir, 3)
	var pids []int
	for _, p := range started {
		pids = append(pids, p.air, p.child)
	}
	// The third device's air has ended on its own and left its child, as an
	// air that crashed leaves QEMU.
	if err := syscall.Kill(third, syscall.SIGKILL); err != nil {
		t.Fatalf("end the third device's air %d: %v", third, err)
	}
	if left := goneWithin([]int{third}, 5*time.Second); len(left) != 0 {
		t.Fatalf("the third device's air %d did not end", third)
	}

	start := time.Now()
	stdout, stderr, exit := runDevkit(t, dir, env, "vm", "down", "--term-seconds", "2")
	took := time.Since(start)
	if exit != 0 {
		t.Errorf("devkit vm down exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if stdout != "" {
		t.Errorf("devkit vm down printed %q, want nothing", stdout)
	}
	// The device that ignores SIGTERM is given the 2 s the run was told,
	// and not the 10 s of the default, before it is killed.
	if took < 1900*time.Millisecond || took > 8*time.Second {
		t.Errorf("devkit vm down took %s, want the 2 s a device has to end and less than the 10 s of the default", took.Round(time.Millisecond))
	}
	if left := goneWithin(pids, 2*time.Second); len(left) != 0 {
		t.Errorf("processes of the devices are left: %v of %v", left, pids)
	}
	// The first device ended at its SIGTERM; the second did not, and the
	// third had no air to take one.
	if got := terminatedBy(t, airLog); !reflect.DeepEqual(got, []int{first}) {
		t.Errorf("the air processes %v ended at a SIGTERM, want the first device's, %d, alone (the second is %d)", got, first, second)
	}

	if _, err := os.Stat(filepath.Join(dir, ".vms")); !os.IsNotExist(err) {
		t.Errorf(".vms/ exists after vm down: %v", err)
	}
	after, err := os.Stat(image)
	if err != nil {
		t.Fatalf("the image is gone: %v", err)
	}
	if readFile(t, image) != imageBytes || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("the image changed: modified %s, was %s", after.ModTime(), before.ModTime())
	}
	states := f.tokenStates(t)
	if len(states) != 3 || slices.ContainsFunc(states, func(s string) bool { return s != "unused" }) {
		t.Errorf("the fleet service holds the enrollment tokens %v, want the 3 unused ones of the devices", states)
	}

	// Nothing is left to list, and nothing to stop a second time.
	if list, _, exit := runDevkit(t, dir, env, "vm", "list"); exit != 0 || strings.TrimSpace(list) != "[]" {
		t.Errorf("devkit vm list after vm down: exit %d, printed %q, want []", exit, list)
	}
}

func TestMakeVMListAndVMDownRunDevkit(t *testing.T) {
	env := testutil.MakeEnv(makeSettings, "PATH="+os.Getenv("PATH"))
	for _, tt := range []struct{ target, run string }{
		{"vm-list", "bin/devkit vm list"},
		{"vm-down", "bin/devkit vm down"},
	} {
		t.Run(tt.target, func(t *testing.T) {
			stdout, stderr, exit := testutil.RunMake(t, env, devkitTimeout, "-n", tt.target)
			if exit != 0 {
				t.Fatalf("make -n %s exit = %d, want 0; stderr: %s", tt.target, exit, stderr)
			}
			if !strings.Contains(stdout, "-o bin/devkit ./cmd/devkit") {
				t.Errorf("make -n %s does not build `-o bin/devkit ./cmd/devkit`:\n%s", tt.target, stdout)
			}
			var runs []string
			for _, line := range strings.Split(stdout, "\n") {
				if strings.Contains(line, "bin/devkit vm ") {
					runs = append(runs, strings.TrimSpace(line))
				}
			}
			if !reflect.DeepEqual(runs, []string{tt.run}) {
				t.Errorf("make -n %s runs %q, want `%s` alone", tt.target, runs, tt.run)
			}
		})
	}
}

func TestVMUpAndVMDownRefuseAWaitThatIsNoWholeNumberOfSecondsFromOne(t *testing.T) {
	f := startLocalFleet(t)
	credential := f.credential(t, "enrollments:write")
	for _, value := range []string{"0", "-1", "x", "1.5", "", "3601", "99999999999999999999"} {
		t.Run("vm up --start-watch-seconds "+value, func(t *testing.T) {
			dir, _ := vmWorkDir(t)
			air, airLog := standInAir(t, "")
			env := vmEnv(t, []string{standInQEMU(t)}, "DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+credential)

			// The last of an option's values counts, so this one replaces the
			// short watch of vmUpArgs.
			args := append(f.vmUpArgs("2"), "--start-watch-seconds", value)
			stdout, stderr, exit := runDevkit(t, dir, env, args...)
			refusedVMUp{f: f, dir: dir, airLog: airLog, wantExit: 2, wantType: "invalid-wait"}.check(t, stdout, stderr, exit)
			if !strings.Contains(stderr, "--start-watch-seconds") {
				t.Errorf("stderr does not name --start-watch-seconds: %s", stderr)
			}
		})

		t.Run("vm down --term-seconds "+value, func(t *testing.T) {
			// A device of an earlier run, which a refused vm down leaves alone.
			dir := t.TempDir()
			earlier := earlierDevice(t, dir)

			stdout, stderr, exit := runDevkit(t, dir, vmEnv(t, nil), "vm", "down", "--term-seconds", value)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stderr: %s", exit, stderr)
			}
			if !strings.HasPrefix(stderr, "devkit: invalid-wait: ") || strings.Count(stderr, "\n") != 1 {
				t.Errorf("stderr is not the one line `devkit: invalid-wait: ...`: %s", stderr)
			}
			if !strings.Contains(stderr, "--term-seconds") {
				t.Errorf("stderr does not name --term-seconds: %s", stderr)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if got, err := os.ReadFile(earlier); err != nil || string(got) != earlierLog {
				t.Errorf("the earlier device's serial.log is %q (%v), want it as it was", got, err)
			}
		})
	}
}

// The defaults of the two waits are not timed end to end, which would take
// their 15 s: they are asserted where the command line names them.
func TestVMUpWatchesFiveSecondsAndVMDownWaitsTenUnlessToldOtherwise(t *testing.T) {
	// The help of a command prints each option with its default.
	for _, tt := range []struct {
		command, option, wantDefault string
	}{
		{"up", "-start-watch-seconds", `(default "5")`},
		{"down", "-term-seconds", `(default "10")`},
	} {
		_, stderr, exit := runDevkit(t, t.TempDir(), vmEnv(t, nil), "vm", tt.command, "--help")
		if exit != 0 {
			t.Errorf("devkit vm %s --help exit = %d, want 0; stderr: %s", tt.command, exit, stderr)
		}
		var help string
		lines := strings.Split(stderr, "\n")
		for i, line := range lines {
			if strings.HasPrefix(strings.TrimSpace(line), tt.option+" ") && i+1 < len(lines) {
				help = lines[i+1]
			}
		}
		if !strings.Contains(help, tt.wantDefault) {
			t.Errorf("the help of devkit vm %s names %q for %s, want it to hold %s:\n%s", tt.command, help, tt.option, tt.wantDefault, stderr)
		}
	}
}

func TestVMUpRefusesAnSSHPortThatIsTaken(t *testing.T) {
	needsTheSSHPorts(t, 2)
	f := startLocalFleet(t)
	credential := f.credential(t, "enrollments:write")
	// The second device's SSH port is taken, on every address of the machine
	// or on the one a login to the device goes to.
	for _, address := range []string{"0.0.0.0", "127.0.0.1"} {
		t.Run("something listens on "+address, func(t *testing.T) {
			taken, err := net.Listen("tcp4", net.JoinHostPort(address, "2223"))
			if err != nil {
				t.Fatalf("listen on the second device's SSH port: %v", err)
			}
			defer taken.Close()
			dir, _ := vmWorkDir(t)
			air, airLog := standInAir(t, "")
			env := vmEnv(t, []string{standInQEMU(t)}, "DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+credential)

			stdout, stderr, exit := runDevkit(t, dir, env, f.vmUpArgs("2")...)
			refusedVMUp{f: f, dir: dir, airLog: airLog, wantExit: 1, wantType: "port-in-use"}.check(t, stdout, stderr, exit)
			for _, named := range []string{"2223", "make vm-down"} {
				if !strings.Contains(stderr, named) {
					t.Errorf("stderr does not name `%s`: %s", named, stderr)
				}
			}
		})
	}
}

func TestVMUpAtOnceStartsTheDevicesOfOneRunAndRefusesTheOther(t *testing.T) {
	needsTheSSHPorts(t, 2)
	f := startLocalFleet(t)
	dir, image := vmWorkDir(t)
	air, airLog := standInAir(t, "")
	env := vmEnv(t, []string{standInQEMU(t)},
		"DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+f.credential(t, "enrollments:write"))

	first, second := startDevkit(t, dir, env, f.vmUpArgs("2")...), startDevkit(t, dir, env, f.vmUpArgs("2")...)
	won, refused := first(), second()
	if won.exit != 0 {
		won, refused = refused, won
	}
	if won.exit != 0 {
		t.Fatalf("neither run started its devices: exit %d and %d; stderr:\n%s\n%s", refused.exit, won.exit, refused.stderr, won.stderr)
	}
	if refused.exit != 1 || !strings.HasPrefix(refused.stderr, "devkit: devices-exist: ") || strings.Count(refused.stderr, "\n") != 1 {
		t.Errorf("the other run: exit %d, want 1 and the one line `devkit: devices-exist: ...`; stderr: %s", refused.exit, refused.stderr)
	}
	if refused.stdout != "" {
		t.Errorf("the refused run printed %q, want nothing", refused.stdout)
	}

	// The devices of the run that started are all there, with their files,
	// and no other device, call of air or enrollment token is.
	want := []map[string]any{listed(1, nil, "Running"), listed(2, nil, "Running")}
	if got := devicesOf(t, won.stdout); !reflect.DeepEqual(got, want) {
		t.Errorf("the run that started printed\n%v\nwant\n%v", got, want)
	}
	list, stderr, exit := runDevkit(t, dir, env, "vm", "list")
	if exit != 0 {
		t.Fatalf("devkit vm list exit = %d, want 0; stderr: %s", exit, stderr)
	}
	if got := devicesOf(t, list); !reflect.DeepEqual(got, want) {
		t.Errorf("devkit vm list printed\n%v\nwant\n%v", got, want)
	}
	checkDevices(t, f, dir, image, airLog, 2)
}

// What a run sees when another one has claimed the directory and started its
// first device between this run's look for devices and its look at the
// ports: the lock is held and the port is taken. The directory is another
// run's, so that is what the refusal says, not that the port is taken.
func TestVMUpRefusesADirectoryAnotherRunHoldsWhileItsDevicesTakeThePorts(t *testing.T) {
	needsTheSSHPorts(t, 1)
	f := startLocalFleet(t)
	dir, _ := vmWorkDir(t)
	lockFile := filepath.Join(dir, ".vms", devkit.LockFile)
	if err := os.MkdirAll(filepath.Dir(lockFile), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(lockFile, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("lock %s: %v", lockFile, err)
	}
	taken, err := net.Listen("tcp4", "0.0.0.0:2222")
	if err != nil {
		t.Fatalf("listen on the first device's SSH port: %v", err)
	}
	defer taken.Close()
	air, airLog := standInAir(t, "")
	env := vmEnv(t, []string{standInQEMU(t)}, "DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+f.credential(t, "enrollments:write"))

	stdout, stderr, exit := runDevkit(t, dir, env, f.vmUpArgs("1")...)
	if exit != 1 || !strings.HasPrefix(stderr, "devkit: devices-exist: ") || strings.Count(stderr, "\n") != 1 {
		t.Errorf("exit %d, want 1 and the one line `devkit: devices-exist: ...`; stderr: %s", exit, stderr)
	}
	if stdout != "" {
		t.Errorf("the refused run printed %q, want nothing", stdout)
	}
	if calls := logged(t, airLog); len(calls) != 0 {
		t.Errorf("air was called: %v", calls)
	}
	if states := f.tokenStates(t); len(states) != 0 {
		t.Errorf("the fleet service holds enrollment tokens: %v", states)
	}
	if entries, err := os.ReadDir(filepath.Dir(lockFile)); err != nil || len(entries) != 1 || entries[0].Name() != devkit.LockFile {
		t.Errorf(".vms/ holds %v (%v), want the lock alone, as the other run left it", entries, err)
	}
}

func TestVMUpTakesADirectoryThatHoldsNoDeviceAndLeavesAnotherAsItIs(t *testing.T) {
	needsTheSSHPorts(t, 1)
	f := startLocalFleet(t)
	credential := f.credential(t, "enrollments:write")

	// A file that is no device's is not devkit's to delete, and vm down
	// leaves it too: the refusal names it and no command that would not help.
	t.Run("a file that is no device's", func(t *testing.T) {
		dir, _ := vmWorkDir(t)
		notes := filepath.Join(dir, ".vms", "notes.txt")
		if err := os.MkdirAll(filepath.Dir(notes), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(notes, []byte("mine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		air, airLog := standInAir(t, "")
		env := vmEnv(t, []string{standInQEMU(t)}, "DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+credential)

		_, stderr, exit := runDevkit(t, dir, env, f.vmUpArgs("1")...)
		if exit != 1 || !strings.HasPrefix(stderr, "devkit: devices-exist: ") {
			t.Errorf("exit = %d, want 1 and devices-exist; stderr: %s", exit, stderr)
		}
		if !strings.Contains(stderr, "notes.txt") || strings.Contains(stderr, "make vm-down") {
			t.Errorf("the refusal does not name notes.txt, or names `make vm-down`, which leaves the file: %s", stderr)
		}
		if calls := logged(t, airLog); len(calls) != 0 {
			t.Errorf("air was called: %v", calls)
		}
		entries, err := os.ReadDir(filepath.Dir(notes))
		if err != nil || len(entries) != 1 || readFile(t, notes) != "mine\n" {
			t.Errorf(".vms/ holds %v (%v), want notes.txt alone, as it was", entries, err)
		}
		if states := f.tokenStates(t); len(states) != 0 {
			t.Errorf("the fleet service holds enrollment tokens: %v", states)
		}
	})

	// The lock of a run that is gone is no device: the directory is taken.
	t.Run("the lock file of a run that is gone", func(t *testing.T) {
		dir, image := vmWorkDir(t)
		lock := filepath.Join(dir, ".vms", "lock")
		if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lock, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		air, airLog := standInAir(t, "")
		env := vmEnv(t, []string{standInQEMU(t)}, "DEVKIT_AIR="+air, "FLEETCTL_API_KEY="+credential)

		if _, stderr, exit := runDevkit(t, dir, env, f.vmUpArgs("1")...); exit != 0 {
			t.Fatalf("devkit vm up exit = %d, want 0; stderr: %s", exit, stderr)
		}
		checkDevices(t, f, dir, image, airLog, 1)
	})
}

func TestVMDownWaitsForTheRunThatHoldsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	earlier := earlierDevice(t, dir)
	// A `vm up` holds the lock of the directory until it returns.
	lock, err := os.OpenFile(filepath.Join(dir, ".vms", "lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("lock %s: %v", lock.Name(), err)
	}

	wait := startDevkit(t, dir, vmEnv(t, nil), "vm", "down")
	time.Sleep(500 * time.Millisecond)
	if got, err := os.ReadFile(earlier); err != nil || string(got) != earlierLog {
		t.Errorf("vm down deleted the device of a run that holds the directory: serial.log is %q (%v)", got, err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("unlock %s: %v", lock.Name(), err)
	}
	if down := wait(); down.exit != 0 || down.stdout != "" || down.stderr != "" {
		t.Errorf("devkit vm down: exit %d, printed %q and, on stderr, %q, want 0 and nothing", down.exit, down.stdout, down.stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, ".vms")); !os.IsNotExist(err) {
		t.Errorf(".vms/ exists after vm down: %v", err)
	}
}

func TestVMDownLeavesADirectoryWithoutDevicesUnlessItHoldsNothing(t *testing.T) {
	tests := []struct {
		name string
		// files are what .vms/ holds, by name; wantLeft says whether vm down
		// leaves the directory.
		files    map[string]string
		wantLeft bool
	}{
		{name: "a file that is no device's", files: map[string]string{"notes.txt": "mine\n"}, wantLeft: true},
		{name: "a file that is no device's, beside the lock file", files: map[string]string{"notes.txt": "mine\n", "lock": ""}, wantLeft: true},
		{name: "nothing"},
		{name: "the lock file alone", files: map[string]string{"lock": ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			vms := filepath.Join(dir, ".vms")
			if err := os.Mkdir(vms, 0o755); err != nil {
				t.Fatal(err)
			}
			for name, content := range tt.files {
				if err := os.WriteFile(filepath.Join(vms, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			env := vmEnv(t, nil)

			// vm list takes neither file for a device.
			if list, stderr, exit := runDevkit(t, dir, env, "vm", "list"); exit != 0 || strings.TrimSpace(list) != "[]" {
				t.Errorf("devkit vm list: exit %d, printed %q, want []; stderr: %s", exit, list, stderr)
			}
			stdout, stderr, exit := runDevkit(t, dir, env, "vm", "down")
			if exit != 0 || stdout != "" || stderr != "" {
				t.Errorf("devkit vm down: exit %d, printed %q and, on stderr, %q, want 0 and nothing", exit, stdout, stderr)
			}

			entries, err := os.ReadDir(vms)
			if !tt.wantLeft {
				if !os.IsNotExist(err) {
					t.Errorf(".vms/ exists after vm down, holding %v (%v)", entries, err)
				}
				return
			}
			if err != nil || len(entries) != len(tt.files) {
				t.Fatalf(".vms/ holds %v (%v), want its %d files as they were", entries, err, len(tt.files))
			}
			for name, content := range tt.files {
				if got := readFile(t, filepath.Join(vms, name)); got != content {
					t.Errorf(".vms/%s holds %q after vm down, want %q", name, got, content)
				}
			}
		})
	}
}
