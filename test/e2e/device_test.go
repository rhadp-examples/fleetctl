package e2e_test

// The checks of the device image: `make e2e-device DEVICE_TYPE=<type>` builds
// the image of that device type and boots two devices from it in QEMU,
// against a local fleet service in a state directory of its own. They need
// rootful Podman, QEMU and tens of minutes, so they are skipped unless
// FLEETD_E2E_DEVICE_TYPE names the device type.

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/txsvc/fleetctl/internal/testutil"
)

// deviceTypeEnv names the device type whose image the device checks build
// and boot; without it they are skipped.
const deviceTypeEnv = "FLEETD_E2E_DEVICE_TYPE"

const (
	// imageBuildTimeout bounds `make image`: the first build pulls the
	// builder, builds the device programs and the build container.
	imageBuildTimeout = 90 * time.Minute
	// deviceBootTimeout is how long two devices have, after `make vm-up`
	// returned, to boot and to show what the checks look for.
	deviceBootTimeout = 180 * time.Second
	// hostStatusTimeout is how long the QM agent of a booted device has to
	// log the host agent's answer.
	hostStatusTimeout = 60 * time.Second
	// deviceMakeTimeout bounds one run of a vm- target or of fleetd local.
	deviceMakeTimeout = 5 * time.Minute
	// deviceCommandTimeout bounds one command run on a device over SSH.
	deviceCommandTimeout = 30 * time.Second

	// deviceRootPassword is root's password on a device, as docs/device.md
	// documents it.
	deviceRootPassword = "password"
	// deviceEndpoint is where a QEMU device finds the local fleet service.
	deviceEndpoint = "https://10.0.2.2:8443"
)

// deviceMakeSettings are the variables of make and of the Makefile that the
// test process may have in its environment and that would change what the
// device targets do.
var deviceMakeSettings = []string{
	"MAKEFLAGS", "MAKELEVEL", "MFLAGS", "MAKEOVERRIDES",
	"DEVICE_TYPE", "N", "STATE_DIR", "DEVKIT_BUILDER", "DEVKIT_AIR",
}

// listedDevice is one device as `make vm-list` prints it.
type listedDevice struct {
	Index   int     `json:"index"`
	DID     *string `json:"did"`
	State   string  `json:"state"`
	SSHPort int     `json:"ssh_port"`
	Log     string  `json:"log"`
}

var didPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// vmList runs `make vm-list` and returns the devices it prints.
func vmList(t *testing.T, env []string) []listedDevice {
	t.Helper()
	stdout, stderr, exit := testutil.RunMake(t, env, deviceMakeTimeout, "vm-list")
	if exit != 0 {
		t.Fatalf("make vm-list: exit %d: %s", exit, stderr)
	}
	var devices []listedDevice
	if err := json.Unmarshal([]byte(stdout), &devices); err != nil {
		t.Fatalf("make vm-list printed no JSON array: %v\n%s", err, stdout)
	}
	return devices
}

// onDevice runs command as root on the device whose SSH port is forwarded to
// port, and returns what it printed and whether it exited 0. An error is a
// device that could not be reached or logged in to.
func onDevice(port int, command string) (output string, ok bool, err error) {
	cfg := &ssh.ClientConfig{
		User: "root",
		Auth: []ssh.AuthMethod{ssh.Password(deviceRootPassword)},
		// Every device makes its host key at its first boot, and the port
		// is this machine's own.
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, cfg.Timeout)
	if err != nil {
		return "", false, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(deviceCommandTimeout))
	sc, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		return "", false, err
	}
	client := ssh.NewClient(sc, chans, reqs)
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return "", false, err
	}
	defer session.Close()
	out, err := session.CombinedOutput(command)
	if err != nil {
		if _, exited := err.(*ssh.ExitError); exited {
			return string(out), false, nil
		}
		return string(out), false, err
	}
	return string(out), true, nil
}

