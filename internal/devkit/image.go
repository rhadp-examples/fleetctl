package devkit

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"
)

// What a build reads and writes, relative to the directory devkit runs in,
// the repository's root.
const (
	// manifestPath is the manifest the builder builds the image from.
	manifestPath = "device/manifests/device.aib.yml"
	// hostMetricsFragment is the host's Performance Co-Pilot content, in the
	// shape of a manifest's content. A build with the host's metrics adds it
	// to the host's content of manifestPath and writes the manifest that
	// results to hostMetricsManifest, which the builder then builds from:
	// the builder gives a manifest no variable of the build to decide by.
	hostMetricsFragment = "device/manifests/host-metrics.aib.yml"
	hostMetricsManifest = "device/build/device.aib.yml"
	// containerfile builds the device programs and the images of QM;
	// ignoreFile keeps everything else of the repository out of that build.
	containerfile = "device/Containerfile"
	ignoreFile    = "device/Containerfile.containerignore"
	// defaultBuilder is the image builder, unless builderEnv names another.
	defaultBuilder = "device/bin/auto-image-builder.sh"
	builderEnv     = "DEVKIT_BUILDER"
	// buildDir is where the manifest finds what it takes from the build:
	// the host's programs, the device type and whether the host records
	// metrics.
	buildDir = "device/build"
	// buildLock is the file under buildDir that a build holds locked from
	// its first step to its last: buildDir is one for every device type.
	buildLock = "lock"
	// imagesDir is where the device images are written.
	imagesDir = "images"
)

// storageEnv is the variable the builder takes Podman's storage from. Given
// it, the builder does not ask Podman itself, which it does with jq.
const storageEnv = "AIB_LOCAL_CONTAINER_STORAGE"

// programImages are the stages of the Containerfile and the images they are
// built as. The manifest names the last two as QM's container images.
var programImages = []struct{ stage, image string }{
	{"host-programs", hostProgramsImage},
	{"ticker", tickerImage},
	{"qm-agent", "localhost/fleet-qm-agent:latest"},
}

// hostProgramsImage holds the programs of the host under /usr/bin and is
// never run: the build copies hostPrograms out of it.
const hostProgramsImage = "localhost/fleet-host-programs:latest"

var hostPrograms = []string{"device-state", "host-agent", "metrics-keeper"}

// tickerImage is the image of the demo workload ticker in Podman's storage.
const tickerImage = "localhost/fleet-ticker:latest"

// architectures are the names a device image carries for the architectures
// a build can run on, by Go's names for them.
var architectures = map[string]string{"arm64": "aarch64", "amd64": "x86_64"}

// ImageOptions are the settings of Image.
type ImageOptions struct {
	// DeviceType is the device type the image is built for.
	DeviceType string
	// HostMetrics is whether the image's host records metrics: on or off.
	HostMetrics string
	// Stderr takes everything the tools of the build print.
	Stderr io.Writer
}

// ContainerImage is the name the bootc container image of deviceType has in
// Podman's storage.
func ContainerImage(deviceType string) string {
	return "localhost/fleet-device-" + deviceType + ":latest"
}

// ImagePath is where the device image of deviceType for arch is written.
func ImagePath(deviceType, arch string) string {
	return imagesDir + "/" + deviceType + "-" + arch + ".qcow2"
}

