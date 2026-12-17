package device_test

// Private images: a fleet service that names a registry front sends its
// devices there, and a device pulls its app image and stages its OS image
// through the front with a credential it asked the front for, while the
// registry behind it serves the front alone.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/registry"
	"github.com/rhadp/fleetctl/internal/registry/registrytest"
	"github.com/rhadp/fleetctl/internal/testutil"
)

// upstreamHost is the registry the release's images are in, and
// upstreamLogin what it serves them for: the credential the front holds and
// no device does.
const upstreamHost = "ghcr.io"

// osPath is the path of osRepository, by which a device names the OS image
// at the front.
const osPath = "ns/os"

var upstreamLogin = registrytest.Credential{Username: "front", Password: "upstream-pass-5512"}

// lockedWriter is a buffer several goroutines write to.
type lockedWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// Lines returns what was written so far, one JSON object per line.
func (w *lockedWriter) Lines(t *testing.T) []map[string]any {
	t.Helper()
	w.mu.Lock()
	raw := w.buf.String()
	w.mu.Unlock()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("the front logged a line that is no JSON object: %q", line)
		}
		lines = append(lines, entry)
	}
	return lines
}

// frontedCloud is a cloud whose fleet service sends its devices to a
// registry front, with that front and the registry behind it.
type frontedCloud struct {
	*cloud
	// Front is the running front, and Host its registry endpoint's address,
	// which stands before every image reference a device is given.
	Front *registry.Front
	Host  string
	// Log is the front's log.
	Log *lockedWriter
	// Upstream is the registry behind the front, which serves nobody
	// without upstreamLogin. Its certificate names upstreamHost, and the
	// front connects to it for that name.
	Upstream *registrytest.Registry
	// PortHost is the same registry by an address of its own, a host with
	// a port: localhost:<port>, which its certificate names too.
	PortHost string
}

// startFrontedCloud starts a cloud whose fleet service is given the two
// addresses of a registry front, the front itself at the cloud's broker,
// under the cloud's CA, and the registry behind it.
func startFrontedCloud(t *testing.T) *frontedCloud {
	t.Helper()
	// The fleet service is told the front's addresses when it starts, which
	// is before the front can: it needs the broker.
	registryAddr, credentialAddr := testutil.ClaimPort(t), testutil.ClaimPort(t)
	c := startCloudWith(t, fleetdtest.Config{
		RegistryPublicURL:     "https://" + registryAddr,
		RegistryCredentialURL: "https://" + credentialAddr,
	})
	up := registrytest.Start(t, registrytest.Options{Names: []string{upstreamHost, "localhost"}, Basic: &upstreamLogin})
	_, port, err := net.SplitHostPort(up.Host)
	if err != nil {
		t.Fatalf("the registry's address %s: %v", up.Host, err)
	}
	portHost := net.JoinHostPort("localhost", port)

	dir := t.TempDir()
	file := func(name string, content []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		return path
	}
	// The credential endpoint's certificate is under the fleet's CA, which
	// is what a device trusts there.
	server, err := pki.NewServerCert(c.Broker.CA, time.Now(), nil, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make the credential endpoint's certificate: %v", err)
	}
	certFile, keyFile := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	if err := server.Write(certFile, keyFile); err != nil {
		t.Fatalf("write the credential endpoint's certificate: %v", err)
	}
	clientCert, clientKey := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	if err := c.Broker.ClientCert(t, broker.FleetRegistry).Write(clientCert, clientKey); err != nil {
		t.Fatalf("write the front's broker client certificate: %v", err)
	}
	credentials, err := json.Marshal(map[string]any{"registries": map[string]any{
		upstreamHost: map[string]string{"username": upstreamLogin.Username, "password": upstreamLogin.Password},
		portHost:     map[string]string{"username": upstreamLogin.Username, "password": upstreamLogin.Password},
	}})
	if err != nil {
		t.Fatal(err)
	}
	log := &lockedWriter{}
	var front *registry.Front
	err = testutil.ListenWhenFree(func() (err error) {
		front, err = registry.Start(registry.Options{
			RegistryAddr: registryAddr, CredentialAddr: credentialAddr,
			CertFile: certFile, KeyFile: keyFile, CAFile: c.Broker.CAFile,
			SigningKeyFile:          file("signing.key", bytes.Repeat([]byte("k"), registry.MinSigningKey)),
			UpstreamCredentialsFile: file("credentials.json", credentials),
			UpstreamCAFile:          file("upstream-ca.crt", up.CAPEM()),
			UpstreamDial:            map[string]string{upstreamHost: up.Host},
			BrokerURL:               c.Broker.URL, BrokerClientCertFile: clientCert, BrokerClientKeyFile: clientKey,
			BrokerRetryCap: 200 * time.Millisecond,
			Log:            log,
		})
		return err
	})
	if err != nil {
		t.Fatalf("start the registry front: %v", err)
	}
	t.Cleanup(func() { _ = front.Close() })
	return &frontedCloud{cloud: c, Front: front, Host: registryAddr, Log: log, Upstream: up, PortHost: portHost}
}

