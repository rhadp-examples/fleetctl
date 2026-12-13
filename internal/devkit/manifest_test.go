package devkit_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"github.com/txsvc/fleetctl/internal/devkit"
	"github.com/txsvc/fleetctl/internal/testutil"
)

// The manifest's keys, as far as the device image uses them. A key the
// manifest holds and these types do not name fails the tests: what the image
// holds is then not what they checked.
type (
	manifest struct {
		Name    string  `yaml:"name"`
		Content content `yaml:"content"`
		QM      struct {
			Content content `yaml:"content"`
		} `yaml:"qm"`
		Image struct {
			SELinuxMode string `yaml:"selinux_mode"`
		} `yaml:"image"`
		Auth struct {
			RootPassword string `yaml:"root_password"`
			SSHDConfig   struct {
				PasswordAuthentication bool `yaml:"PasswordAuthentication"`
				PermitRootLogin        any  `yaml:"PermitRootLogin"`
			} `yaml:"sshd_config"`
		} `yaml:"auth"`
	}
	content struct {
		RPMs            []string         `yaml:"rpms"`
		ContainerImages []containerImage `yaml:"container_images"`
		AddFiles        []addedFile      `yaml:"add_files"`
		ChmodFiles      []struct {
			Path string `yaml:"path"`
			Mode string `yaml:"mode"`
		} `yaml:"chmod_files"`
		MakeDirs []struct {
			Path    string `yaml:"path"`
			Mode    int    `yaml:"mode"`
			Parents bool   `yaml:"parents"`
			ExistOK bool   `yaml:"exist_ok"`
		} `yaml:"make_dirs"`
		Systemd struct {
			EnabledServices  []string `yaml:"enabled_services"`
			DisabledServices []string `yaml:"disabled_services"`
		} `yaml:"systemd"`
	}
	containerImage struct {
		Source    string `yaml:"source"`
		Tag       string `yaml:"tag"`
		Name      string `yaml:"name"`
		Transport string `yaml:"containers-transport"`
	}
	addedFile struct {
		Path       string `yaml:"path"`
		SourcePath string `yaml:"source_path"`
		Text       string `yaml:"text"`
		URL        string `yaml:"url"`
		SourceGlob string `yaml:"source_glob"`
	}
)

// manifestFile is the device image's manifest, relative to the repository's
// root.
const manifestFile = "device/manifests/device.aib.yml"

// Where the image keeps the units of the host and the quadlets of QM.
const (
	hostUnitDir  = "/usr/lib/systemd/system/"
	qmQuadletDir = "/etc/containers/systemd/"
)

// loadManifest reads the device image's manifest and returns it with its
// text.
func loadManifest(t *testing.T) (manifest, string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), filepath.FromSlash(manifestFile)))
	if err != nil {
		t.Fatalf("read the manifest: %v", err)
	}
	return parseManifest(t, manifestFile, b), string(b)
}

// parseManifest parses b, the manifest name, and fails the test for a key
// the manifest's types do not name.
func parseManifest(t *testing.T, name string, b []byte) manifest {
	t.Helper()
	var m manifest
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return m
}

// added returns the file c adds at path, and fails the test when it adds
// none.
func added(t *testing.T, c content, at string) addedFile {
	t.Helper()
	for _, f := range c.AddFiles {
		if f.Path == at {
			return f
		}
	}
	t.Fatalf("the manifest adds no file %s", at)
	return addedFile{}
}

// sourceOf is the path of f's source relative to the repository's root: the
// manifest names it relative to itself.
func sourceOf(t *testing.T, f addedFile) string {
	t.Helper()
	if f.SourcePath == "" {
		t.Fatalf("%s is not added from a file of the repository", f.Path)
	}
	return path.Join(path.Dir(manifestFile), f.SourcePath)
}

// read returns the content of the file of the repository that the manifest
// adds at path.
func read(t *testing.T, c content, at string) string {
	t.Helper()
	source := sourceOf(t, added(t, c, at))
	b, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), filepath.FromSlash(source)))
	if err != nil {
		t.Fatalf("read the source of %s: %v", at, err)
	}
	return string(b)
}

// values returns what the unit file text sets key to in section, one entry
// per line that sets it.
func values(text, section, key string) []string {
	var out []string
	current := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			current = strings.Trim(line, "[]")
		case current == section:
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == key {
				out = append(out, strings.TrimSpace(v))
			}
		}
	}
	return out
}

// words splits every value into its words.
func words(vals []string) []string {
	var out []string
	for _, v := range vals {
		out = append(out, strings.Fields(v)...)
	}
	return out
}

