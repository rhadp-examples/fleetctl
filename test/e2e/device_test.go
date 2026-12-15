//go:build booted

// The checks of a booted device are unlinked: they drove devkit, which is
// gone, and the demo workload, which is no longer built
// (docs/adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md).
// They build only with -tags booted, and they move to the repository of
// examples with ticker.

package e2e_test

// The checks of the device image: `make e2e-device DEVICE_TYPE=<type>` builds
// the image of that device type and boots two devices from it in QEMU,
// against a local fleet service in a state directory of its own. They need
// rootful Podman, QEMU and tens of minutes, so they are skipped unless
// FLEETD_E2E_DEVICE_TYPE names the device type.
//
// The checks of the images a release names push to a registry, so they are
// skipped as well unless FLEETD_E2E_REGISTRY and
// FLEETD_E2E_REGISTRY_NAMESPACE name one and a namespace of it that the
// login Podman holds may push to. The registry has to refuse a push without
// a login. Every run leaves two tags of its own there.

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/rhadp/fleetctl/internal/testutil"
)

// deviceTypeEnv names the device type whose image the device checks build
// and boot; without it they are skipped.
const deviceTypeEnv = "FLEETD_E2E_DEVICE_TYPE"

// hostMetricsEnv is whether the host of every image the device checks build
// records metrics, as HOST_METRICS of `make image` and `make device-images`
// takes it: `make e2e-device HOST_METRICS=on` sets it. Without it the images
// are built without the variable.
const hostMetricsEnv = "FLEETD_E2E_HOST_METRICS"

// hostMetrics is the setting of HOST_METRICS every image build of the run
// is given, none when hostMetricsEnv is not set.
func hostMetrics() []string {
	if value, ok := os.LookupEnv(hostMetricsEnv); ok {
		return []string{"HOST_METRICS=" + value}
	}
	return nil
}

const (
	// registryEnv names the registry the checks of a release's images push
	// to, and registryNamespaceEnv its namespace; without both they are
	// skipped.
	registryEnv          = "FLEETD_E2E_REGISTRY"
	registryNamespaceEnv = "FLEETD_E2E_REGISTRY_NAMESPACE"
	// authFileEnv names the file Podman reads its logins from, instead of
	// its own.
	authFileEnv = "REGISTRY_AUTH_FILE"
)

const (
	// imageBuildTimeout bounds `make image`: the first build pulls the
	// builder, builds the device programs and the build container.
	imageBuildTimeout = 90 * time.Minute
	// deviceBootTimeout is how long two devices have, after `make vm-up`
	// returned, to boot, to show what the checks look for and to have their
	// enrollment requests Pending at the fleet service.
	deviceBootTimeout = 180 * time.Second
	// hostStatusTimeout is how long the app agent of a booted device has to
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
	"VERSION", "NAMESPACE", "REGISTRY", "HOST_METRICS",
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
	fleetd, fleetctl := filepath.Join(root, "bin", "fleetd"), filepath.Join(root, "bin", "fleetctl")
	for _, built := range []string{fleetd, fleetctl} {
		if _, err := os.Stat(built); err != nil {
			t.Fatalf("%s is not built: `make e2e-device` builds it: %v", built, err)
		}
	}
	env := testutil.MakeEnv(deviceMakeSettings)

	buildDeviceImage(t, env, root, deviceType)
	stateDir, token := startFleetService(t, env, fleetd)
	devices, started := bootTwoDevices(t, env, root, vmDir, deviceType, stateDir, token)

	awaitEnrollmentRequests(t, fleetctl, stateDir, token, deviceType, devices, started)

	for _, d := range devices {
		checkSeedToken(t, vmDir, d)
		checkHostStatus(t, d)
		checkStoredKey(t, d)
	}
}