// groupAlive says whether a process of the process group pgid is left.
func groupAlive(pgid int) bool {
	return syscall.Kill(-pgid, 0) == nil
}

func TestOperatorBuildsTheImageAndStartsTwoDevicesThatBootWithTheirSeed(t *testing.T) {
	deviceType := os.Getenv(deviceTypeEnv)
	if deviceType == "" {
		t.Skipf("%s is not set: no device image is built and no device booted", deviceTypeEnv)
	}
	root := testutil.RepoRoot(t)
	vmDir := filepath.Join(root, ".vms")
	if _, err := os.Stat(vmDir); err == nil {
		t.Fatalf("%s exists: run `make vm-down` first", vmDir)
	}
	fleetd := filepath.Join(root, "bin", "fleetd")
	if _, err := os.Stat(fleetd); err != nil {
		t.Fatalf("%s is not built: `make e2e-device` builds it: %v", fleetd, err)
	}
	env := testutil.MakeEnv(deviceMakeSettings)

	buildDeviceImage(t, env, root, deviceType)
	stateDir, token := startFleetService(t, env, fleetd)
	// The credential is the admin's; devkit names the endpoint and the CA.
	started := startTwoDevices(t, append(env, "FLEETCTL_API_KEY="+token), vmDir, deviceType, stateDir)

	// Within the boot time: both run, each names a machine id of its own on
	// its console, and each holds its seed where the host and QM read it.
	var devices []listedDevice
	var pending string
	for {
		devices = vmList(t, env)
		pending = bootedWithSeed(devices)
		if pending == "" {
			break
		}
		if time.Since(started) > deviceBootTimeout {
			for _, d := range devices {
				t.Logf("the end of %s:\n%s", d.Log, lastLines(readFile(filepath.Join(root, d.Log)), 60))
			}
			t.Fatalf("%s after make vm-up returned: %s", deviceBootTimeout, pending)
		}
		time.Sleep(5 * time.Second)
	}
	t.Logf("two devices booted with their seed %s after make vm-up returned", time.Since(started).Round(time.Second))

	for _, d := range devices {
		checkSeedToken(t, vmDir, d)
		checkHostStatus(t, d)
	}
}

// buildDeviceImage runs `make image` for deviceType and asserts that it
// names, as its last line, the image it left under root.
func buildDeviceImage(t *testing.T, env []string, root, deviceType string) {
	t.Helper()
	stdout, stderr, exit := testutil.RunMake(t, env, imageBuildTimeout, "image", "DEVICE_TYPE="+deviceType)
	if exit != 0 {
		t.Fatalf("make image: exit %d; the end of stderr:\n%s", exit, lastLines(stderr, 40))
	}
	out := strings.Split(strings.TrimSpace(stdout), "\n")
	image := out[len(out)-1]
	if !strings.HasPrefix(image, "images/"+deviceType+"-") || !strings.HasSuffix(image, ".qcow2") {
		t.Fatalf("make image's last line is %q, want images/%s-<arch>.qcow2", image, deviceType)
	}
	if _, err := os.Stat(filepath.Join(root, image)); err != nil {
		t.Fatalf("make image left no %s: %v", image, err)
	}
}

// startFleetService starts the local fleet service in a state directory of
// its own and on its default ports, which is where a device looks for it,
// and returns the directory and the admin's token. The service stops when
// the test ends.
func startFleetService(t *testing.T, env []string, fleetd string) (stateDir, token string) {
	t.Helper()
	stateDir = t.TempDir()
	t.Cleanup(func() {
		_, stderr, exit := testutil.Run(t, fleetd, env, nil, deviceMakeTimeout, "local", "down", "--state-dir", stateDir)
		if exit != 0 {
			t.Errorf("fleetd local down: exit %d: %s", exit, stderr)
		}
	})
	_, stderr, exit := testutil.Run(t, fleetd, append(env, "ADMIN_EMAIL=admin@example.com"), nil, deviceMakeTimeout,
		"local", "up", "--state-dir", stateDir)
	if exit != 0 {
		t.Fatalf("fleetd local up: exit %d: %s", exit, stderr)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "admin-token"))
	if err != nil {
		t.Fatalf("read the admin token: %v", err)
	}
	return stateDir, strings.TrimSpace(string(raw))
}