// withoutComments is text without its comment lines.
func withoutComments(text string) string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// qmMount is one mount of the QM container, as QM's launcher reads it from
// a JSON file under /etc/qmc.conf.d.
type qmMount struct {
	Source      string   `json:"source"`
	Destination string   `json:"destination"`
	Options     []string `json:"options"`
}

// qmDropIn returns the mounts of the one file the manifest adds under
// /etc/qmc.conf.d, which may set nothing else, and the file's text.
func qmDropIn(t *testing.T, m manifest) ([]qmMount, string) {
	t.Helper()
	var at []string
	for _, f := range m.Content.AddFiles {
		if strings.HasPrefix(f.Path, "/etc/qmc.conf.d/") {
			at = append(at, f.Path)
		}
	}
	if len(at) != 1 {
		t.Fatalf("the manifest adds %d files under /etc/qmc.conf.d, want one: %q", len(at), at)
	}
	text := read(t, m.Content, at[0])
	var conf struct {
		Mounts []qmMount `json:"mounts"`
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&conf); err != nil {
		t.Fatalf("%s is not the JSON QM's launcher reads, with mounts and nothing else: %v\n%s", at[0], err, text)
	}
	return conf.Mounts, text
}

func TestManifestRunsDeviceStateAndTheHostAgentAsEnabledHostServices(t *testing.T) {
	m, _ := loadManifest(t)
	const (
		linkSocket  = "/run/hostlink/hostlink.sock"
		stateSocket = "/run/device-state/device-state.sock"
	)
	for _, program := range []string{"device-state", "host-agent"} {
		bin := added(t, m.Content, "/usr/bin/"+program)
		if got, want := sourceOf(t, bin), "device/build/"+program; got != want {
			t.Errorf("/usr/bin/%s comes from %s, want %s, where the programs' build leaves it", program, got, want)
		}
		executable := false
		for _, c := range m.Content.ChmodFiles {
			if c.Path == "/usr/bin/"+program && c.Mode == "0755" {
				executable = true
			}
		}
		if !executable {
			t.Errorf("the manifest does not make /usr/bin/%s executable", program)
		}
		if !slices.Contains(m.Content.Systemd.EnabledServices, program+".service") {
			t.Errorf("%s.service is not enabled: %q", program, m.Content.Systemd.EnabledServices)
		}
	}

	state := read(t, m.Content, hostUnitDir+"device-state.service")
	start := values(state, "Service", "ExecStart")
	if len(start) != 1 || !strings.HasPrefix(start[0], "/usr/bin/device-state serve") {
		t.Errorf("device-state.service does not start `/usr/bin/device-state serve`: %q", start)
	}
	// The unit names the socket itself and does not leave it to the
	// program's default: the host agent's unit names the same path below.
	if args := words(start); !hasWords(strings.Join(args, " "), "--socket", stateSocket) {
		t.Errorf("device-state.service does not pass --socket %s: %q", stateSocket, start)
	}

	agent := read(t, m.Content, hostUnitDir+"host-agent.service")
	start = values(agent, "Service", "ExecStart")
	if len(start) != 1 || !strings.HasPrefix(start[0], "/usr/bin/host-agent ") {
		t.Fatalf("host-agent.service does not start /usr/bin/host-agent: %q", start)
	}
	args := words(start)
	for flag, want := range map[string]string{
		"--socket":              linkSocket,
		"--device-state-socket": stateSocket,
		"--machine-id-file":     "/etc/machine-id",
	} {
		at := slices.Index(args, flag)
		if at < 0 || at+1 >= len(args) || args[at+1] != want {
			t.Errorf("host-agent.service does not pass %s %s: %q", flag, want, start)
		}
	}
	for _, key := range []string{"After", "Requires"} {
		if !slices.Contains(words(values(agent, "Unit", key)), "device-state.service") {
			t.Errorf("host-agent.service has no %s=device-state.service", key)
		}
	}
	if dirs := words(values(agent, "Service", "RuntimeDirectory")); !slices.Contains(dirs, "hostlink") {
		t.Errorf("host-agent.service does not have systemd make /run/hostlink: RuntimeDirectory=%q", dirs)
	}
}