// Image builds the device image of opts.DeviceType in the working directory
// and returns its path, images/<type>-<arch>.qcow2, with the host's
// Performance Co-Pilot when opts.HostMetrics is on. It refuses, before
// anything runs, a device type that is not a name, a HostMetrics that is not
// on or off, and a place the build cannot run in; a build that fails leaves no image of that device type
// behind, an earlier build's included. It waits for a build that runs in the
// same directory: see lockBuild.
func Image(opts ImageOptions) (string, error) {
	if err := CheckDeviceType(opts.DeviceType); err != nil {
		return "", err
	}
	if err := CheckHostMetrics(opts.HostMetrics); err != nil {
		return "", err
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	podman, err := buildablePodman()
	if err != nil {
		return "", err
	}
	arch, ok := architectures[runtime.GOARCH]
	if !ok {
		return "", failure("unsupported-architecture", "no device image is built on %s, only on arm64 and amd64", runtime.GOARCH)
	}

	unlock, err := lockBuild()
	if err != nil {
		return "", failure("build-failed", "%v", err)
	}
	defer unlock()

	b := build{deviceType: opts.DeviceType, hostMetrics: opts.HostMetrics, podman: podman, out: opts.Stderr}
	image := ImagePath(opts.DeviceType, arch)
	err = b.run(ContainerImage(opts.DeviceType), image, "device.type="+opts.DeviceType)
	if err != nil {
		if rmErr := removeImages(opts.DeviceType); rmErr != nil {
			err = fmt.Errorf("%w; and the images of %s were not deleted: %v", err, opts.DeviceType, rmErr)
		}
		return "", failure("build-failed", "%v", err)
	}
	return image, nil
}

// lockBuild takes the lock of buildDir, waiting for the build that holds it,
// and returns what gives it up. One build at a time uses buildDir: it holds
// the device type and the host's programs of the build that wrote them last,
// and the builder reads them long after, so that of two builds at once one
// would make its image with the other's.
func lockBuild() (unlock func(), err error) {
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %v", buildDir, err)
	}
	path := filepath.Join(buildDir, buildLock)
	lock, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open the build's lock: %v", err)
	}
	if err := flock(lock, syscall.LOCK_EX); err != nil {
		_ = lock.Close() // Nothing was written to it.
		return nil, fmt.Errorf("lock %s: %v", path, err)
	}
	// Closing the file gives the lock up; nothing was written to it.
	return func() { _ = lock.Close() }, nil
}

// buildablePodman returns the path of Podman, and refuses a place the image
// builder cannot run in: one without Podman, the inside of a container, and
// a Podman machine that is not running or not rootful.
func buildablePodman() (string, error) {
	podman, err := exec.LookPath("podman")
	if err != nil {
		return "", failure("missing-tool", "podman is not on PATH: the device image is built with Podman")
	}
	if marker := containerMarker(); marker != "" {
		return "", failure("inside-container",
			"%s: the image builder starts a privileged container, which it cannot do from inside one", marker)
	}
	if err := checkRootfulPodman(podman); err != nil {
		return "", err
	}
	return podman, nil
}

// containerMarker says what shows that the process runs inside a container,
// and nothing when nothing does.
func containerMarker() string {
	if v := os.Getenv("container"); v != "" {
		return "the environment has container=" + v
	}
	for _, path := range []string{"/run/.containerenv", "/.dockerenv"} {
		if _, err := os.Stat(path); err == nil {
			return path + " exists"
		}
	}
	return ""
}

// checkRootfulPodman refuses a Podman that works through a machine which is
// not running or not rootful. Whether there is a machine is asked of Podman,
// not concluded from the operating system: where Podman runs containers on
// the machine itself, there is none to ask for.
func checkRootfulPodman(podman string) error {
	remote, _, err := output(podman, "info", "--format", "{{.Host.ServiceIsRemote}}")
	if err == nil && remote != "true" {
		return nil
	}
	const start = "start one with `podman machine init --rootful` and `podman machine start`"
	state, stderr, err := output(podman, "machine", "inspect", "--format", "{{.State}} {{.Rootful}}")
	if err != nil {
		return failure("no-rootful-podman", "no Podman machine answers (%s): %s", firstLine(stderr, err.Error()), start)
	}
	switch fields := strings.Fields(state); {
	case len(fields) != 2:
		return failure("no-rootful-podman", "podman machine inspect names no machine: %s", start)
	case fields[0] != "running":
		return failure("no-rootful-podman", "the Podman machine is %s, not running: start it with `podman machine start`", fields[0])
	case fields[1] != "true":
		return failure("no-rootful-podman",
			"the Podman machine is not rootful: stop it, run `podman machine set --rootful` and start it again")
	}
	return nil
}

