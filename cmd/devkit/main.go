// Command devkit builds the device image and runs devices from it. It is
// what the device targets of the Makefile run, in the repository's root.
//
//	devkit image --device-type <type>
//
// It exits 2 for a mistake in how it was called, 1 for a failure and 0
// otherwise, and names a refusal or a failure in one line on stderr,
// `devkit: <type>: <message>`.
package main

import (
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