func TestManifestHoldsTickerAndTheQMAgentAsQuadletsInQM(t *testing.T) {
	m, _ := loadManifest(t)
	images := map[string]string{
		"ticker":   "localhost/fleet-ticker",
		"qm-agent": "localhost/fleet-qm-agent",
	}
	for program, image := range images {
		found := false
		for _, ci := range m.QM.Content.ContainerImages {
			if ci.Source != image {
				continue
			}
			found = true
			if ci.Transport != "containers-storage" {
				t.Errorf("the image %s is not read from Podman's storage, where the build leaves it: containers-transport %q", image, ci.Transport)
			}
			if ci.Tag != "latest" {
				t.Errorf("the image %s has the tag %q, want latest", image, ci.Tag)
			}
			if ci.Name != "" && ci.Name != image {
				t.Errorf("the image %s is embedded as %s", image, ci.Name)
			}
		}
		if !found {
			t.Errorf("qm.content.container_images does not name %s: %+v", image, m.QM.Content.ContainerImages)
		}

		unit := read(t, m.QM.Content, qmQuadletDir+program+".container")
		if got := values(unit, "Container", "Image"); len(got) != 1 || got[0] != image+":latest" {
			t.Errorf("%s.container runs the image %q, want %s:latest", program, got, image)
		}
		if got := values(unit, "Install", "WantedBy"); len(got) == 0 {
			t.Errorf("%s.container is not started at boot: it has no WantedBy", program)
		}
	}

	ticker := read(t, m.QM.Content, qmQuadletDir+"ticker.container")
	if got := values(ticker, "Container", "HealthCmd"); len(got) != 1 || got[0] != "ticker health" {
		t.Errorf("ticker.container has the health check %q, want `ticker health`", got)
	}
	const config = "/etc/ticker/config.toml"
	mounted := false
	for _, v := range values(ticker, "Container", "Volume") {
		parts := strings.Split(v, ":")
		if len(parts) >= 2 && parts[0] == config && parts[1] == config {
			mounted = true
		}
	}
	if !mounted {
		t.Errorf("ticker.container does not mount %s: %q", config, values(ticker, "Container", "Volume"))
	}

	var settings map[string]any
	if _, err := toml.Decode(read(t, m.QM.Content, config), &settings); err != nil {
		t.Fatalf("ticker's config is not TOML: %v", err)
	}
	if message, _ := settings["message"].(string); message == "" {
		t.Errorf("ticker's config has no message, which ticker requires: %v", settings)
	}
	for key := range settings {
		if !slices.Contains([]string{"message", "name", "interval_seconds", "health_listen"}, key) {
			t.Errorf("ticker's config holds the key %s, which ticker refuses", key)
		}
	}

	if len(m.Content.ContainerImages) != 0 {
		t.Errorf("the host's content holds container images: %+v", m.Content.ContainerImages)
	}
	for _, f := range m.Content.AddFiles {
		if strings.HasSuffix(f.Path, ".container") || strings.HasPrefix(f.Path, "/etc/ticker/") {
			t.Errorf("the host's content holds %s, which belongs in QM", f.Path)
		}
	}
}

// runPath matches a path under /run.
var runPath = regexp.MustCompile(`/run(/[A-Za-z0-9._/-]*)?`)

func TestManifestSharesOnlyTheHostLinkDirectoryOfRunIntoQM(t *testing.T) {
	m, _ := loadManifest(t)
	mounts, dropIn := qmDropIn(t, m)
	if !slices.ContainsFunc(mounts, func(mt qmMount) bool {
		return mt.Source == "/run/hostlink" && mt.Destination == "/run/hostlink"
	}) {
		t.Errorf("the QM drop-in does not mount /run/hostlink at /run/hostlink: %+v", mounts)
	}
	for _, p := range runPath.FindAllString(dropIn, -1) {
		if p != "/run/hostlink" {
			t.Errorf("the QM drop-in names %s: of the host's /run, QM sees /run/hostlink and nothing else", p)
		}
	}

	agent := read(t, m.QM.Content, qmQuadletDir+"qm-agent.container")
	var hostPaths []string
	for _, v := range values(agent, "Container", "Volume") {
		hostPaths = append(hostPaths, strings.Split(v, ":")[0])
	}
	slices.Sort(hostPaths)
	// Besides the socket's directory and the seed, the agent has one
	// directory of QM's own /var, where its key outlives the container, what
	// it acts on QM's apps with: the directories of the sockets of QM's
	// Podman and systemd, and the one of QM's quadlet units, and the
	// directory of the logger's archives, which it keeps within their limits.
	want := []string{"/etc/containers/systemd", "/etc/fleet/seed", "/run/hostlink", "/run/podman", "/run/systemd", "/var/lib/qm-agent", "/var/log/pcp/pmlogger/fleet"}
	if !slices.Equal(hostPaths, want) {
		t.Errorf("qm-agent.container mounts %q, want %q and nothing else", hostPaths, want)
	}
	for _, v := range values(agent, "Container", "Volume") {
		if parts := strings.Split(v, ":"); len(parts) < 2 || parts[0] != parts[1] {
			t.Errorf("qm-agent.container mounts %q, want every path where QM has it: a unit the agent writes names files by QM's paths", v)
		}
	}
	// A volume whose source is missing fails the container's start: QM's
	// tmpfiles.d makes the archive directory at every boot, before it.
	var archiveDirMade bool
	for _, f := range m.QM.Content.AddFiles {
		if strings.HasPrefix(f.Path, "/usr/lib/tmpfiles.d/") || strings.HasPrefix(f.Path, "/etc/tmpfiles.d/") {
			for _, line := range strings.Split(read(t, m.QM.Content, f.Path), "\n") {
				if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "d" && fields[1] == "/var/log/pcp/pmlogger/fleet" {
					archiveDirMade = true
				}
			}
		}
	}
	if !archiveDirMade {
		t.Error("no tmpfiles.d file of QM's content makes /var/log/pcp/pmlogger/fleet, which qm-agent.container mounts")
	}
	if got := values(agent, "Service", "StateDirectory"); !slices.Equal(got, []string{"qm-agent"}) {
		t.Errorf("qm-agent.container sets StateDirectory=%q, want qm-agent: nothing else makes /var/lib/qm-agent before the container mounts it", got)
	}
	for _, key := range []string{"Mount", "AddDevice"} {
		if got := values(agent, "Container", key); len(got) != 0 {
			t.Errorf("qm-agent.container sets %s=%q, which could show it more of QM", key, got)
		}
	}
	// QM's systemd answers only a caller of its own PID namespace.
	if got := values(agent, "Container", "PodmanArgs"); !slices.Equal(got, []string{"--pid=host"}) {
		t.Errorf("qm-agent.container sets PodmanArgs=%q, want --pid=host and nothing else", got)
	}
}

