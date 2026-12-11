package devkit

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Where the devices of a developer machine live and what they are started
// against, unless the caller names something else.
const (
	// DefaultVMDir holds one directory per device, named by the device's
	// index, counting from 1.
	DefaultVMDir = ".vms"
	// DefaultStateDir is the state directory of the local fleet service,
	// whose CA certificate the devices are given.
	DefaultStateDir = ".fleetd"
	// DefaultTLSPort is the port of the local fleet service's TLS proxy.
	DefaultTLSPort = 8443
	// MaxDevices is the most devices one run starts.
	MaxDevices = 8
)

// The files of a device's directory.
const (
	// DiskFile is the device's own copy of the image.
	DiskFile = "disk.qcow2"
	// SerialLogFile takes what air and the device's serial console print.
	SerialLogFile = "serial.log"
	// PIDFile holds the process id of the device's air, which leads a
	// session and so a process group of its own. air holds the file locked
	// as long as it runs: see Running.
	PIDFile = "pid"
	// SeedDir holds what the device is given for its first boot: the fleet
	// service's URL in `endpoint`, its CA certificate in `ca.crt` and a
	// one-time enrollment token in `token`.
	SeedDir = "seed"
)

const (
	// defaultAir starts QEMU on an image, unless airEnv names another.
	defaultAir = "device/bin/air"
	airEnv     = "DEVKIT_AIR"
	// firstSSHPort is the port of the machine that reaches the first
	// device's SSH; each further device has the next one.
	firstSSHPort = 2222
	// caCertFile is the CA certificate in the fleet service's state
	// directory.
	caCertFile = "ca.crt"
	// qemuHost is the address under which a device reaches the machine
	// that runs it, on QEMU's user networking, which air sets up.
	qemuHost = "10.0.2.2"
	// seedLabel is the label of the drive that carries the seed where air
	// cannot share a directory; the image looks for it.
	seedLabel = "FLEETSEED"
	// stopTimeout is how long a device that a failed run started has to end
	// after SIGTERM before its process group gets SIGKILL.
	stopTimeout = DefaultTermSeconds * time.Second
	// readyTimeout bounds the question whether the fleet service answers.
	readyTimeout = 5 * time.Second
	// logTail is how many of a serial log's last lines a failed start
	// reports.
	logTail = 10
)

// The waits of devkit, in whole seconds, and what a caller may ask for
// instead.
const (
	// DefaultStartWatchSeconds is how long a `vm up` watches the devices it
	// started for one that ends at once.
	DefaultStartWatchSeconds = 5
	// DefaultTermSeconds is how long a device has to end after the SIGTERM
	// of a `vm down` before its process group gets SIGKILL.
	DefaultTermSeconds = 10
	// MaxWaitSeconds is the longest wait a caller may ask for, an hour: no
	// device needs longer, and a number of seconds that large is a mistake.
	MaxWaitSeconds = 3600
)

// VMUpOptions are the settings of VMUp.
type VMUpOptions struct {
	// Count is the number of devices to start, as the caller wrote it.
	Count string
	// DeviceType is the device type whose image the devices boot.
	DeviceType string
	// StateDir is the state directory of the local fleet service;
	// DefaultStateDir when empty.
	StateDir string
	// VMDir is where the devices' directories are made; DefaultVMDir when
	// empty.
	VMDir string
	// TLSPort is the port of the local fleet service's TLS proxy;
	// DefaultTLSPort when zero.
	TLSPort int
	// StartWatchSeconds is how long the run watches the devices it started
	// for one that ends at once; DefaultStartWatchSeconds when zero.
	StartWatchSeconds int
	// Stderr takes what fleetctl prints on its stderr.
	Stderr io.Writer
}

