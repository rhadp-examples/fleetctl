// Command devkit builds the device image and runs devices from it. It is
// what the device targets of the Makefile run, in the repository's root.
//
//	devkit image --device-type <type> [--host-metrics on|off]
//	devkit device-images --device-type <type> --version <version> --namespace <namespace> [--registry <registry>] [--host-metrics on|off]
//	devkit devspace-image --device-type <type> --namespace <namespace> --tag <tag> [--registry <registry>] [--host-metrics on|off]
//	devkit vm up --count <n> --device-type <type> [--state-dir <dir>] [--vm-dir <dir>] [--tls-port <port>] [--start-watch-seconds <n>]
//	devkit vm list [--vm-dir <dir>]
//	devkit vm down [--vm-dir <dir>] [--term-seconds <n>]
//
// It exits 2 for a mistake in how it was called, 1 for a failure and 0
// otherwise, and names a refusal or a failure in one line on stderr,
// `devkit: <type>: <message>`.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/rhadp/fleetctl/internal/devkit"
)

const usage = `usage: devkit <command> [flags]

commands:
  image --device-type <type> [--host-metrics on|off]
                               build the device image images/<type>-<arch>.qcow2, its host recording
                               metrics with Performance Co-Pilot from boot when on (default off)
  device-images --device-type <type> --version <version> --namespace <namespace> [--registry <registry>] [--host-metrics on|off]
                               build and push the images a release names, the OS image's host recording
                               metrics when on (default off), and print them as JSON
  devspace-image --device-type <type> --namespace <namespace> --tag <tag> [--registry <registry>] [--host-metrics on|off]
                               from a DevSpace: build the programs and QM's images with Podman and push them,
                               have the cluster's build service build the OS image and its disk with caib,
                               label the OS image with its device type and print the images as JSON
  vm up --count <n> --device-type <type> [--state-dir <dir>] [--vm-dir <dir>] [--tls-port <port>] [--start-watch-seconds <n>]
                               start n devices in QEMU from the image of the device type, against the local fleet service,
                               watch them n seconds (default 5) for one that ends at once, and print them as vm list does
  vm list [--vm-dir <dir>]     print the devices as a JSON array: index, did, state, ssh_port and log of each
  vm down [--vm-dir <dir>] [--term-seconds <n>]
                               stop every device, with SIGKILL for one that has not ended n seconds (default 10) after
                               SIGTERM, and delete the devices' files; a directory without devices is left as it is,
                               unless it holds nothing
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the command args name and returns the process's exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return devkit.ExitUsage
	}
	switch args[0] {
	case "image":
		return image(args[1:], stdout, stderr)
	case "device-images":
		return deviceImages(args[1:], stdout, stderr)
	case "devspace-image":
		return devSpaceImage(args[1:], stdout, stderr)
	case "vm":
		return vm(args[1:], stdout, stderr)
	case "-h", "-help", "--help", "help":
		fmt.Fprint(stderr, usage)
		return 0
	default:
		return unknown(args[0], stderr)
	}
}

// unknown names a command devkit does not have in devkit's one line, lists
// the commands it has after it, and returns the exit code of the mistake.
func unknown(command string, stderr io.Writer) int {
	code := fail(stderr, &devkit.Error{
		Type:    "unknown-command",
		Message: fmt.Sprintf("%q is no command of devkit", command),
		Code:    devkit.ExitUsage,
	})
	fmt.Fprintf(stderr, "\n%s", usage)
	return code
}

// image builds the device image of a device type and prints its path as the
// last line of stdout. Everything the build's tools print goes to stderr.
func image(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("image", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := devkit.ImageOptions{Stderr: stderr}
	fs.StringVar(&opts.DeviceType, "device-type", "", "the device type the image is built for, a name of the catalog")
	fs.StringVar(&opts.HostMetrics, "host-metrics", devkit.HostMetricsOff, "whether the image's host records metrics: on or off")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}

	path, err := devkit.Image(opts)
	if err != nil {
		return fail(stderr, err)
	}
	// The path is what the caller takes from the build: an image whose path
	// could not be printed is a failure, though the image is there.
	if _, err := fmt.Fprintln(stdout, path); err != nil {
		return fail(stderr, &devkit.Error{
			Type:    "print-failed",
			Message: fmt.Sprintf("the image %s is built, but its path could not be printed: %v", path, err),
			Code:    devkit.ExitFailure,
		})
	}
	return 0
}

// deviceImages builds and pushes the OS image of a device type and the image
// of ticker, and prints what a release names of them as one JSON object,
// the only thing on stdout, once both are pushed.
func deviceImages(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("device-images", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := devkit.DeviceImagesOptions{Stderr: stderr}
	fs.StringVar(&opts.DeviceType, "device-type", "", "the device type the OS image is built for, a name of the catalog")
	fs.StringVar(&opts.Version, "version", "", "the version of the release, the tag of both images")
	fs.StringVar(&opts.Namespace, "namespace", "", "the namespace of the registry the images are pushed to")
	fs.StringVar(&opts.Registry, "registry", devkit.DefaultRegistry, "the registry the images are pushed to")
	fs.StringVar(&opts.HostMetrics, "host-metrics", devkit.HostMetricsOff, "whether the OS image's host records metrics: on or off")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}

	images, err := devkit.DeviceImages(opts)
	if err != nil {
		return fail(stderr, err)
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(images); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// devSpaceImage builds the device image of a device type from a DevSpace,
// with the cluster's build service, and prints the images it pushed as one
// JSON object, the only thing on stdout.
func devSpaceImage(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("devspace-image", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := devkit.DevSpaceImageOptions{Stderr: stderr}
	fs.StringVar(&opts.DeviceType, "device-type", "", "the device type the image is built for, a name of the catalog")
	fs.StringVar(&opts.Namespace, "namespace", "", "the namespace of the registry the images are pushed to")
	fs.StringVar(&opts.Tag, "tag", "", "the tag of the OS image, of its disk and of QM's images")
	fs.StringVar(&opts.Registry, "registry", devkit.DefaultRegistry, "the registry the images are pushed to")
	fs.StringVar(&opts.HostMetrics, "host-metrics", devkit.HostMetricsOff, "whether the image's host records metrics: on or off")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}

	images, err := devkit.DevSpaceImage(opts)
	if err != nil {
		return fail(stderr, err)
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(images); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// vm runs the command of the devices in QEMU that args name.
func vm(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return devkit.ExitUsage
	}
	switch args[0] {
	case "up":
		return vmUp(args[1:], stdout, stderr)
	case "list":
		return vmList(args[1:], stdout, stderr)
	case "down":
		return vmDown(args[1:], stderr)
	default:
		return unknown("vm "+args[0], stderr)
	}
}

// vmUp starts devices in QEMU from the image of a device type, each with
// what it needs to find the local fleet service at its first boot, and
// prints them as vmList does.
func vmUp(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("vm up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := devkit.VMUpOptions{Stderr: stderr}
	// The count is taken as it was written, so that one that is no number
	// is refused as a count and not as a flag.
	fs.StringVar(&opts.Count, "count", "", "the number of devices to start, 1 to 8")
	fs.StringVar(&opts.DeviceType, "device-type", "", "the device type whose image the devices boot, a name of the catalog")
	fs.StringVar(&opts.StateDir, "state-dir", devkit.DefaultStateDir, "the state directory of the local fleet service")
	fs.StringVar(&opts.VMDir, "vm-dir", devkit.DefaultVMDir, "the directory the devices' files are made in")
	fs.IntVar(&opts.TLSPort, "tls-port", devkit.DefaultTLSPort, "the port of the local fleet service's TLS proxy")
	// The wait is taken as it was written too, and refused as a wait.
	startWatch := fs.String("start-watch-seconds", strconv.Itoa(devkit.DefaultStartWatchSeconds),
		"the seconds the started devices are watched for one that ends at once, 1 to 3600")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}
	var err error
	if opts.StartWatchSeconds, err = devkit.WaitSeconds("--start-watch-seconds", *startWatch); err != nil {
		return fail(stderr, err)
	}

	devices, err := devkit.VMUp(opts)
	if err != nil {
		return fail(stderr, err)
	}
	return printDevices(devices, stdout, stderr)
}

// vmList prints the devices of the vm directory as one JSON array, the only
// thing on stdout: `[]` where there is none.
func vmList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("vm list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	vmDir := fs.String("vm-dir", devkit.DefaultVMDir, "the directory the devices' files are in")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}

	devices, err := devkit.VMList(*vmDir)
	if err != nil {
		return fail(stderr, err)
	}
	return printDevices(devices, stdout, stderr)
}

// vmDown stops every device of the vm directory and deletes the directory;
// one that holds no device it leaves, unless it holds nothing. It prints
// nothing.
func vmDown(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("vm down", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := devkit.VMDownOptions{}
	fs.StringVar(&opts.VMDir, "vm-dir", devkit.DefaultVMDir, "the directory the devices' files are in")
	// The wait is taken as it was written, so that one that is no number is
	// refused as a wait and not as a flag.
	term := fs.String("term-seconds", strconv.Itoa(devkit.DefaultTermSeconds),
		"the seconds a device has to end after SIGTERM before it is killed, 1 to 3600")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}
	var err error
	if opts.TermSeconds, err = devkit.WaitSeconds("--term-seconds", *term); err != nil {
		return fail(stderr, err)
	}

	if err := devkit.VMDown(opts); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// printDevices writes devices to stdout as one JSON array, in their order.
func printDevices(devices []devkit.Device, stdout, stderr io.Writer) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(devices); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// parse parses args with fs, which takes flags and no other argument. When
// it returns false, the command ends with the exit code it returns.
func parse(fs *flag.FlagSet, args []string, stderr io.Writer) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return devkit.ExitUsage, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "devkit %s: unexpected argument %q\n", fs.Name(), fs.Arg(0))
		return devkit.ExitUsage, false
	}
	return 0, true
}

// fail writes err as devkit's one line on stderr and returns its exit code.
func fail(stderr io.Writer, err error) int {
	var e *devkit.Error
	if !errors.As(err, &e) {
		e = &devkit.Error{Type: "failed", Message: err.Error(), Code: devkit.ExitFailure}
	}
	fmt.Fprintln(stderr, e.Error())
	return e.Code
}