// programsContainerfile builds the device programs and QM's two images.
const programsContainerfile = "device/Containerfile"

func TestTheQMAgentsUnitAndImageGiveItQMsPodmanAndSystemd(t *testing.T) {
	m, _ := loadManifest(t)
	agent := read(t, m.QM.Content, qmQuadletDir+"qm-agent.container")
	// The client finds QM's Podman at the socket, which exists only once
	// the socket's unit runs.
	if got := values(agent, "Container", "Environment"); !slices.Equal(got, []string{"CONTAINER_HOST=unix:///run/podman/podman.sock"}) {
		t.Errorf("qm-agent.container sets Environment=%q, want CONTAINER_HOST=unix:///run/podman/podman.sock", got)
	}
	for _, key := range []string{"Requires", "After"} {
		if got := values(agent, "Unit", key); !slices.Equal(got, []string{"podman.socket"}) {
			t.Errorf("qm-agent.container sets %s=%q in [Unit], want podman.socket", key, got)
		}
	}

	// The image holds the two programs the agent runs, by the names it
	// runs them by.
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), filepath.FromSlash(programsContainerfile)))
	if err != nil {
		t.Fatal(err)
	}
	_, stage, found := strings.Cut(string(raw), " AS qm-agent-files\n")
	if !found {
		t.Fatalf("%s has no stage qm-agent-files", programsContainerfile)
	}
	for _, want := range []string{"podman-remote", "systemd", "ln -s podman-remote /usr/bin/podman"} {
		if !strings.Contains(stage, want) {
			t.Errorf("the stage qm-agent-files of %s does not hold `%s`:\n%s", programsContainerfile, want, stage)
		}
	}
	// The image itself is one layer of those files: the image builder
	// cannot copy a layer that marks files of the base image as removed.
	if !strings.Contains(stage, "FROM scratch AS qm-agent\nCOPY --from=qm-agent-files / /\n") {
		t.Errorf("%s does not make the image qm-agent one layer of the files of qm-agent-files:\n%s", programsContainerfile, stage)
	}
}

func TestManifestTakesTheDeviceTypeFromTheBuildAndNamesNone(t *testing.T) {
	m, text := loadManifest(t)
	f := added(t, m.Content, "/usr/lib/fleet/device-type")
	if got, want := sourceOf(t, f), "device/build/device-type"; got != want {
		t.Errorf("/usr/lib/fleet/device-type comes from %s, want %s, which the build writes from the device type it was given", got, want)
	}
	if f.Text != "" {
		t.Errorf("/usr/lib/fleet/device-type has the text %q in the manifest: the manifest names no device type", f.Text)
	}
	for _, literal := range []string{"demo-a", "demo-b", "device.type"} {
		if strings.Contains(withoutComments(text), literal) {
			t.Errorf("the manifest names %q: the device type and its label come from the build", literal)
		}
	}
	ignored, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	if !slices.Contains(strings.Split(string(ignored), "\n"), "/device/build/") {
		t.Error(".gitignore does not ignore /device/build/, so a build's device type could be committed")
	}
}