// startTwoDevices runs `make vm-up` for two devices of deviceType against
// the fleet service of stateDir, in env, which holds the credential, and
// returns when it returned. When the test ends, `make vm-down` stops the
// devices, and must leave neither vmDir nor a process of a device's group.
func startTwoDevices(t *testing.T, env []string, vmDir, deviceType, stateDir string) (started time.Time) {
	t.Helper()
	var groups []int
	t.Cleanup(func() {
		_, stderr, exit := testutil.RunMake(t, env, deviceMakeTimeout, "vm-down")
		if exit != 0 {
			t.Errorf("make vm-down: exit %d: %s", exit, stderr)
		}
		if _, err := os.Stat(vmDir); err == nil {
			t.Errorf("%s exists after make vm-down", vmDir)
		}
		for _, pgid := range groups {
			if groupAlive(pgid) {
				t.Errorf("a process of the device started as process group %d is left after make vm-down", pgid)
			}
		}
	})
	_, stderr, exit := testutil.RunMake(t, env, deviceMakeTimeout,
		"vm-up", "N=2", "DEVICE_TYPE="+deviceType, "STATE_DIR="+stateDir)
	if exit != 0 {
		t.Fatalf("make vm-up: exit %d: %s", exit, stderr)
	}
	started = time.Now()
	for i := 1; i <= 2; i++ {
		raw, err := os.ReadFile(filepath.Join(vmDir, strconv.Itoa(i), "pid"))
		if err != nil {
			t.Fatalf("device %d has no recorded process: %v", i, err)
		}
		pgid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatalf("device %d's recorded process id %q: %v", i, raw, err)
		}
		groups = append(groups, pgid)
	}
	return started
}

// checkSeedToken asserts that the device d holds the enrollment token it was
// started with, the one under vmDir, readable by root alone, and that QM
// reads the seed's three files and cannot write to the seed.
func checkSeedToken(t *testing.T, vmDir string, d listedDevice) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(vmDir, strconv.Itoa(d.Index), "seed", "token"))
	if err != nil {
		t.Errorf("device %d: the token it was started with: %v", d.Index, err)
		return
	}
	want := strings.TrimSpace(string(raw))

	// The token itself is in no message: it admits an enrollment.
	got, ok, err := onDevice(d.SSHPort, "cat /var/lib/fleet/seed/token")
	if err != nil || !ok || strings.TrimSpace(got) != want {
		t.Errorf("device %d: /var/lib/fleet/seed/token is not the token of %s/%d/seed/token (read %d bytes, exit 0: %t, error %v)",
			d.Index, vmDir, d.Index, len(got), ok, err)
	}
	mode, ok, err := onDevice(d.SSHPort, "stat -c %a /var/lib/fleet/seed/token")
	if err != nil || !ok || strings.TrimSpace(mode) != "600" {
		t.Errorf("device %d: /var/lib/fleet/seed/token has the mode %q (error %v), want 600", d.Index, strings.TrimSpace(mode), err)
	}

	seen, ok, err := onDevice(d.SSHPort, "qmc exec -- cat /etc/fleet/seed/endpoint /etc/fleet/seed/ca.crt /etc/fleet/seed/token")
	if err != nil || !ok || !strings.HasSuffix(strings.TrimSpace(seen), want) {
		t.Errorf("device %d: QM does not read endpoint, ca.crt and the token under /etc/fleet/seed (read %d bytes, exit 0: %t, error %v)",
			d.Index, len(seen), ok, err)
	}
	out, ok, err := onDevice(d.SSHPort, "qmc exec -- touch /etc/fleet/seed/x")
	if err != nil {
		t.Errorf("device %d: touch /etc/fleet/seed/x in QM could not be run: %v", d.Index, err)
	} else if ok {
		t.Errorf("device %d: QM can write to /etc/fleet/seed: touch /etc/fleet/seed/x exited 0: %s", d.Index, out)
	}
	if files, ok, err := onDevice(d.SSHPort, "ls -A /var/lib/fleet/seed"); err != nil || !ok || contains(strings.Fields(files), "x") {
		t.Errorf("device %d: /var/lib/fleet/seed holds %q after QM's touch (error %v), want it without x", d.Index, strings.Fields(files), err)
	}
}

