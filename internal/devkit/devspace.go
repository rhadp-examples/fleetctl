package devkit

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// What a DevSpace build reads and writes beside what Image does.
const (
	// clusterManifest is the copy of the manifest the build service builds
	// from: QM's images come from the registry instead of Podman's storage.
	// It lies under buildDir, a sibling of the manifest's directory, so its
	// relative source paths name the same files as the manifest's.
	clusterManifest = "device/build/device.cluster.aib.yml"
	// caibEnv names a program to run instead of caib, the CLI of the
	// cluster's build service.
	caibEnv     = "DEVKIT_CAIB"
	defaultCaib = "caib"
	// localStorage is the transport of an image of the manifest that the
	// builder takes from Podman's storage.
	localStorage = "containers-storage"
)

// tagPattern is what a registry takes as a tag.
var tagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// DevSpaceImageOptions are the settings of DevSpaceImage.
type DevSpaceImageOptions struct {
	// DeviceType is the device type the image is built for.
	DeviceType string
	// HostMetrics is whether the image's host records metrics: on or off.
	HostMetrics string
	// Namespace is the namespace of the registry the images are pushed to.
	Namespace string
	// Registry is the registry's host; DefaultRegistry when empty.
	Registry string
	// Tag is the tag of the OS image, of its disk and of QM's images.
	Tag string
	// Stderr takes everything the tools of the build print.
	Stderr io.Writer
}

// DevSpaceImages are the images DevSpaceImage pushed: the OS image by the
// digest the registry reported for it once labelled, and its disk.
type DevSpaceImages struct {
	DeviceType string  `json:"device_type"`
	OSImage    OSImage `json:"os_image"`
	Disk       string  `json:"disk"`
}