func TestManifestAllowsRootToLogInWithTheDocumentedPassword(t *testing.T) {
	m, _ := loadManifest(t)
	hash := m.Auth.RootPassword
	if !strings.HasPrefix(hash, "$6$") {
		t.Fatalf("auth.root_password is not a SHA-512 crypt hash: %q", hash)
	}

	doc, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), "docs", "device.md"))
	if err != nil {
		t.Fatalf("read docs/device.md: %v", err)
	}
	_, section, found := strings.Cut(string(doc), "\n## Logging in\n")
	if !found {
		t.Fatal("docs/device.md has no section `## Logging in`")
	}
	if next := strings.Index(section, "\n## "); next >= 0 {
		section = section[:next]
	}
	if !strings.Contains(section, "auth.root_password") || !strings.Contains(section, hash) {
		t.Errorf("the section on logging in does not hold auth.root_password and the manifest's hash %s", hash)
	}

	if !m.Auth.SSHDConfig.PasswordAuthentication {
		t.Error("auth.sshd_config does not allow password authentication")
	}
	if permit, _ := m.Auth.SSHDConfig.PermitRootLogin.(bool); !permit {
		t.Errorf("auth.sshd_config.PermitRootLogin = %v, want true", m.Auth.SSHDConfig.PermitRootLogin)
	}
	if !slices.Contains(m.Content.RPMs, "openssh-server") {
		t.Errorf("the manifest does not install openssh-server: %q", m.Content.RPMs)
	}
	if !slices.Contains(m.Content.Systemd.EnabledServices, "sshd.service") {
		t.Errorf("sshd.service is not enabled: %q", m.Content.Systemd.EnabledServices)
	}
}

// The host agent reads an image's device type with skopeo before it stages
// the image, and the unit that starts it names no other program for that.
func TestManifestInstallsSkopeoForTheHostAgent(t *testing.T) {
	m, _ := loadManifest(t)
	if !slices.Contains(m.Content.RPMs, "skopeo") {
		t.Errorf("the manifest does not install skopeo: %q", m.Content.RPMs)
	}
	unit := read(t, m.Content, "/usr/lib/systemd/system/host-agent.service")
	if strings.Contains(withoutComments(unit), "--skopeo") {
		t.Errorf("the host agent's unit names a skopeo of its own:\n%s", unit)
	}
}

func TestManifestWritesTheMachineIDToTheConsoleAtEveryBoot(t *testing.T) {
	m, _ := loadManifest(t)
	for _, c := range []content{m.Content, m.QM.Content} {
		for _, f := range c.AddFiles {
			if f.Path == "/etc/machine-id" {
				t.Error("the manifest adds /etc/machine-id: every copy of the image would be the same device")
			}
		}
	}

	var unit, name string
	for _, f := range m.Content.AddFiles {
		if !strings.HasPrefix(f.Path, hostUnitDir) || !strings.HasSuffix(f.Path, ".service") {
			continue
		}
		if text := read(t, m.Content, f.Path); strings.Contains(text, "fleet-device did=") {
			unit, name = text, strings.TrimPrefix(f.Path, hostUnitDir)
		}
	}
	if unit == "" {
		t.Fatal("no service the manifest adds writes `fleet-device did=`")
	}
	if !slices.Contains(m.Content.Systemd.EnabledServices, name) {
		t.Errorf("%s is not enabled: %q", name, m.Content.Systemd.EnabledServices)
	}
	if !slices.Contains(words(values(unit, "Unit", "After")), "systemd-machine-id-commit.service") {
		t.Errorf("%s does not run after systemd-machine-id-commit.service: After=%q", name, values(unit, "Unit", "After"))
	}
	if got := values(unit, "Install", "WantedBy"); len(got) == 0 {
		t.Errorf("%s has no WantedBy, so enabling it starts it at no boot", name)
	}
	start := strings.Join(values(unit, "Service", "ExecStart"), "\n")
	// The kernel's last console is /dev/console, and on a device that is
	// not the serial one: the line goes to every console the kernel has.
	for _, want := range []string{"fleet-device did=", "/etc/machine-id", "/sys/class/tty/console/active"} {
		if !strings.Contains(start, want) {
			t.Errorf("%s's ExecStart does not name %s: %q", name, want, start)
		}
	}
	if got := values(unit, "Unit", "ConditionFirstBoot"); len(got) != 0 {
		t.Errorf("%s runs at the first boot only: ConditionFirstBoot=%q", name, got)
	}
}