// bootTwoDevices starts two devices of deviceType against the fleet service
// of stateDir, with the admin's token as the credential devkit creates their
// enrollment tokens with, and returns them once both run, each names a
// machine id of its own on its console, and each holds its seed where the
// host and QM read it, which they have deviceBootTimeout for after `make
// vm-up` returned, the time it returns too.
func bootTwoDevices(t *testing.T, env []string, root, vmDir, deviceType, stateDir, token string) (devices []listedDevice, started time.Time) {
	t.Helper()
	// The credential is the admin's; devkit names the endpoint and the CA.
	started = startTwoDevices(t, append(env, "FLEETCTL_API_KEY="+token), vmDir, deviceType, stateDir)
	for {
		devices = vmList(t, env)
		pending := bootedWithSeed(devices)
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
	return devices, started
}

// awaitEnrollmentRequests returns once each of the devices has asked to enroll
// by itself, as a device of deviceType, which it has deviceBootTimeout for
// after started, when `make vm-up` returned.
func awaitEnrollmentRequests(t *testing.T, fleetctl, stateDir, token, deviceType string, devices []listedDevice, started time.Time) {
	t.Helper()
	for {
		pending := notPending(t, fleetctl, stateDir, token, deviceType, devices)
		if pending == "" {
			break
		}
		if time.Since(started) > deviceBootTimeout {
			logAgentJournals(t, devices, 20)
			t.Fatalf("%s after make vm-up returned: %s", deviceBootTimeout, pending)
		}
		time.Sleep(5 * time.Second)
	}
	t.Logf("both enrollment requests were Pending %s after make vm-up returned", time.Since(started).Round(time.Second))
}

// logAgentJournals logs the last lines of the app agent's journal of each of
// the devices.
func logAgentJournals(t *testing.T, devices []listedDevice, lines int) {
	t.Helper()
	for _, d := range devices {
		journal, _, _ := onDevice(d.SSHPort, fmt.Sprintf("qmc exec -- journalctl -b --no-pager -o cat -u app-agent | grep '^{' | tail -n %d", lines))
		t.Logf("device %d: the end of the app agent's journal:\n%s", d.Index, journal)
	}
}

// notPending says which of the devices has no enrollment request that is
// Pending under deviceType at the local fleet service of stateDir, as the
// built fleetctl lists them with the admin's token; it returns "" when each
// has one.
func notPending(t *testing.T, fleetctl, stateDir, token, deviceType string, devices []listedDevice) string {
	t.Helper()
	stdout, stderr, exit := testutil.Run(t, fleetctl, testutil.FleetctlEnv(t.TempDir()), nil, deviceMakeTimeout,
		"enrollment", "list", "--endpoint-url", "https://localhost:8443",
		"--ca-file", filepath.Join(stateDir, "ca.crt"), "--api-key", token)
	if exit != 0 {
		t.Fatalf("fleetctl enrollment list: exit %d: %s", exit, stderr)
	}
	var listed struct {
		Items []struct {
			DID        string `json:"did"`
			State      string `json:"state"`
			DeviceType string `json:"device_type"`
		} `json:"items"`
	}
	testutil.DecodeOneJSON(t, stdout, &listed)
	for _, d := range devices {
		found := false
		for _, r := range listed.Items {
			if r.DID != *d.DID {
				continue
			}
			found = true
			if r.State != "pending" || r.DeviceType != deviceType {
				t.Fatalf("device %d: its enrollment request is %s under the device type %q, want Pending under %s",
					d.Index, r.State, r.DeviceType, deviceType)
			}
		}
		if !found {
			return fmt.Sprintf("fleetctl enrollment list shows no request of device %d, %s", d.Index, *d.DID)
		}
	}
	return ""
}

// checkStoredKey asserts that the app agent of the device d keeps its key in
// QM's own /var/lib/app-agent, outside its container, for its owner alone: a
// container that is started again asks for the outcome with the key the
// request was made for.
func checkStoredKey(t *testing.T, d listedDevice) {
	t.Helper()
	mode, ok, err := onDevice(d.SSHPort, "qmc exec -- stat -c %a /var/lib/app-agent/device.key")
	if err != nil || !ok || strings.TrimSpace(mode) != "600" {
		t.Errorf("device %d: QM's /var/lib/app-agent/device.key has the mode %q (exit 0: %t, error %v), want 600",
			d.Index, strings.TrimSpace(mode), ok, err)
	}
}

// releaseImages is what `make device-images` prints.
type releaseImages struct {
	DeviceType string `json:"device_type"`
	Version    string `json:"version"`
	OSImage    struct {
		Repository string `json:"repository"`
		Digest     string `json:"digest"`
	} `json:"os_image"`
	Apps []struct {
		Name  string `json:"name"`
		Image string `json:"image"`
	} `json:"apps"`
}

// createdRelease is what `fleetctl release create` prints of a release.
type createdRelease struct {
	Name          string `json:"name"`
	DeviceType    string `json:"device_type"`
	OSImageDigest string `json:"os_image_digest"`
	Apps          []struct {
		Name  string  `json:"name"`
		Image *string `json:"image"`
	} `json:"apps"`
}

var registryDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// releaseRegistry returns the device type, the registry and the namespace the
// checks of a release's images work with, and the path of Podman; it skips
// the test unless the environment names all three.
func releaseRegistry(t *testing.T) (deviceType, registry, namespace, podman string) {
	t.Helper()
	deviceType, registry, namespace = os.Getenv(deviceTypeEnv), os.Getenv(registryEnv), os.Getenv(registryNamespaceEnv)
	if deviceType == "" || registry == "" || namespace == "" {
		t.Skipf("%s, %s and %s are not all set: no image is built and none pushed", deviceTypeEnv, registryEnv, registryNamespaceEnv)
	}
	podman, err := exec.LookPath("podman")
	if err != nil {
		t.Fatalf("podman is not on PATH: %v", err)
	}
	return deviceType, registry, namespace, podman
}

// releaseVersion is a version no earlier run pushed: the tags of a run are
// its own.
func releaseVersion() string {
	return "e2e-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// untagAfter removes the names images from Podman's storage when the test
// ends. A name the build never made is not there to remove.
func untagAfter(t *testing.T, podman string, env []string, images ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, image := range images {
			testutil.Run(t, podman, env, nil, deviceMakeTimeout, "rmi", image)
		}
	})
}

