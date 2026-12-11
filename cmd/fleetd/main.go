// Command fleetd is the fleet service.
//
//	fleetd serve [--addr host:port] [--db path] [--admin-email email]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/txsvc/fleetctl/internal/fleetd"
)

const usage = `usage: fleetd <command> [flags]

commands:
  serve   serve the fleet service's REST API over plain HTTP
`

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// run executes the command args name and returns the process's exit code.
func run(args []string, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return serve(args[1:], stderr)
	case "-h", "-help", "--help", "help":
		fmt.Fprint(stderr, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "fleetd: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// serve runs the fleet service until it is stopped. On the first start, which
// makes the admin token, it names the token's file and exits 0 without
// serving.
func serve(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts fleetd.Options
	fs.StringVar(&opts.Addr, "addr", "", "address to listen on, host:port (default $FLEETD_ADDR, else "+fleetd.DefaultAddr+")")
	fs.StringVar(&opts.DBPath, "db", "", "database file (default $FLEETD_DB, else apikit's database.path)")
	fs.StringVar(&opts.AdminEmail, "admin-email", "", "the admin's email, for the first start (default $ADMIN_EMAIL)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "fleetd serve: unexpected argument %q\n", fs.Arg(0))
		return 2
	}

	srv, err := fleetd.New(opts)
	var done *fleetd.BootstrapCompleteError
	if errors.As(err, &done) {
		fmt.Fprintf(stderr, "fleetd: first start complete; admin token written to %s\n", done.TokenFile)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "fleetd serve: %v\n", err)
		return 1
	}

	err = srv.Start()
	if shutdownErr := srv.Shutdown(context.Background()); err == nil {
		err = shutdownErr
	}
	if err != nil {
		fmt.Fprintf(stderr, "fleetd serve: %v\n", err)
		return 1
	}
	return 0
}