func TestManifestCopiesTheSeedOnceAndShowsItReadOnlyInQM(t *testing.T) {
	m, _ := loadManifest(t)
	const seedDir = "/var/lib/fleet/seed"

	var unit, name string
	for _, f := range m.Content.AddFiles {
		if !strings.HasPrefix(f.Path, hostUnitDir) || !strings.HasSuffix(f.Path, ".service") {
			continue
		}
		if text := read(t, m.Content, f.Path); strings.Contains(text, "seed") {
			unit, name = text, strings.TrimPrefix(f.Path, hostUnitDir)
		}
	}
	if unit == "" {
		t.Fatal("no service the manifest adds copies the seed")
	}
	if !slices.Contains(m.Content.Systemd.EnabledServices, name) {
		t.Errorf("%s is not enabled: %q", name, m.Content.Systemd.EnabledServices)
	}
	if !slices.Contains(words(values(unit, "Unit", "Before")), "qm.service") {
		t.Errorf("%s does not run before qm.service, whose mount needs the seed directory: Before=%q", name, values(unit, "Unit", "Before"))
	}

	// The unit runs a script of the image; what it does is in the script.
	start := values(unit, "Service", "ExecStart")
	if len(start) != 1 {
		t.Fatalf("%s has %d ExecStart lines, want one: %q", name, len(start), start)
	}
	script := read(t, m.Content, strings.Fields(start[0])[0])
	// A script the shell cannot read copies no seed at any boot. The device
	// runs it with the shell its first line names, the system's.
	check := exec.Command("/bin/sh", "-n")
	check.Stdin = strings.NewReader(script)
	if out, err := check.CombinedOutput(); err != nil {
		t.Errorf("the seed script is no shell script (%v): %s", err, out)
	}
	for _, want := range []string{
		seedDir, "endpoint", "ca.crt", "token",
		"virtiofs", "/dev/disk/by-label/FLEETSEED",
	} {
		if !strings.Contains(withoutComments(script), want) {
			t.Errorf("the seed script does not name %s", want)
		}
	}
	if !regexp.MustCompile(`mkdir -p\s+"?(\$seed|` + seedDir + `)"?`).MatchString(script) {
		t.Error("the seed script does not make the seed directory, which QM's mount needs whether or not a seed was given")
	}

	mounts, _ := qmDropIn(t, m)
	if !slices.ContainsFunc(mounts, func(mt qmMount) bool {
		return mt.Source == seedDir && mt.Destination == "/etc/fleet/seed" && slices.Contains(mt.Options, "ro")
	}) {
		t.Errorf("the QM drop-in does not show %s read-only at /etc/fleet/seed: %+v", seedDir, mounts)
	}
	agent := read(t, m.QM.Content, qmQuadletDir+"qm-agent.container")
	if !slices.Contains(values(agent, "Container", "Volume"), "/etc/fleet/seed:/etc/fleet/seed:ro") {
		t.Errorf("qm-agent.container does not mount /etc/fleet/seed read-only: %q", values(agent, "Container", "Volume"))
	}
}

// The fragment of the host's metrics, relative to the repository's root.
const hostMetricsFragmentFile = "device/manifests/host-metrics.aib.yml"

// hostMetricsManifest is the manifest a build with the host's metrics gives
// the builder: the repository's, with the fragment added.
func hostMetricsManifest(t *testing.T) manifest {
	t.Helper()
	_, base := loadManifest(t)
	fragment, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), filepath.FromSlash(hostMetricsFragmentFile)))
	if err != nil {
		t.Fatalf("read the fragment of the host's metrics: %v", err)
	}
	built, err := devkit.ManifestWithHostMetrics([]byte(base), fragment)
	if err != nil {
		t.Fatalf("the manifest with the host's metrics: %v", err)
	}
	return parseManifest(t, "the manifest with the host's metrics", built)
}

// hostMetricsFile is where the image says whether its host records metrics.
const hostMetricsFile = "/usr/lib/fleet/host-metrics"

// performanceCoPilot names what of the host's content belongs to Performance
// Co-Pilot or to the host's recording, with what is not of it.
func performanceCoPilot(c content) []string {
	var out []string
	for _, rpm := range c.RPMs {
		if strings.HasPrefix(rpm, "pcp") || rpm == "python3-requests" {
			out = append(out, "the package "+rpm)
		}
	}
	for _, unit := range append(slices.Clone(c.Systemd.EnabledServices), c.Systemd.DisabledServices...) {
		if strings.HasPrefix(unit, "pm") || strings.HasPrefix(unit, "metrics-keeper") {
			out = append(out, "the unit "+unit)
		}
	}
	for _, f := range c.AddFiles {
		if strings.Contains(f.Path, "pcp") || strings.Contains(f.Path, "pmlogger") ||
			strings.Contains(f.Path, "metrics-keeper") || strings.Contains(f.Path, "opentelemetry") {
			out = append(out, "the file "+f.Path)
		}
	}
	return out
}

