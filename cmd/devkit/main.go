// Command devkit builds the device image and runs devices from it. It is
// what the device targets of the Makefile run, in the repository's root.
//
//	devkit image --device-type <type>
//	devkit device-images --device-type <type> --version <version> --namespace <namespace> [--registry <registry>]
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

	"github.com/txsvc/fleetctl/internal/devkit"
)

const usage = `usage: devkit <command> [flags]

commands:
  image --device-type <type>   build the device image images/<type>-<arch>.qcow2
  device-images --device-type <type> --version <version> --namespace <namespace> [--registry <registry>]
                               build and push the images a release names, and print them as JSON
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
	case "-h", "-help", "--help", "help":
		fmt.Fprint(stderr, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "devkit: unknown command %q\n\n%s", args[0], usage)
		return devkit.ExitUsage
	}
}

// image builds the device image of a device type and prints its path as the
// last line of stdout. Everything the build's tools print goes to stderr.
func image(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("image", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := devkit.ImageOptions{Stderr: stderr}
	fs.StringVar(&opts.DeviceType, "device-type", "", "the device type the image is built for, a name of the catalog")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}

	path, err := devkit.Image(opts)
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintln(stdout, path)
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