// output runs name with args and returns what it printed on stdout and on
// stderr, without the space around it.
func output(name string, args ...string) (stdout, stderr string, err error) {
	cmd := exec.Command(name, args...)
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err = cmd.Run()
	return strings.TrimSpace(out.String()), strings.TrimSpace(errOut.String()), err
}

// podmanMessage is the last line of what Podman printed on stderr that is
// not one of its warnings, as about keys of storage.conf it does not know,
// or otherwise when there is none.
func podmanMessage(stderr, otherwise string) string {
	lines := strings.Split(stderr, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" && !strings.Contains(line, "level=warning") && !strings.HasPrefix(line, "WARN[") {
			return line
		}
	}
	return otherwise
}

// firstLine is the first line of s, or otherwise when s is empty.
func firstLine(s, otherwise string) string {
	line, _, _ := strings.Cut(s, "\n")
	if line = strings.TrimSpace(line); line != "" {
		return line
	}
	return otherwise
}

// build is one build of the image of a device type.
type build struct {
	deviceType string
	// hostMetrics is whether the host records metrics: on or off.
	hostMetrics string
	// podman is the path of Podman.
	podman string
	// out takes what the tools print.
	out io.Writer
	// authFile is the file of the registry's login Podman pushes and pulls
	// with; Podman's own choice when empty.
	authFile string
}

// run builds the programs, then the manifest as the bootc container image
// container and, unless disk is empty, as the disk image disk, and puts
// labels, each `key=value`, on the container image. Every tool prints to
// b.out.
func (b *build) run(container, disk string, labels ...string) error {
	manifest, err := b.prepare()
	if err != nil {
		return err
	}
	if err := b.buildImage(manifest, container, disk); err != nil {
		return err
	}
	return b.label(container, labels...)
}

// prepare builds the programs, writes what the manifest takes from the build
// under buildDir, and returns the path of the manifest to build.
func (b *build) prepare() (string, error) {
	if err := b.buildPrograms(); err != nil {
		return "", err
	}
	// The manifest cannot read a variable, so the device type and whether
	// the host records metrics reach the image as files the manifest adds.
	if err := os.WriteFile(filepath.Join(buildDir, "device-type"), []byte(b.deviceType+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("write the device type: %v", err)
	}
	if err := os.WriteFile(filepath.Join(buildDir, "host-metrics"), []byte(b.hostMetrics+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("write whether the host records metrics: %v", err)
	}
	return b.manifest()
}

// manifest returns the manifest the builder is given: the repository's, or,
// with the host's metrics, the one it writes from the repository's and the
// fragment of the host's metrics. A build without them deletes the one an
// earlier build wrote, which nothing reads then.
func (b *build) manifest() (string, error) {
	if b.hostMetrics != HostMetricsOn {
		if err := os.Remove(hostMetricsManifest); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("delete %s: %v", hostMetricsManifest, err)
		}
		return manifestPath, nil
	}
	base, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", fmt.Errorf("read the manifest: %v", err)
	}
	fragment, err := os.ReadFile(hostMetricsFragment)
	if err != nil {
		return "", fmt.Errorf("read the host's metrics: %v", err)
	}
	text, err := ManifestWithHostMetrics(base, fragment)
	if err != nil {
		return "", err
	}
	// buildDir and the directory of manifestPath are siblings, so the paths
	// of the sources, relative to the manifest, name the same files.
	if err := os.WriteFile(hostMetricsManifest, text, 0o644); err != nil {
		return "", fmt.Errorf("write %s: %v", hostMetricsManifest, err)
	}
	return hostMetricsManifest, nil
}