// pulled pulls ref from its registry and returns the id of the image it
// names there; a reference the registry does not hold fails the test.
func pulled(t *testing.T, podman string, env []string, ref string) string {
	t.Helper()
	stdout, stderr, exit := testutil.Run(t, podman, env, nil, deviceMakeTimeout, "pull", "--quiet", ref)
	if exit != 0 {
		t.Fatalf("podman pull %s: exit %d: the registry does not hold it: %s", ref, exit, lastLines(stderr, 10))
	}
	return strings.TrimSpace(stdout)
}

func TestOperatorPushesTheImagesOfAReleaseAndTheFleetServiceTakesThem(t *testing.T) {
	deviceType, registry, namespace, podman := releaseRegistry(t)
	root := testutil.RepoRoot(t)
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
	version := releaseVersion()
	osRepository := registry + "/" + namespace + "/" + deviceType + "-os"
	tickerRepository := registry + "/" + namespace + "/ticker"
	untagAfter(t, podman, env, osRepository+":"+version, tickerRepository+":"+version)

	stdout, stderr, exit := testutil.RunMake(t, env, imageBuildTimeout, append([]string{"device-images",
		"DEVICE_TYPE=" + deviceType, "VERSION=" + version, "NAMESPACE=" + namespace, "REGISTRY=" + registry}, hostMetrics()...)...)
	if exit != 0 {
		t.Fatalf("make device-images: exit %d; the end of stderr:\n%s", exit, lastLines(stderr, 40))
	}
	var images releaseImages
	testutil.DecodeOneJSON(t, stdout, &images)
	if images.DeviceType != deviceType || images.Version != version {
		t.Errorf("make device-images printed the device type %q and the version %q, want %q and %q",
			images.DeviceType, images.Version, deviceType, version)
	}
	if images.OSImage.Repository != osRepository || !registryDigestPattern.MatchString(images.OSImage.Digest) {
		t.Fatalf("make device-images printed the OS image %q at %q, want %s at a sha256 digest",
			images.OSImage.Repository, images.OSImage.Digest, osRepository)
	}
	if len(images.Apps) != 1 || images.Apps[0].Name != "ticker" {
		t.Fatalf("make device-images printed the apps %+v, want ticker alone", images.Apps)
	}
	tickerDigest, pinned := strings.CutPrefix(images.Apps[0].Image, tickerRepository+"@")
	if !pinned || !registryDigestPattern.MatchString(tickerDigest) {
		t.Fatalf("make device-images printed ticker's image %q, want %s@<sha256 digest>", images.Apps[0].Image, tickerRepository)
	}

	// The registry holds each image under the digest that was printed, and
	// its tag of the version names that image.
	for _, image := range []struct{ byDigest, byTag string }{
		{osRepository + "@" + images.OSImage.Digest, osRepository + ":" + version},
		{images.Apps[0].Image, tickerRepository + ":" + version},
	} {
		if id, tagged := pulled(t, podman, env, image.byDigest), pulled(t, podman, env, image.byTag); id != tagged {
			t.Errorf("%s is the image %s, but %s is the image %s", image.byDigest, id, image.byTag, tagged)
		}
	}
	labels, stderr, exit := testutil.Run(t, podman, env, nil, deviceMakeTimeout, "image", "inspect",
		"--format", `{{index .Labels "device.type"}} {{index .Labels "version"}}`, osRepository+"@"+images.OSImage.Digest)
	if exit != 0 || strings.TrimSpace(labels) != deviceType+" "+version {
		t.Errorf("the OS image the registry holds has the labels device.type and version %q (exit %d: %s), want %q",
			strings.TrimSpace(labels), exit, stderr, deviceType+" "+version)
	}

	// The fleet service takes what was printed as a device type and a
	// release of it, with nothing added but what a release asks of an app.
	stateDir, token := startFleetService(t, env, fleetd)
	create := func(what string, body map[string]any, into any) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode the %s: %v", what, err)
		}
		stdout, stderr, exit := testutil.Run(t, fleetctl, testutil.FleetctlEnv(t.TempDir()), strings.NewReader(string(raw)),
			deviceMakeTimeout, what, "create", "-", "--endpoint-url", "https://localhost:8443",
			"--ca-file", filepath.Join(stateDir, "ca.crt"), "--api-key", token)
		if exit != 0 {
			t.Fatalf("fleetctl %s create of %s: exit %d: %s", what, raw, exit, stderr)
		}
		if into != nil {
			testutil.DecodeOneJSON(t, stdout, into)
		}
	}
	create("device-type", map[string]any{
		"name": images.DeviceType, "os_image_repository": images.OSImage.Repository, "architecture": arch,
	}, nil)
	var release createdRelease
	create("release", map[string]any{
		"name": "r-" + version, "device_type": images.DeviceType, "os_image_digest": images.OSImage.Digest,
		"apps": []map[string]any{{
			"name": images.Apps[0].Name, "image": images.Apps[0].Image, "class": "independent", "activation": "restart",
		}},
	}, &release)
	if release.DeviceType != deviceType || release.OSImageDigest != images.OSImage.Digest ||
		len(release.Apps) != 1 || release.Apps[0].Image == nil || *release.Apps[0].Image != images.Apps[0].Image {
		t.Errorf("fleetctl release create printed %+v, want a release of %s with the OS image %s and ticker's image %s",
			release, deviceType, images.OSImage.Digest, images.Apps[0].Image)
	}
}