// AddImage stores an image in the repository repo of the registry behind
// the front, a manifest with a config and one layer, and returns its digest.
func (c *frontedCloud) AddImage(repo, content string) string {
	config := c.Upstream.AddBlob(repo, []byte(`{"image":"`+content+`"}`))
	layer := c.Upstream.AddBlob(repo, []byte("layer of "+content))
	return c.Upstream.AddManifest(repo, registrytest.ManifestType, registrytest.Manifest(config, layer))
}

// fetchThroughFront is the part of a stand-in that pulls: a shell function
// `fetch <reference> <auth file>` that asks the registry of the reference
// for the image's manifest, over plain HTTP, with the credential the auth
// file holds for that registry, and notes the credential in the file
// `.logins` beside the stand-in. It fails unless the answer is 200, as a
// pull of an image the registry does not serve this credential does. A pull
// that was served goes on for as long as the file `.hold` is beside the
// stand-in, as a pull of many layers does.
const fetchThroughFront = `
fetch() {
    host=${1%%/*}
    rest=${1#*/}
    auth=$(tr -d ' \n' <"$2" | sed -n 's/.*"'"$host"'":{"auth":"\([^"]*\)".*/\1/p')
    printf '%s\n' "$auth" >>"$(dirname "$0")/.logins"
    status=$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 \
        -H "Authorization: Basic $auth" \
        -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
        "http://$host/v2/${rest%@*}/manifests/${rest##*@}")
    [ "$status" = 200 ] || return 1
    while [ -e "$(dirname "$0")/.hold" ]; do sleep 0.1; done
}
`

// listTagsThroughFront is the part of the skopeo stand-in that lists a
// repository's tags, as `skopeo inspect` does unless it is given --no-tags:
// a shell function `list_tags <reference> <auth file>` that asks the
// registry of the reference for the tags of its repository, with the
// credential the auth file holds for that registry. It fails unless the
// answer is 200, as skopeo inspect does.
const listTagsThroughFront = `
list_tags() {
    host=${1%%/*}
    rest=${1#*/}
    auth=$(tr -d ' \n' <"$2" | sed -n 's/.*"'"$host"'":{"auth":"\([^"]*\)".*/\1/p')
    status=$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 \
        -H "Authorization: Basic $auth" \
        "http://$host/v2/${rest%@*}/tags/list")
    [ "$status" = 200 ]
}
`