// ManifestWithHostMetrics is manifest with fragment, which is in the shape of
// a manifest's content, added to the host's content: each list of the
// fragment is appended to the list of the same key, and each key the host's
// content does not have is added. A key both set to something other than a
// list or a mapping is an error, as is a fragment that is not a mapping.
// The comments of both are kept.
func ManifestWithHostMetrics(manifest, fragment []byte) ([]byte, error) {
	var doc, add yaml.Node
	if err := yaml.Unmarshal(manifest, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %v", manifestPath, err)
	}
	if err := yaml.Unmarshal(fragment, &add); err != nil {
		return nil, fmt.Errorf("parse %s: %v", hostMetricsFragment, err)
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s is not a mapping", manifestPath)
	}
	if len(add.Content) != 1 || add.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s is not a mapping", hostMetricsFragment)
	}
	root := doc.Content[0]
	content := mappingValue(root, "content")
	if content == nil {
		content = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "content"}, content)
	}
	if err := mergeNode(content, add.Content[0], "content"); err != nil {
		return nil, fmt.Errorf("add %s to %s: %v", hostMetricsFragment, manifestPath, err)
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "# Written by devkit for a build with the host's metrics: %s with the\n# host's content of %s added. Change those, not this.\n\n",
		manifestPath, hostMetricsFragment)
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("write the manifest: %v", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("write the manifest: %v", err)
	}
	return out.Bytes(), nil
}

// mappingValue is the value of key in the mapping node m, nil when m has no
// such key.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// mergeNode adds from to into, the node at the path at: a list's items are
// appended, a mapping's keys merged one by one.
func mergeNode(into, from *yaml.Node, at string) error {
	switch {
	case into.Kind == yaml.SequenceNode && from.Kind == yaml.SequenceNode:
		into.Content = append(into.Content, from.Content...)
	case into.Kind == yaml.MappingNode && from.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(from.Content); i += 2 {
			key, value := from.Content[i], from.Content[i+1]
			existing := mappingValue(into, key.Value)
			if existing == nil {
				into.Content = append(into.Content, key, value)
				continue
			}
			if err := mergeNode(existing, value, at+"."+key.Value); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%s is set in both, and not both to a list or both to a mapping", at)
	}
	return nil
}

// exec runs name with args in env (the process's own when nil), with its
// stdout and stderr going to b.out.
func (b *build) exec(env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = env
	cmd.Stdout = b.out
	cmd.Stderr = b.out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %v", filepath.Base(name), strings.Join(args, " "), err)
	}
	return nil
}

// lostPipeline is what the builder's osbuild prints when a build needs a
// pipeline its cache no longer holds. It happens at the first build after a
// file of the image changed, and the build that follows it passes.
const lostPipeline = "Unknown pipeline"

// execOnceMore runs the tool as exec does, and once more when it failed and
// the end of what it printed holds sign. Any other failure, and a second one,
// is the tool's failure.
func (b *build) execOnceMore(sign string, env []string, name string, args ...string) error {
	out := b.out
	seen := &tail{keep: 8192}
	b.out = io.MultiWriter(out, seen)
	defer func() { b.out = out }()

	err := b.exec(env, name, args...)
	if err == nil || !strings.Contains(seen.String(), sign) {
		return err
	}
	fmt.Fprintf(out, "devkit: %s failed with %q, which a second run gets past: running it once more\n", filepath.Base(name), sign)
	return b.exec(env, name, args...)
}

// tail keeps the last keep bytes written to it.
type tail struct {
	keep int
	buf  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.keep {
		t.buf = t.buf[len(t.buf)-t.keep:]
	}
	return len(p), nil
}

func (t *tail) String() string { return string(t.buf) }