// VMUp starts opts.Count devices in QEMU from the image of opts.DeviceType,
// each through air with its own copy of the image, its own serial log, its
// own forwarded SSH port and a seed of its own: the address of the local
// fleet service as a device sees it, the fleet service's CA certificate and
// a one-time enrollment token, which fleetctl creates with the caller's
// credential. The devices keep running when it returns, and it returns them
// as VMList lists them.
//
// It refuses, before anything is created, a count that is not 1 to
// MaxDevices, a watch that is not 1 to MaxWaitSeconds, a machine without
// QEMU, a device type without an image, a fleet service that does not answer
// under the state directory's CA, and devices of an earlier run. When a device ends within the watch of the
// run's last start, it stops every device it started and deletes their
// files.
func VMUp(opts VMUpOptions) ([]Device, error) {
	count, err := deviceCount(opts.Count)
	if err != nil {
		return nil, err
	}
	startWatch, err := wait("--start-watch-seconds", opts.StartWatchSeconds, DefaultStartWatchSeconds)
	if err != nil {
		return nil, err
	}
	if err := CheckDeviceType(opts.DeviceType); err != nil {
		return nil, err
	}
	if opts.StateDir == "" {
		opts.StateDir = DefaultStateDir
	}
	if opts.VMDir == "" {
		opts.VMDir = DefaultVMDir
	}
	if opts.TLSPort == 0 {
		opts.TLSPort = DefaultTLSPort
	}
	if opts.TLSPort < 1 || opts.TLSPort > 65535 {
		return nil, &Error{Type: "invalid-port", Message: fmt.Sprintf("%d is not a port, a number from 1 to 65535", opts.TLSPort), Code: ExitUsage}
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}

	arch, ok := architectures[runtime.GOARCH]
	if !ok {
		return nil, failure("unsupported-architecture", "no device runs on %s, only on arm64 and amd64", runtime.GOARCH)
	}
	if qemu := "qemu-system-" + arch; !onPath(qemu) {
		return nil, failure("missing-tool", "%s is not on PATH: the devices run in QEMU", qemu)
	}
	image := ImagePath(opts.DeviceType, arch)
	if info, err := os.Stat(image); err != nil || !info.Mode().IsRegular() {
		return nil, failure("no-image", "%s does not exist: build it with `make image DEVICE_TYPE=%s`", image, opts.DeviceType)
	}
	caFile := filepath.Join(opts.StateDir, caCertFile)
	caPEM, err := checkFleetService(caFile, opts.TLSPort)
	if err != nil {
		return nil, err
	}
	if entries, err := os.ReadDir(opts.VMDir); err == nil && len(entries) > 0 {
		return nil, failure("devices-exist", "%s holds the devices of an earlier run: stop and delete them with `make vm-down` first", opts.VMDir)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, failure("devices-exist", "%s cannot be read (%v): delete it with `make vm-down` first", opts.VMDir, err)
	}

	tokens, err := createTokens(count, localEndpoint(opts.TLSPort), caFile, opts.Stderr)
	if err != nil {
		return nil, err
	}

	// Every device's files are written before the first one starts, so that
	// a file that cannot be written leaves no process to stop.
	seed := map[string][]byte{
		"endpoint": []byte("https://" + qemuHost + ":" + strconv.Itoa(opts.TLSPort) + "\n"),
		"ca.crt":   caPEM,
	}
	devices := make([]*device, count)
	for i := range devices {
		devices[i] = &device{index: i + 1, dir: filepath.Join(opts.VMDir, strconv.Itoa(i+1)), exited: make(chan struct{})}
		seed["token"] = []byte(tokens[i] + "\n")
		if err := devices[i].prepare(image, seed); err != nil {
			_ = os.RemoveAll(opts.VMDir)
			return nil, failure("start-failed", "device %d: %v", devices[i].index, err)
		}
	}

	undo := func(started []*device) {
		stopAll(started)
		_ = os.RemoveAll(opts.VMDir)
	}
	ended := make(chan *device, count)
	for i, d := range devices {
		if err := d.start(firstSSHPort+i, ended); err != nil {
			undo(devices[:i])
			return nil, failure("start-failed", "device %d: %v", d.index, err)
		}
	}
	select {
	case d := <-ended:
		tail := d.logTail()
		undo(devices)
		return nil, failure("start-failed", "device %d: air ended within %s of its start (%v); the end of its serial log: %s",
			d.index, startWatch, d.waitErr, tail)
	case <-time.After(startWatch):
	}
	return VMList(opts.VMDir)
}

// deviceCount is the number of devices count asks for, and refuses one that
// is not a whole number from 1 to MaxDevices.
func deviceCount(count string) (int, error) {
	n, err := strconv.Atoi(count)
	tooMany := n > MaxDevices
	if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(count, "-") {
		// A number too large to hold is too many devices as well.
		tooMany = true
	} else if err != nil || n < 1 {
		return 0, &Error{
			Type:    "invalid-count",
			Message: fmt.Sprintf("%q is not a number of devices, a whole number from 1 to %d (N=<count>, --count)", count, MaxDevices),
			Code:    ExitUsage,
		}
	}
	if tooMany {
		return 0, &Error{
			Type:    "too-many-devices",
			Message: fmt.Sprintf("%s devices are more than the %d one run starts (N=<count>, --count)", count, MaxDevices),
			Code:    ExitUsage,
		}
	}
	return n, nil
}