// hostArchiveDir is the host's archive directory: where its logger writes
// and its keeper looks.
const hostArchiveDir = "/var/log/pcp/pmlogger/fleet"

func TestManifestWithHostMetricsGivesTheHostPerformanceCoPilotAndTheKeeper(t *testing.T) {
	m := hostMetricsManifest(t)
	off, _ := loadManifest(t)

	for _, rpm := range []string{"pcp", "pcp-export-pcp2opentelemetry", "python3-requests"} {
		if !slices.Contains(m.Content.RPMs, rpm) {
			t.Errorf("the host's packages do not hold %s: %q", rpm, m.Content.RPMs)
		}
	}
	for _, unit := range []string{"pmcd.service", "pmlogger.service", "metrics-keeper.service"} {
		if !slices.Contains(m.Content.Systemd.EnabledServices, unit) {
			t.Errorf("%s is not enabled on the host: %q", unit, m.Content.Systemd.EnabledServices)
		}
		if slices.Contains(m.Content.Systemd.DisabledServices, unit) {
			t.Errorf("%s is disabled on the host", unit)
		}
	}

	checkHostLogger(t, m)

	// The label every recorded metric carries.
	var label map[string]any
	if err := json.Unmarshal([]byte(read(t, m.Content, "/etc/pcp/labels/partition.json")), &label); err != nil {
		t.Fatalf("the label file is not JSON: %v", err)
	}
	if !reflect.DeepEqual(label, map[string]any{"partition": "host"}) {
		t.Errorf("the label file holds %v, want the label partition with the value host", label)
	}

	// The conversion to OpenTelemetry, as QM's.
	if got, want := read(t, m.Content, "/usr/bin/fleet-pcp2opentelemetry"), read(t, off.QM.Content, "/usr/bin/fleet-pcp2opentelemetry"); got != want {
		t.Error("the host's fleet-pcp2opentelemetry is not QM's")
	}

	checkHostKeeper(t, m)
	if got, want := sourceOf(t, added(t, m.Content, hostMetricsFile)), "device/build/host-metrics"; got != want {
		t.Errorf("%s comes from %s, want %s, which the build writes", hostMetricsFile, got, want)
	}

	checkOnlyAddedToTheHost(t, m, off)
}

// checkHostLogger fails the test unless, in m, the primary logger writes to
// the host's archive directory with a configuration of the image, every
// metric at 10 s, and leaves the archives to the keeper.
func checkHostLogger(t *testing.T, m manifest) {
	t.Helper()
	control := read(t, m.Content, "/etc/pcp/pmlogger/control.d/local")
	var logger []string
	for _, line := range strings.Split(control, "\n") {
		if fields := strings.Fields(line); len(fields) >= 4 && fields[0] == "LOCALHOSTNAME" {
			logger = fields
		}
	}
	if len(logger) == 0 || logger[1] != "y" || logger[3] != hostArchiveDir {
		t.Fatalf("the control file names no primary logger writing to %s:\n%s", hostArchiveDir, control)
	}
	at := slices.Index(logger, "-c")
	if at < 0 || at+1 >= len(logger) {
		t.Fatalf("the logger is given no configuration (-c): %q", logger)
	}
	config := read(t, m.Content, logger[at+1])
	if !strings.Contains(config, "log mandatory on every 10 sec {") {
		t.Errorf("the logger's configuration does not log every 10 sec:\n%s", config)
	}
	for _, metric := range []string{"kernel.all.cpu", "mem.util", "disk.all", "network.interface", "cgroup.cpu.stat.usage", "cgroup.memory.current"} {
		if !strings.Contains(withoutComments(config), metric) {
			t.Errorf("the logger's configuration does not record %s:\n%s", metric, config)
		}
	}
	for _, never := range []string{"$PCP_COMPRESSAFTER=never", "$PCP_CULLAFTER=never"} {
		if !strings.Contains(control, never) {
			t.Errorf("the control file does not set %s", never)
		}
	}
	if timers := read(t, m.Content, "/etc/sysconfig/pmlogger_timers"); !strings.Contains(timers, `PMLOGGER_DAILY_PARAMS="-E -M"`) {
		t.Errorf("pmlogger_timers does not keep pmlogger_daily from merging the archives:\n%s", timers)
	}
	archiveDirMade := false
	for _, f := range m.Content.AddFiles {
		if strings.HasPrefix(f.Path, "/usr/lib/tmpfiles.d/") {
			for _, line := range strings.Split(read(t, m.Content, f.Path), "\n") {
				if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "d" && fields[1] == hostArchiveDir {
					archiveDirMade = true
				}
			}
		}
	}
	if !archiveDirMade {
		t.Errorf("no tmpfiles.d file of the host makes %s", hostArchiveDir)
	}
}