// inspectingStandIn is the stand-in for skopeo that fetches before it
// answers `skopeo inspect [--no-tags] [--authfile <file>] docker://<reference>`:
// it runs `fetch` with the reference and the auth file, and `list_tags`
// too unless it was given --no-tags, and exits 125 when either fails, with
// its call recorded, as skopeo fails when the registry serves no tag list.
// Then it is body, the stand-in it replaces.
func inspectingStandIn(body string) string {
	return "#!/bin/sh\n" + fetchThroughFront + listTagsThroughFront + `
if [ "$1" = inspect ]; then
    tags=yes auth= reference= previous=
    for arg in "$@"; do
        case "$arg" in
            --no-tags) tags=no ;;
            docker://*) reference=${arg#docker://} ;;
        esac
        [ "$previous" = --authfile ] && auth=$arg
        previous=$arg
    done
    if ! fetch "$reference" "$auth" || { [ "$tags" = yes ] && ! list_tags "$reference" "$auth"; }; then
        printf 'skopeo %s\n' "$*" >>"$(dirname "$0")/.calls"
        echo "skopeo inspect: the registry did not serve the image or its tags" >&2
        exit 125
    fi
fi
` + body
}

// pullingStandIn is a stand-in that fetches before it answers: when its
// first argument is verb, it runs `fetch` with what the two expressions name,
// the reference and the auth file, and exits 125 when that fails, with its
// call recorded. Then it is body, the stand-in it replaces.
func pullingStandIn(name, verb, reference, authFile, body string) string {
	return "#!/bin/sh\n" + fetchThroughFront +
		"if [ \"$1\" = " + verb + " ]; then\n" +
		"    if ! fetch \"" + reference + "\" \"" + authFile + "\"; then\n" +
		"        printf '" + name + " %s\\n' \"$*\" >>\"$(dirname \"$0\")/.calls\"\n" +
		"        echo \"" + name + " " + verb + ": the registry did not serve the image\" >&2\n" +
		"        exit 125\n" +
		"    fi\n" +
		"fi\n" +
		body
}

// PullThroughRegistries replaces the device's stand-ins for podman, skopeo
// and bootc with ones that fetch the image they are asked for from the
// registry its reference names, with the credential of the auth file each
// program reads: podman the one REGISTRY_AUTH_FILE names, skopeo the one
// after --authfile, bootc the host agent's. Otherwise they are the stand-ins
// they replace, bootc the one with slots.
func (d *device) PullThroughRegistries(t *testing.T) {
	t.Helper()
	// podman pull <reference>
	d.script(t, filepath.Join(d.StandIns, "podman"),
		pullingStandIn("podman", "pull", "$2", "$REGISTRY_AUTH_FILE", standIn(t)))
	// skopeo inspect [--no-tags] --authfile <file> docker://<reference>
	d.script(t, filepath.Join(d.HostStandIns, "skopeo"), inspectingStandIn(standIn(t)))
	// bootc switch <reference>
	d.script(t, filepath.Join(d.HostStandIns, "bootc"),
		pullingStandIn("bootc", "switch", "$2", d.hostAuthFile(), bootcWithSlots))
}

// hostAuthFile is the host agent's auth file on the device.
func (d *device) hostAuthFile() string { return filepath.Join(d.path("ostree"), "auth.json") }

// logins returns the credentials the stand-ins in dir fetched with, each as
// username and password.
func logins(t *testing.T, dir string) [][2]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, ".logins"))
	if err != nil {
		t.Fatalf("read the credentials the stand-ins fetched with: %v", err)
	}
	var found [][2]string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		decoded, err := base64.StdEncoding.DecodeString(line)
		username, password, ok := strings.Cut(string(decoded), ":")
		if err != nil || !ok {
			t.Fatalf("a stand-in fetched with %q, which is no credential of an auth file", line)
		}
		found = append(found, [2]string{username, password})
	}
	return found
}

// authFilesLeft lists the files under the app agent's runtime directory and
// the host agent's auth file, where they exist.
func (d *device) authFilesLeft(t *testing.T) []string {
	t.Helper()
	var left []string
	_ = filepath.WalkDir(d.path("run"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			left = append(left, path)
		}
		return nil
	})
	if _, err := os.Stat(d.hostAuthFile()); err == nil {
		left = append(left, d.hostAuthFile())
	}
	return left
}