// buildPrograms builds the device programs for Linux on the build's
// architecture, leaves ticker and the QM agent as images in Podman's storage
// and the host's programs under buildDir.
func (b *build) buildPrograms() error {
	for _, p := range programImages {
		err := b.exec(nil, b.podman, "build", "--file", containerfile, "--ignorefile", ignoreFile,
			"--target", p.stage, "--tag", p.image, ".")
		if err != nil {
			return err
		}
	}

	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %v", buildDir, err)
	}
	// The image holds no command; the one named here is never started.
	id, stderr, err := output(b.podman, "create", hostProgramsImage, "/usr/bin/"+hostPrograms[0])
	if err != nil || id == "" {
		return fmt.Errorf("podman create %s: %s", hostProgramsImage, firstLine(stderr, fmt.Sprint(err)))
	}
	defer func() {
		// The container was never started and holds nothing of the build:
		// one that stays costs storage, so it is named and the build goes on.
		if _, stderr, err := output(b.podman, "rm", "--force", id); err != nil {
			fmt.Fprintf(b.out, "devkit: the container %s, made of %s, was not removed (%s): remove it with `podman rm %s`\n",
				id, hostProgramsImage, firstLine(stderr, err.Error()), id)
		}
	}()
	for _, program := range hostPrograms {
		dest := filepath.Join(buildDir, program)
		if err := b.exec(nil, b.podman, "cp", id+":/usr/bin/"+program, dest); err != nil {
			return err
		}
		if err := os.Chmod(dest, 0o755); err != nil {
			return fmt.Errorf("%s was not copied out of %s: %v", program, hostProgramsImage, err)
		}
	}
	return nil
}

// buildImage calls the builder for the manifest at the path manifest, which
// it builds as the bootc container image container in Podman's storage and,
// unless disk is empty, as the disk image disk from that. Before a disk image it calls the
// builder once more, for the container its disk step runs in, which is built
// only when it is missing.
func (b *build) buildImage(manifest, container, disk string) error {
	builder := os.Getenv(builderEnv)
	if builder == "" {
		builder = defaultBuilder
	}
	env := os.Environ()
	if os.Getenv(storageEnv) == "" {
		root, stderr, err := output(b.podman, "info", "--format", "{{.Store.GraphRoot}}")
		if err != nil || root == "" {
			return fmt.Errorf("podman info names no container storage: %s", firstLine(stderr, fmt.Sprint(err)))
		}
		env = append(env, storageEnv+"="+root)
	}
	if disk == "" {
		return b.execOnceMore(lostPipeline, env, builder, "build", "--target", "qemu", manifest, container)
	}
	if err := os.MkdirAll(filepath.Dir(disk), 0o755); err != nil {
		return fmt.Errorf("create %s: %v", filepath.Dir(disk), err)
	}
	if err := b.exec(env, builder, "build-builder", "--if-needed"); err != nil {
		return err
	}
	args := []string{"build", "--target", "qemu", manifest, container, disk}
	if err := b.execOnceMore(lostPipeline, env, builder, args...); err != nil {
		return err
	}
	if _, err := os.Stat(disk); err != nil {
		return fmt.Errorf("the builder wrote no %s", disk)
	}
	return nil
}

// label puts labels, each `key=value`, on the container image image. No key
// of the manifest sets a label, so the image is built once more from itself,
// which changes nothing else in it.
func (b *build) label(image string, labels ...string) error {
	dir, err := os.MkdirTemp("", "devkit-label-")
	if err != nil {
		return fmt.Errorf("create a build context: %v", err)
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM "+image+"\n"), 0o644); err != nil {
		return fmt.Errorf("write a Containerfile: %v", err)
	}
	args := []string{"build", "--pull=never"}
	for _, l := range labels {
		args = append(args, "--label", l)
	}
	return b.exec(nil, b.podman, append(args, "--tag", image, dir)...)
}

// removeImages deletes every image of deviceType under imagesDir, whatever
// its architecture, and no image of a device type whose name starts with
// this one's.
func removeImages(deviceType string) error {
	entries, err := os.ReadDir(imagesDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), deviceType+"-")
		if !ok {
			continue
		}
		for _, arch := range architectures {
			if strings.HasPrefix(rest, arch+".") {
				if err := os.Remove(filepath.Join(imagesDir, e.Name())); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