// DevSpaceImage builds the device image of opts.DeviceType as Image does,
// but from inside a container, an OpenShift Dev Spaces workspace, with the
// cluster's build service building the OS image and its disk. It builds the
// programs and QM's images with Podman, pushes QM's images to
// <registry>/<namespace>/<name>, under opts.Tag and under the tag the
// manifest names, writes the manifest's copy that takes them from there,
// has caib build it as <registry>/<namespace>/fleet-device-<type>:<tag> and
// its disk as <registry>/<namespace>/fleet-device-<type>-disk:<tag>, and
// labels the OS image with its device type, as Image does. It refuses,
// before anything runs, what DeviceImages refuses, a missing or malformed
// tag, a machine whose architecture has no device image, a missing Podman
// or caib, and a Podman without a login to the registry; unlike Image it
// builds inside a container. It holds the
// build's lock from the programs' build to the last push.
func DevSpaceImage(opts DevSpaceImageOptions) (*DevSpaceImages, error) {
	if err := CheckDeviceType(opts.DeviceType); err != nil {
		return nil, err
	}
	if err := CheckHostMetrics(opts.HostMetrics); err != nil {
		return nil, err
	}
	for _, v := range []struct{ value, variable, flag string }{
		{opts.Namespace, "NAMESPACE", "--namespace"},
		{opts.Tag, "TAG", "--tag"},
	} {
		if strings.TrimSpace(v.value) == "" {
			return nil, &Error{
				Type:    "missing-variable",
				Message: fmt.Sprintf("%s is not given (%s): the images are pushed to <registry>/<namespace>/<name>:<tag>", v.variable, v.flag),
				Code:    ExitUsage,
			}
		}
	}
	if !tagPattern.MatchString(opts.Tag) {
		return nil, &Error{
			Type:    "invalid-tag",
			Message: fmt.Sprintf("TAG %q is no tag a registry takes: 1 to 128 of A-Z, a-z, 0-9, _, . and -, not starting with . or -", opts.Tag),
			Code:    ExitUsage,
		}
	}
	if opts.Registry == "" {
		opts.Registry = DefaultRegistry
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	if _, ok := architectures[runtime.GOARCH]; !ok {
		return nil, failure("unsupported-architecture", "no device image is built on %s, only on arm64 and amd64", runtime.GOARCH)
	}
	podman, err := exec.LookPath("podman")
	if err != nil {
		return nil, failure("missing-tool", "podman is not on PATH: the programs and QM's images are built with Podman")
	}
	if _, stderr, err := output(podman, "info"); err != nil {
		return nil, failure("no-podman", "podman info fails (%s): Podman cannot build here, as in a DevSpace that does not allow container builds",
			podmanMessage(stderr, err.Error()))
	}
	caib := os.Getenv(caibEnv)
	if caib == "" {
		caib = defaultCaib
	}
	if caib, err = exec.LookPath(caib); err != nil {
		return nil, failure("missing-tool", "caib is not on PATH: the OS image is built by the cluster's build service through caib")
	}
	// One file of the login serves every push, the pull and caib: Podman's
	// default can be a file of its runtime directory alone, which a
	// restarted DevSpace loses, and not the one under HOME.
	auth := registryAuthFile()
	// The pushes come after minutes of building: a missing login is refused
	// before. Podman says whether it holds one, not whether it may push.
	login := []string{"login", "--get-login"}
	where := "in none of REGISTRY_AUTH_FILE, $XDG_RUNTIME_DIR/containers/auth.json and ~/.config/containers/auth.json"
	if auth != "" {
		login = append(login, "--authfile", auth)
		where = "in " + auth
	}
	if user, stderr, err := output(podman, append(login, opts.Registry)...); err != nil || user == "" {
		return nil, failure("no-login",
			"Podman holds no login to %s %s (%s): log in with `podman login %s --authfile ~/.config/containers/auth.json`, which a restarted DevSpace keeps; for ghcr.io the password is a classic personal access token with write:packages",
			opts.Registry, where, podmanMessage(stderr, "podman login --get-login printed no user"), opts.Registry)
	}

	unlock, err := lockBuild()
	if err != nil {
		return nil, failure("build-failed", "%v", err)
	}
	defer unlock()

	b := build{deviceType: opts.DeviceType, hostMetrics: opts.HostMetrics, podman: podman, out: opts.Stderr, authFile: auth}
	manifest, err := b.prepare()
	if err != nil {
		return nil, failure("build-failed", "%v", err)
	}
	base := opts.Registry + "/" + opts.Namespace + "/"
	local, err := writeClusterManifest(manifest, base)
	if err != nil {
		return nil, failure("build-failed", "%v", err)
	}
	for _, image := range local {
		for _, tag := range []string{opts.Tag, image.tag} {
			pushed := image.pushedAs + ":" + tag
			if err := b.exec(nil, podman, "tag", image.local, pushed); err != nil {
				return nil, failure("build-failed", "%v", err)
			}
			if _, err := b.push(pushed); err != nil {
				return nil, err
			}
		}
	}

	osRepository := base + "fleet-device-" + opts.DeviceType
	osImage, disk := osRepository+":"+opts.Tag, osRepository+"-disk:"+opts.Tag
	args := []string{"image", "build", clusterManifest,
		"--name", buildName(opts.DeviceType, opts.Tag, time.Now()),
		"--target", "qemu", "--arch", runtime.GOARCH, "--distro", "autosd",
		"--push", osImage, "--disk", "--format", "qcow2", "--push-disk", disk, "--follow"}
	if auth != "" {
		args = append(args, "--registry-auth-file", auth)
	}
	if err := b.exec(nil, caib, args...); err != nil {
		return nil, failure("build-failed", "%v", err)
	}

	// The build service sets no label; the host agent reads the device type
	// of an OS image a release names from its label.
	pull := []string{"pull"}
	if auth != "" {
		pull = append(pull, "--authfile", auth)
	}
	if err := b.exec(nil, podman, append(pull, osImage)...); err != nil {
		return nil, failure("build-failed", "%v", err)
	}
	if err := b.label(osImage, "device.type="+opts.DeviceType); err != nil {
		return nil, failure("build-failed", "%v", err)
	}
	digest, err := b.push(osImage)
	if err != nil {
		return nil, err
	}
	return &DevSpaceImages{
		DeviceType: opts.DeviceType,
		OSImage:    OSImage{Repository: osRepository, Digest: digest},
		Disk:       disk,
	}, nil
}

// localImage is an image of the manifest that the builder takes from
// Podman's storage, and the repository the cluster's build takes it from.
type localImage struct {
	// local is the image in Podman's storage, with its tag.
	local string
	// tag is the tag the manifest names, which the image has in the OS
	// image.
	tag string
	// pushedAs is the repository in the registry, without a tag.
	pushedAs string
}

// writeClusterManifest writes to clusterManifest the manifest at the path
// manifest with every image it takes from Podman's storage, under `content`
// and `qm.content`, taken from base<name> instead, its source's name without
// localhost/, and returns those images. Their name in the OS image, and
// everything else of the manifest, stays as it is.
func writeClusterManifest(manifest, base string) ([]localImage, error) {
	text, err := os.ReadFile(manifest)
	if err != nil {
		return nil, fmt.Errorf("read the manifest: %v", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(text, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %v", manifest, err)
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s is not a mapping", manifest)
	}
	root := doc.Content[0]
	var lists []*yaml.Node
	if content := mappingValue(root, "content"); content != nil {
		lists = append(lists, mappingValue(content, "container_images"))
	}
	if qm := mappingValue(root, "qm"); qm != nil {
		if content := mappingValue(qm, "content"); content != nil {
			lists = append(lists, mappingValue(content, "container_images"))
		}
	}
	var local []localImage
	for _, list := range lists {
		if list == nil || list.Kind != yaml.SequenceNode {
			continue
		}
		for _, item := range list.Content {
			transport := mappingValue(item, "containers-transport")
			if item.Kind != yaml.MappingNode || transport == nil || transport.Value != localStorage {
				continue
			}
			source, tag := mappingValue(item, "source"), mappingValue(item, "tag")
			if source == nil || tag == nil {
				return nil, fmt.Errorf("%s: an image of Podman's storage names no source or no tag", manifest)
			}
			name, ok := strings.CutPrefix(source.Value, "localhost/")
			if !ok || name == "" {
				return nil, fmt.Errorf("%s: the image %s of Podman's storage is not under localhost/", manifest, source.Value)
			}
			local = append(local, localImage{local: source.Value + ":" + tag.Value, tag: tag.Value, pushedAs: base + name})
			source.Value = base + name
			removeKey(item, "containers-transport")
		}
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, fmt.Errorf("write %s: %v", clusterManifest, err)
	}
	if err := os.WriteFile(clusterManifest, out, 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %v", clusterManifest, err)
	}
	return local, nil
}

// removeKey deletes key and its value from the mapping m.
func removeKey(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}

// buildName is the name of a build of the build service: a Kubernetes name
// of at most 63 characters, unique by the time it starts at.
func buildName(deviceType, tag string, at time.Time) string {
	name := strings.ToLower("fleet-" + deviceType + "-" + tag)
	name = regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(name, "-")
	stamp := at.UTC().Format("20060102150405")
	if limit := 63 - len(stamp) - 1; len(name) > limit {
		name = name[:limit]
	}
	return strings.TrimRight(name, "-") + "-" + stamp
}

// registryAuthFile is the file the login Podman holds is in, which caib is
// given to push and pull with: REGISTRY_AUTH_FILE when set, else the first
// of the files Podman reads that exists, and nothing when none does.
func registryAuthFile() string {
	if f := os.Getenv("REGISTRY_AUTH_FILE"); f != "" {
		return f
	}
	var candidates []string
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "containers", "auth.json"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".config", "containers", "auth.json"))
	}
	for _, f := range candidates {
		if _, err := os.Stat(f); err == nil {
			return f
		}
	}
	return ""
}