// rollOut has the operator run a device on the release r1, which asks for
// nothing, in a fleet in safe mode, and then roll out r2, whose app app is
// appImage and whose OS image is osDigest's. It returns once the device has
// pulled the app through the front by its path and staged the OS, held for
// approval, with the device and its app agent.
func (c *frontedCloud) rollOut(t *testing.T, app, appImage, appDigest, osDigest string) (*device, *process) {
	t.Helper()
	frontApp := c.Host + "/ns/" + app + "@" + appDigest
	release := func(name, digest string, apps ...map[string]any) {
		if apps == nil {
			apps = []map[string]any{}
		}
		c.create(t, "release", map[string]any{"name": name, "device_type": deviceType, "os_image_digest": digest, "apps": apps})
	}
	release("r1", bootedDigest)
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c.cloud, "--ask-again-seconds", "1", "--health-timeout-seconds", "3")
	d.slotFile(t, "booted", bootcSlot(bootedImage, bootedDigest, bootedVersion))
	d.slotFile(t, "rollback", bootcSlot(rollbackImage, rollbackDigest, rollbackVersion))
	d.slotFile(t, "staged", nil)
	d.slotFile(t, "incoming", bootcSlot(c.Host+"/"+osPath, osDigest, "3.0"))
	d.PullThroughRegistries(t)
	d.AnswerHostStandIn(t, "skopeo inspect", 0, `{"Labels":{"device.type":"`+deviceType+`"}}`)
	d.AnswerStandIn(t, inspectCall(frontApp), 0, appDigest+" 1f0e9d2")
	takenIn(t, c.cloud, d.DID, reconcileLimit)
	c.Fleetctl(t, "fleet", "set", fleetName, "--update-mode", "safe")
	takenIn(t, c.cloud, d.DID, reconcileLimit)

	release("r2", osDigest, independentApp(app, appImage, "message = \"one\"\n"))
	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r2")
	eventually(t, 60*time.Second, func() string {
		diagnosis := fmt.Sprintf("the app agent's log:\n%s\nthe host agent's log:\n%s\nthe front's log: %v", qm.Log(), d.HostAgent.Log(), c.Log.Lines(t))
		update := c.ShowOS(t, d.DID).Actual.OSUpdate
		if update == nil || update.State != "awaiting-approval" || text(update.Digest) != osDigest {
			return fmt.Sprintf("fleetctl device show prints the OS update %+v, want awaiting-approval for %s; %s", update, osDigest, diagnosis)
		}
		if count(d.StandInCalls(t), "podman pull "+frontApp) == 0 {
			return fmt.Sprintf("the stand-in for podman recorded no pull of %s: %v; %s", frontApp, d.StandInCalls(t), diagnosis)
		}
		return ""
	})
	return d, qm
}