func TestAPushTheRegistryRefusesIsReportedAndPrintsNoImages(t *testing.T) {
	deviceType, registry, namespace, podman := releaseRegistry(t)
	// A file of logins that holds none: Podman pushes as nobody, which the
	// registry refuses.
	noLogin := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(noLogin, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loggedIn := testutil.MakeEnv(deviceMakeSettings)
	env := testutil.MakeEnv(append([]string{authFileEnv}, deviceMakeSettings...), authFileEnv+"="+noLogin)
	version := releaseVersion()
	osImage := registry + "/" + namespace + "/" + deviceType + "-os:" + version
	untagAfter(t, podman, loggedIn, osImage, registry+"/"+namespace+"/ticker:"+version)

	stdout, stderr, exit := testutil.RunMake(t, env, imageBuildTimeout, append([]string{"device-images",
		"DEVICE_TYPE=" + deviceType, "VERSION=" + version, "NAMESPACE=" + namespace, "REGISTRY=" + registry}, hostMetrics()...)...)
	if exit == 0 {
		t.Fatalf("make device-images without a login: exit 0, want a failure; it printed:\n%s", stdout)
	}
	if strings.TrimSpace(stdout) != "" {
		t.Errorf("make device-images without a login printed on stdout, want nothing:\n%s", stdout)
	}
	if want := "devkit: push-refused: " + osImage; !strings.Contains(stderr, want) {
		t.Errorf("stderr does not hold `%s`; its end:\n%s", want, lastLines(stderr, 20))
	}
	// With the login that may push, the registry still holds no such image.
	if _, _, exit := testutil.Run(t, podman, loggedIn, nil, deviceMakeTimeout, "pull", "--quiet", osImage); exit == 0 {
		t.Errorf("the registry holds %s after the push it refused", osImage)
	}
}

// buildDeviceImage runs `make image` for deviceType, with HOST_METRICS as
// hostMetricsEnv says, and asserts that it names, as its last line, the image
// it left under root.
func buildDeviceImage(t *testing.T, env []string, root, deviceType string) {
	t.Helper()
	stdout, stderr, exit := testutil.RunMake(t, env, imageBuildTimeout, append([]string{"image", "DEVICE_TYPE=" + deviceType}, hostMetrics()...)...)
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

// checkHostStatus asserts that the app agent of the device d reached the host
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
		if d.State != "running" {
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