// WaitSeconds is the number of seconds value asks for as the wait the option
// names, and refuses one that is not a whole number from 1 to MaxWaitSeconds.
func WaitSeconds(option, value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > MaxWaitSeconds {
		return 0, &Error{
			Type:    "invalid-wait",
			Message: fmt.Sprintf("%q is not a number of seconds, a whole number from 1 to %d (%s)", value, MaxWaitSeconds, option),
			Code:    ExitUsage,
		}
	}
	return n, nil
}

// wait is the wait of seconds that the option names, and of fallback seconds
// when seconds is zero, which is how a caller that sets none leaves it. It
// refuses what WaitSeconds refuses.
func wait(option string, seconds, fallback int) (time.Duration, error) {
	if seconds == 0 {
		seconds = fallback
	}
	if _, err := WaitSeconds(option, strconv.Itoa(seconds)); err != nil {
		return 0, err
	}
	return time.Duration(seconds) * time.Second, nil
}

// onPath says whether a program named name is on PATH.
func onPath(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// localEndpoint is where the local fleet service answers on the machine
// itself.
func localEndpoint(tlsPort int) string {
	return "https://localhost:" + strconv.Itoa(tlsPort)
}

// checkFleetService asks the local fleet service for /readyz, trusting only
// the CA certificate in caFile, and returns that certificate as the file
// holds it. It refuses a fleet service that does not answer so.
func checkFleetService(caFile string, tlsPort int) ([]byte, error) {
	const start = "start the local fleet service with `make cloud-up`"
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, failure("no-fleet-service", "the CA certificate %s cannot be read: %s", caFile, start)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, failure("no-fleet-service", "%s holds no certificate: %s", caFile, start)
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: readyTimeout}

	url := localEndpoint(tlsPort) + "/readyz"
	resp, err := client.Get(url)
	if err != nil {
		return nil, failure("no-fleet-service", "%s does not answer under the CA %s (%v): %s", url, caFile, err, start)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, failure("no-fleet-service", "%s answers %d, not 200: %s", url, resp.StatusCode, start)
	}
	return caPEM, nil
}