func TestADevicePullsItsAppAndStagesItsOSThroughTheRegistryFrontWithACredentialOfItsOwn(t *testing.T) {
	const app = "gateway"
	c := startFrontedCloud(t)
	appDigest := c.AddImage("ns/"+app, "the app")
	osDigest := c.AddImage("ns/os", "the OS")
	appImage := upstreamHost + "/ns/" + app + "@" + appDigest
	// The device names each image by the front and its path alone, and is
	// not told the registry it is in.
	frontApp := c.Host + "/ns/" + app + "@" + appDigest
	frontOS := c.Host + "/" + osPath + "@" + osDigest

	// The operator rolls out a release with a private app image and a
	// private OS image: the device pulls the one and stages the other, and
	// the reboot into the new OS is held for approval.
	d, qm := c.rollOut(t, app, appImage, appDigest, osDigest)
	host := d.HostAgent

	// Each program was given a reference of the front, and its arguments
	// carry no credential.
	for _, call := range d.StandInCalls(t) {
		if strings.HasPrefix(call, "podman pull ") && call != "podman pull "+frontApp {
			t.Errorf("the stand-in for podman recorded %q, want pulls of %s alone", call, frontApp)
		}
	}
	wantHost := []string{
		"skopeo inspect --no-tags --authfile " + d.hostAuthFile() + " docker://" + frontOS,
		"bootc switch " + frontOS,
	}
	if got := d.hostChanges(t); strings.Join(got, "\n") != strings.Join(wantHost, "\n") {
		t.Errorf("the host's stand-ins' record holds %v, want %v", got, wantHost)
	}

	// Every fetch was made with a credential the front issued this device,
	// which neither agent wrote into its output.
	fetched := append(logins(t, d.StandIns), logins(t, d.HostStandIns)...)
	if len(fetched) != 3 {
		t.Errorf("the stand-ins fetched %d times, want podman, skopeo and bootc once each", len(fetched))
	}
	passwords := map[string]bool{}
	for _, login := range fetched {
		if login[0] != d.DID || login[1] == "" {
			t.Errorf("a stand-in fetched as %q, want as the device %s with a password", login[0], d.DID)
		}
		passwords[login[1]] = true
	}
	for password := range passwords {
		if password == "" {
			continue
		}
		for name, output := range map[string]string{"app agent": qm.Log(), "host agent": host.Log()} {
			if strings.Contains(output, password) || strings.Contains(output, base64.StdEncoding.EncodeToString([]byte(d.DID+":"+password))) {
				t.Errorf("the %s's output holds the password the front issued", name)
			}
		}
	}

	// The front served this device both manifests.
	served := map[string]bool{}
	for _, line := range c.Log.Lines(t) {
		if line["event"] == "request" && line["status"] == float64(200) && line["did"] == d.DID {
			served[fmt.Sprint(line["repository"], "@", line["digest"])] = true
		}
	}
	for _, image := range []string{appImage, osRepository + "@" + osDigest} {
		if !served[image] {
			t.Errorf("the front's log has no request line with status 200 for %s under %s: %v", image, d.DID, c.Log.Lines(t))
		}
	}

	// The registry behind the front served the front's credential alone,
	// and was never shown the device's.
	held := "Basic " + base64.StdEncoding.EncodeToString([]byte(upstreamLogin.Username+":"+upstreamLogin.Password))
	asked := map[string]bool{}
	for _, req := range c.Upstream.Requests() {
		switch {
		case req.Authorization == held:
			asked[req.Path[strings.LastIndex(req.Path, "/")+1:]] = true
		case req.Authorization != "":
			t.Errorf("the registry was shown another credential than the front's: %s %s", req.Method, req.Path)
		}
		for password := range passwords {
			if password != "" && strings.Contains(req.Authorization, password) {
				t.Errorf("the registry was shown the device's password: %s %s", req.Method, req.Path)
			}
		}
	}
	for _, digest := range []string{appDigest, osDigest} {
		if !asked[digest] {
			t.Errorf("the registry was not asked for %s with the front's credential: %+v", digest, c.Upstream.Requests())
		}
	}

	// No credential stays on the device.
	if left := d.authFilesLeft(t); len(left) != 0 {
		t.Errorf("auth files are left on the device: %v", left)
	}
}

func TestADevicePullsAnAppOfARegistryWithAPortThroughTheRegistryFront(t *testing.T) {
	const app = "gateway"
	c := startFrontedCloud(t)
	appDigest := c.AddImage("ns/"+app, "the app")
	osDigest := c.AddImage("ns/os", "the OS")
	// The release names the app by the registry's address with its port.
	appImage := c.PortHost + "/ns/" + app + "@" + appDigest
	frontOS := c.Host + "/" + osPath + "@" + osDigest

	// The operator rolls out a release whose app is in the registry with a
	// port: the device pulls it and stages its OS, held for approval.
	d, _ := c.rollOut(t, app, appImage, appDigest, osDigest)

	// The fleet service holds nothing back.
	status, raw := c.Service.Do(t, http.MethodGet, "/api/v1/devices/"+d.DID, c.Service.AdminToken, nil)
	var shown struct {
		Conditions []struct {
			Type string `json:"type"`
		} `json:"conditions"`
	}
	if fleetdtest.Decode(t, raw, &shown); status != http.StatusOK || len(shown.Conditions) != 0 {
		t.Errorf("the device is shown with status %d and the conditions %+v, want none: %s", status, shown.Conditions, raw)
	}

	// Every program was given the front and the path alone: no recorded
	// reference names the registry the image is in.
	calls := append(d.StandInCalls(t), d.hostChanges(t)...)
	for _, call := range calls {
		if strings.Contains(call, c.PortHost) || strings.Contains(call, upstreamHost) {
			t.Errorf("a stand-in recorded %q, which names the upstream registry", call)
		}
	}
	wantHost := []string{
		"skopeo inspect --no-tags --authfile " + d.hostAuthFile() + " docker://" + frontOS,
		"bootc switch " + frontOS,
	}
	if got := d.hostChanges(t); strings.Join(got, "\n") != strings.Join(wantHost, "\n") {
		t.Errorf("the host's stand-ins' record holds %v, want %v", got, wantHost)
	}

	// The front's log names the registry with the port as the app's
	// repository, and served both manifests to the device.
	served := map[string]bool{}
	for _, line := range c.Log.Lines(t) {
		if line["event"] == "request" && line["kind"] == "manifest" && line["status"] == float64(200) && line["did"] == d.DID {
			served[fmt.Sprint(line["repository"], "@", line["digest"])] = true
		}
	}
	for _, image := range []string{appImage, osRepository + "@" + osDigest} {
		if !served[image] {
			t.Errorf("the front's log has no manifest request line with status 200 for %s under %s: %v", image, d.DID, c.Log.Lines(t))
		}
	}
}

