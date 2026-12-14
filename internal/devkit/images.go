package devkit

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// DefaultRegistry is the registry the images of a release are pushed to
// unless another is named.
const DefaultRegistry = "ghcr.io"

// DeviceImagesOptions are the settings of DeviceImages.
type DeviceImagesOptions struct {
	// DeviceType is the device type the OS image is built for.
	DeviceType string
	// HostMetrics is whether the OS image's host records metrics: on or off.
	HostMetrics string
	// Version is the version of the release, the tag of both images.
	Version string
	// Namespace is the namespace of the registry the images are pushed to.
	Namespace string
	// Registry is the registry's host; DefaultRegistry when empty.
	Registry string
	// Stderr takes everything the tools of the build and the pushes print.
	Stderr io.Writer
}

// ReleaseImages are the images of a release as the registry holds them
// after DeviceImages pushed them: what a release names.
type ReleaseImages struct {
	DeviceType string     `json:"device_type"`
	Version    string     `json:"version"`
	OSImage    OSImage    `json:"os_image"`
	Apps       []AppImage `json:"apps"`
}

// OSImage is the bootc container image of a device type: its repository
// without a tag, and the digest the registry reported for the push.
type OSImage struct {
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
}

// AppImage is the image of an app of QM, named by its digest.
type AppImage struct {
	Name  string `json:"name"`
	Image string `json:"image"`
}

// digestPattern is what a registry reports for a push.
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// DeviceImages builds the images a release of opts.DeviceType names, the
// bootc container image <registry>/<namespace>/<type>-os:<version> and
// <registry>/<namespace>/ticker:<version>, pushes both with the login Podman
// already holds and returns them with the digests the registry reported. The
// OS image's host has Performance Co-Pilot when opts.HostMetrics is on, as
// Image builds it. It refuses, before anything runs, a device type that is
// not a name, a HostMetrics that is not on or off, a missing version or
// namespace, and a place the build cannot run in. It builds both
// images before it pushes either, and returns no image when a push fails. It
// waits for a build that runs in the same directory, as Image does, and holds
// the build's lock until both images are pushed.
func DeviceImages(opts DeviceImagesOptions) (*ReleaseImages, error) {
	if err := CheckDeviceType(opts.DeviceType); err != nil {
		return nil, err
	}
	if err := CheckHostMetrics(opts.HostMetrics); err != nil {
		return nil, err
	}
	// The messages name the Makefile's variables, which is how the command
	// is called, beside the flags.
	for _, v := range []struct{ value, variable, flag string }{
		{opts.Version, "VERSION", "--version"},
		{opts.Namespace, "NAMESPACE", "--namespace"},
	} {
		if strings.TrimSpace(v.value) == "" {
			return nil, &Error{
				Type:    "missing-variable",
				Message: fmt.Sprintf("%s is not given (%s): the images are pushed to <registry>/<namespace>/<name>:<version>", v.variable, v.flag),
				Code:    ExitUsage,
			}
		}
	}
	if opts.Registry == "" {
		opts.Registry = DefaultRegistry
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	podman, err := buildablePodman()
	if err != nil {
		return nil, err
	}

	unlock, err := lockBuild()
	if err != nil {
		return nil, failure("build-failed", "%v", err)
	}
	defer unlock()

	base := opts.Registry + "/" + opts.Namespace + "/"
	osRepository, tickerRepository := base+opts.DeviceType+"-os", base+"ticker"
	osImage, ticker := osRepository+":"+opts.Version, tickerRepository+":"+opts.Version

	b := build{deviceType: opts.DeviceType, hostMetrics: opts.HostMetrics, podman: podman, out: opts.Stderr}
	err = b.run(osImage, "", "device.type="+opts.DeviceType, "version="+opts.Version)
	if err == nil {
		// The programs' build left ticker's image in Podman's storage; the
		// release pushes that image under its own name.
		err = b.exec(nil, podman, "tag", tickerImage, ticker)
	}
	if err != nil {
		return nil, failure("build-failed", "%v", err)
	}

	osDigest, err := b.push(osImage)
	if err != nil {
		return nil, err
	}
	tickerDigest, err := b.push(ticker)
	if err != nil {
		return nil, err
	}
	return &ReleaseImages{
		DeviceType: opts.DeviceType,
		Version:    opts.Version,
		OSImage:    OSImage{Repository: osRepository, Digest: osDigest},
		Apps:       []AppImage{{Name: "ticker", Image: tickerRepository + "@" + tickerDigest}},
	}, nil
}

// push pushes image with the login Podman holds and returns the digest the
// registry reported for it, which Podman writes to a file. What Podman
// prints goes to b.out.
func (b *build) push(image string) (string, error) {
	file, err := os.CreateTemp("", "devkit-digest-")
	if err != nil {
		return "", failure("push-failed", "create the digest file of %s: %v", image, err)
	}
	// Podman writes the file by its name; a file left behind holds a digest
	// and nothing else, so its removal is not worth a failure.
	defer os.Remove(file.Name())
	if err := file.Close(); err != nil {
		return "", failure("push-failed", "create the digest file of %s: %v", image, err)
	}

	args := []string{"push", "--digestfile", file.Name()}
	if b.authFile != "" {
		args = append(args, "--authfile", b.authFile)
	}
	if err := b.exec(nil, b.podman, append(args, image)...); err != nil {
		return "", failure("push-refused",
			"%s was not pushed (see Podman's output above); devkit pushes with the login Podman holds, as `podman login` left it", image)
	}
	content, err := os.ReadFile(file.Name())
	if err != nil {
		return "", failure("push-failed", "read the digest of %s: %v", image, err)
	}
	digest := strings.TrimSpace(string(content))
	if !digestPattern.MatchString(digest) {
		return "", failure("push-failed", "podman push reported no digest for %s, but %q", image, digest)
	}
	return digest, nil
}