// createTokens has fleetctl create count one-time enrollment tokens at the
// fleet service that answers at endpoint under the CA in caFile, and
// returns their plaintexts. The credential is the caller's, from fleetctl's
// environment or configuration. What fleetctl prints on stderr goes to
// stderr, and so does what it prints on stdout when it fails, as it is:
// that is where fleetctl prints the fleet service's refusal.
func createTokens(count int, endpoint, caFile string, stderr io.Writer) ([]string, error) {
	fleetctl, err := exec.LookPath("fleetctl")
	if err != nil {
		return nil, failure("missing-tool", "fleetctl is not on PATH: `make vm-up` builds bin/fleetctl and puts it there")
	}
	cmd := exec.Command(fleetctl, "enrollment", "token", "create", "--count", strconv.Itoa(count),
		"--endpoint-url", endpoint, "--ca-file", caFile)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		_, _ = stderr.Write(out.Bytes())
		return nil, failure("no-tokens",
			"`fleetctl enrollment token create` made no enrollment tokens for the devices (%v, its answer is above): the credential needs the permission enrollments:write",
			err)
	}
	var created struct {
		Items []struct {
			Token string `json:"token"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		return nil, failure("no-tokens", "`fleetctl enrollment token create` printed no JSON: %v", err)
	}
	var tokens []string
	for _, item := range created.Items {
		if item.Token != "" {
			tokens = append(tokens, item.Token)
		}
	}
	if len(tokens) != count {
		return nil, failure("no-tokens", "`fleetctl enrollment token create --count %d` printed %d tokens", count, len(tokens))
	}
	return tokens, nil
}

// AirArguments are the arguments air is started with for the device whose
// disk is disk: no window, so that the serial console is air's output, the
// port of the machine that reaches the device's SSH, and the seed directory
// seedDir, an absolute path, as the operating system goos can hand it over.
// On Linux air shares the directory with the device; air's sharing needs
// Linux, so elsewhere QEMU itself makes a read-only drive labelled seedLabel
// of the directory. air takes its own options before the image and hands
// everything after the image to QEMU.
func AirArguments(goos, disk string, sshPort int, seedDir string) []string {
	args := []string{"--nographics", "--ssh-port", strconv.Itoa(sshPort)}
	if goos == "linux" {
		return append(args, "--sharedir", seedDir, disk)
	}
	// A comma separates QEMU's options; a doubled one stands for itself.
	dir := strings.ReplaceAll(seedDir, ",", ",,")
	return append(args, disk, "-drive",
		"if=virtio,format=raw,readonly=on,file.driver=vvfat,file.dir="+dir+",file.label="+seedLabel)
}

// device is one device of a run.
type device struct {
	// index counts the run's devices from 1.
	index int
	// dir is the device's directory.
	dir string
	// pid is the process id of the device's air, once started.
	pid int
	// exited is closed when air has ended, and waitErr says how.
	exited  chan struct{}
	waitErr error
}

// prepare makes the device's directory with its own copy of image and its
// seed, the files of which seed holds by name.
func (d *device) prepare(image string, seed map[string][]byte) error {
	seedDir := filepath.Join(d.dir, SeedDir)
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		return err
	}
	if err := copyFile(image, filepath.Join(d.dir, DiskFile)); err != nil {
		return err
	}
	for name, content := range seed {
		// The token admits one enrollment: the files are the owner's.
		if err := os.WriteFile(filepath.Join(seedDir, name), content, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// copyFile copies the file from to the new file to.
func copyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return fmt.Errorf("copy %s to %s: %v", from, to, err)
	}
	return dst.Close()
}

// start starts the device's air as a background process in a session of its
// own, with its output, which holds the device's serial console, appended
// to the serial log and its process id in the process id file. When air
// ends, the device is sent to ended.
func (d *device) start(sshPort int, ended chan<- *device) error {
	air := os.Getenv(airEnv)
	if air == "" {
		air = defaultAir
	}
	seedDir, err := filepath.Abs(filepath.Join(d.dir, SeedDir))
	if err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(d.dir, SerialLogFile), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer logFile.Close()

	// The process id file is locked and handed to air, which holds the lock
	// as long as it runs: a recorded id counts only while the file is
	// locked, so never for a later process that reused the id.
	pidFile, err := os.OpenFile(filepath.Join(d.dir, PIDFile), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer pidFile.Close()
	if err := syscall.Flock(int(pidFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock %s: %v", pidFile.Name(), err)
	}

	cmd := exec.Command(air, AirArguments(runtime.GOOS, filepath.Join(d.dir, DiskFile), sshPort, seedDir)...)
	// No terminal reaches the device: its console is the serial log.
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.ExtraFiles = []*os.File{pidFile}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %v", air, err)
	}
	d.pid = cmd.Process.Pid
	go func() {
		d.waitErr = cmd.Wait()
		close(d.exited)
		ended <- d
	}()
	if _, err := pidFile.WriteString(strconv.Itoa(d.pid) + "\n"); err != nil {
		stopAll([]*device{d})
		return fmt.Errorf("record the process id: %v", err)
	}
	return nil
}

// logTail is the end of the device's serial log, its last lines in one.
func (d *device) logTail() string {
	content, err := os.ReadFile(filepath.Join(d.dir, SerialLogFile))
	if err != nil {
		return fmt.Sprintf("(%v)", err)
	}
	var lines []string
	for _, line := range strings.Split(string(content), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return "(empty)"
	}
	if len(lines) > logTail {
		lines = lines[len(lines)-logTail:]
	}
	return strings.Join(lines, " | ")
}

// stopAll stops the devices this process started: each one's process group,
// which holds air and the QEMU it started, gets SIGTERM, and SIGKILL when
// air has not ended stopTimeout later.
func stopAll(devices []*device) {
	for _, d := range devices {
		_ = syscall.Kill(-d.pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(stopTimeout)
	for _, d := range devices {
		select {
		case <-d.exited:
		case <-time.After(time.Until(deadline)):
		}
		// Whatever of the group outlived air, or ignored SIGTERM, goes too.
		_ = syscall.Kill(-d.pid, syscall.SIGKILL)
		<-d.exited
	}
}