func TestAnAgentStoppedDuringAPullThroughTheRegistryFrontLeavesNoAuthFile(t *testing.T) {
	const app = "gateway"
	c := startFrontedCloud(t)
	appDigest := c.AddImage("ns/"+app, "the app")
	osDigest := c.AddImage("ns/os", "the OS")
	appImage := upstreamHost + "/ns/" + app + "@" + appDigest

	c.create(t, "release", map[string]any{"name": "r1", "device_type": deviceType, "os_image_digest": bootedDigest, "apps": []map[string]any{}})
	c.CreateFleet(t, "r1")
	d, qm, _ := connectedDevice(t, c.cloud, "--ask-again-seconds", "1")
	host := d.HostAgent
	d.slotFile(t, "booted", bootcSlot(bootedImage, bootedDigest, bootedVersion))
	d.slotFile(t, "rollback", bootcSlot(rollbackImage, rollbackDigest, rollbackVersion))
	d.slotFile(t, "staged", nil)
	d.slotFile(t, "incoming", bootcSlot(c.Host+"/"+osPath, osDigest, "3.0"))
	d.PullThroughRegistries(t)
	d.AnswerHostStandIn(t, "skopeo inspect", 0, `{"Labels":{"device.type":"`+deviceType+`"}}`)
	takenIn(t, c.cloud, d.DID, reconcileLimit)

	// Both pulls are served and then go on: podman's of the app image, and
	// skopeo's look at the OS image, each with its auth file in place.
	holds := []string{filepath.Join(d.StandIns, ".hold"), filepath.Join(d.HostStandIns, ".hold")}
	release := func() {
		for _, hold := range holds {
			_ = os.Remove(hold)
		}
	}
	for _, hold := range holds {
		d.write(t, hold, "", 0o644)
	}
	t.Cleanup(release)
	c.create(t, "release", map[string]any{"name": "r2", "device_type": deviceType, "os_image_digest": osDigest,
		"apps": []map[string]any{independentApp(app, appImage, "message = \"one\"\n")}})
	c.Fleetctl(t, "fleet", "set", fleetName, "--release", "r2")
	eventually(t, 30*time.Second, func() string {
		if left := d.authFilesLeft(t); len(left) != 2 {
			return fmt.Sprintf("the auth files in place are %v, want the app agent's and the host agent's; the app agent's log:\n%s\nthe host agent's log:\n%s", left, qm.Log(), host.Log())
		}
		return ""
	})

	// Each agent is told to stop, as its service is stopped, and takes its
	// credential with it.
	qm.Stop(t)
	host.Stop(t)
	if left := d.authFilesLeft(t); len(left) != 0 {
		t.Errorf("auth files are left on the device after both agents stopped: %v", left)
	}
}