// checkHostStatus asserts that the QM agent of the device d reached the host
// agent over the shared socket and logged the device's id. The agent asks
// when it starts and again every 10 s, so the line may come after the device
// shows its seed: the journal is read until it holds the line, at most for
// hostStatusTimeout.
func checkHostStatus(t *testing.T, d listedDevice) {
	t.Helper()
	deadline := time.Now().Add(hostStatusTimeout)
	for {
		journal, ok, err := onDevice(d.SSHPort, "qmc exec -- journalctl -b --no-pager -o cat | grep host-status | tail -n 3")
		if err == nil && ok && strings.Contains(journal, *d.DID) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("device %d: %s after it showed its seed, QM's journal holds no host-status line with the DID %s (error %v):\n%s",
				d.Index, hostStatusTimeout, *d.DID, err, journal)
			return
		}
		time.Sleep(5 * time.Second)
	}
}

// bootedWithSeed says what is still missing for two running devices with
// different DIDs, each holding its seed on the host, showing it to QM, and
// reaching the fleet service at the seed's address with the seed's CA
// certificate; it returns "" when nothing is.
func bootedWithSeed(devices []listedDevice) string {
	if len(devices) != 2 {
		return fmt.Sprintf("make vm-list shows %d devices, want 2", len(devices))
	}
	for _, d := range devices {
		if d.State != "Running" {
			return fmt.Sprintf("device %d is %s", d.Index, d.State)
		}
		if d.DID == nil || !didPattern.MatchString(*d.DID) {
			return fmt.Sprintf("device %d's serial log names no DID yet", d.Index)
		}
	}
	if *devices[0].DID == *devices[1].DID {
		return fmt.Sprintf("both devices have the DID %s", *devices[0].DID)
	}
	for _, d := range devices {
		files, ok, err := onDevice(d.SSHPort, "ls /var/lib/fleet/seed")
		if err != nil {
			return fmt.Sprintf("device %d does not take a root login over SSH yet: %v", d.Index, err)
		}
		got := strings.Fields(files)
		for _, want := range []string{"endpoint", "ca.crt", "token"} {
			if !ok || !contains(got, want) {
				return fmt.Sprintf("device %d's /var/lib/fleet/seed holds %v, not %s", d.Index, got, want)
			}
		}
		// QM is the container of QM's own launcher: qmc runs a command in it.
		endpoint, ok, err := onDevice(d.SSHPort, "qmc exec -- cat /etc/fleet/seed/endpoint")
		if err != nil || !ok || strings.TrimSpace(endpoint) != deviceEndpoint {
			return fmt.Sprintf("device %d: QM reads %q at /etc/fleet/seed/endpoint (error %v), not %s",
				d.Index, strings.TrimSpace(endpoint), err, deviceEndpoint)
		}
		// The certificate is trusted only once the device knows the time.
		code, _, err := onDevice(d.SSHPort,
			"curl -s -o /dev/null -w '%{http_code}' --max-time 10 --cacert /var/lib/fleet/seed/ca.crt "+deviceEndpoint+"/readyz")
		if err != nil || strings.TrimSpace(code) != "200" {
			return fmt.Sprintf("device %d: /readyz of %s answered %q (error %v), not 200", d.Index, deviceEndpoint, strings.TrimSpace(code), err)
		}
	}
	return ""
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// readFile returns the content of path, or the reason it cannot be read.
func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// lastLines returns the last n lines of s.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