// checkHostKeeper fails the test unless m gives the host the keeper: its
// program from the build, executable, and its unit.
func checkHostKeeper(t *testing.T, m manifest) {
	t.Helper()
	if got, want := sourceOf(t, added(t, m.Content, "/usr/bin/metrics-keeper")), "device/build/metrics-keeper"; got != want {
		t.Errorf("/usr/bin/metrics-keeper comes from %s, want %s, where the programs' build leaves it", got, want)
	}
	for _, program := range []string{"/usr/bin/metrics-keeper", "/usr/bin/fleet-pcp2opentelemetry"} {
		if !slices.ContainsFunc(m.Content.ChmodFiles, func(c struct {
			Path string `yaml:"path"`
			Mode string `yaml:"mode"`
		}) bool {
			return c.Path == program && c.Mode == "0755"
		}) {
			t.Errorf("the manifest does not make %s executable", program)
		}
	}
	keeper := read(t, m.Content, hostUnitDir+"metrics-keeper.service")
	if start := values(keeper, "Service", "ExecStart"); len(start) != 1 || !strings.HasPrefix(start[0], "/usr/bin/metrics-keeper") {
		t.Errorf("metrics-keeper.service does not start /usr/bin/metrics-keeper: %q", start)
	} else if args := strings.Fields(start[0]); !hasWords(strings.Join(args, " "), "--dir", hostArchiveDir) {
		t.Errorf("metrics-keeper.service does not keep %s: %q", hostArchiveDir, start)
	}
	if got := values(keeper, "Install", "WantedBy"); len(got) == 0 {
		t.Error("metrics-keeper.service has no WantedBy, so enabling it starts it at no boot")
	}
}

// checkOnlyAddedToTheHost fails the test unless everything else of m is the
// manifest's without the option, off: the host's content is added to, and
// QM's is the same.
func checkOnlyAddedToTheHost(t *testing.T, m, off manifest) {
	t.Helper()
	for _, rpm := range off.Content.RPMs {
		if !slices.Contains(m.Content.RPMs, rpm) {
			t.Errorf("with the host's metrics the host has no %s", rpm)
		}
	}
	for _, unit := range off.Content.Systemd.EnabledServices {
		if !slices.Contains(m.Content.Systemd.EnabledServices, unit) {
			t.Errorf("with the host's metrics %s is not enabled", unit)
		}
	}
	for _, f := range off.Content.AddFiles {
		if !slices.Contains(m.Content.AddFiles, f) {
			t.Errorf("with the host's metrics the host has no %s", f.Path)
		}
	}
	if !reflect.DeepEqual(m.QM, off.QM) {
		t.Errorf("QM's content differs with the host's metrics:\n%+v\nwant\n%+v", m.QM, off.QM)
	}
	if m.Name != off.Name || !reflect.DeepEqual(m.Image, off.Image) || !reflect.DeepEqual(m.Auth, off.Auth) {
		t.Error("the image's name, settings or login differ with the host's metrics")
	}
}

func TestManifestWithoutHostMetricsGivesTheHostNothingOfPerformanceCoPilot(t *testing.T) {
	m, _ := loadManifest(t)
	if got, want := m.Content.RPMs, []string{"openssh-server", "chrony", "skopeo"}; !slices.Equal(got, want) {
		t.Errorf("the host's packages are %q, want %q", got, want)
	}
	want := []string{"sshd.service", "chronyd.service", "device-state.service", "host-agent.service", "fleet-device-id.service", "fleet-seed.service"}
	if got := m.Content.Systemd.EnabledServices; !slices.Equal(got, want) {
		t.Errorf("the host's enabled services are %q, want %q", got, want)
	}
	if found := performanceCoPilot(m.Content); len(found) != 0 {
		t.Errorf("without the host's metrics the host holds %q", found)
	}
	if got, want := sourceOf(t, added(t, m.Content, hostMetricsFile)), "device/build/host-metrics"; got != want {
		t.Errorf("%s comes from %s, want %s, which the build writes", hostMetricsFile, got, want)
	}
}
