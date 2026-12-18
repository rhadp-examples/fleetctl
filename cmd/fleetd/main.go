// Command fleetd is the fleet service.
//
//	fleetd serve [--addr host:port] [--db path] [--admin-email email]
//	fleetd bootstrap [--db path] [--admin-email email]
//	fleetd proxy --listen [host]:port --upstream host:port --cert file --key file
//	fleetd broker
//	fleetd local up [--state-dir dir] [--port port] [--tls-port port] [--broker-port port] [--device-address host]
//	fleetd local down [--state-dir dir]
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rhadp/fleetctl/internal/bootstrap"
	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/enrollment"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/kube"
	"github.com/rhadp/fleetctl/internal/local"
)

const usage = `usage: fleetd <command> [flags]

commands:
  serve        serve the fleet service's REST API over plain HTTP
  bootstrap    do the first start in a cluster and store the admin token in a Secret
  proxy        end TLS in front of the fleet service
  broker       run the MQTT broker between the devices and the fleet service
  local up     start the fleet service on this machine behind the TLS proxy, and the broker
  local down   stop the fleet service, the TLS proxy and the broker local up started
`

// defaultStateDir is where `fleetd local` keeps its state unless --state-dir
// names another directory.
const defaultStateDir = ".fleetd"

// proxyShutdownTimeout bounds how long the proxy waits for requests in flight
// when it is stopped.
const proxyShutdownTimeout = 10 * time.Second

// The settings of `fleetd broker`.
const (
	brokerAddrEnv     = "FLEETD_BROKER_ADDR"
	brokerCertFileEnv = "FLEETD_BROKER_CERT_FILE"
	brokerKeyFileEnv  = "FLEETD_BROKER_KEY_FILE"
)

// bootstrapKube is where `fleetd bootstrap` finds the Kubernetes API and its
// service account: the pod's when zero, which it is outside tests.
var bootstrapKube kube.Config

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the command args name and returns the process's exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return serve(args[1:], stderr)
	case "bootstrap":
		return bootstrapCmd(args[1:], stderr)
	case "proxy":
		return proxy(args[1:], stderr)
	case "broker":
		return brokerCmd(args[1:], stderr)
	case "local":
		return localCmd(args[1:], stdout, stderr)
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
//
// With FLEETD_BROKER_URL, tls://host:port, the fleet service connects to that
// MQTT broker with the client certificate of FLEETD_BROKER_CLIENT_CERT_FILE
// and FLEETD_BROKER_CLIENT_KEY_FILE, and keeps it told of the devices it
// holds; it serves whether the broker can be reached or not. A URL that is
// none, or a certificate or key that is not set or cannot be read, is exit 1
// with one line naming the setting, before anything listens.
// FLEETD_BROKER_PUBLIC_URL is the broker's address as approved devices are
// told it.
//
// The first certificate of the file FLEETD_CA_CERT_FILE names is the CA
// device certificates are issued under. The fleet service reads it once a
// minute, and when it was replaced runs an overlap in which the old and the
// new CA both count: for 30 days, or for FLEETD_CA_OVERLAP, a duration such
// as 720h. A FLEETD_CA_OVERLAP that is none is exit 1 with one line naming
// it. When the overlap ends the old CA counts no more, and a fleet service
// whose FLEETD_SIGNER is cert-manager asks cert-manager to issue the
// Certificates of FLEETD_SERVER_CERTIFICATES anew, names separated by commas,
// by default fleetd-broker and fleetd-broker-client, and the Certificate of the
// Route FLEETD_ROUTE, by default fleetd: <route>-cert, which cert-manager's
// openshift-routes controller keeps. Once all are issued it empties the
// Route's certificate and key for that controller to fill them anew. While
// the overlap runs it
// asks for one alone, and only when the broker refuses it: the Certificate of
// FLEETD_BROKER_CLIENT_CERTIFICATE, by default fleetd-broker-client.
func serve(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts fleetd.Options
	fs.StringVar(&opts.Addr, "addr", "", "address to listen on, host:port (default $FLEETD_ADDR, else "+fleetd.DefaultAddr+")")
	fs.StringVar(&opts.DBPath, "db", "", "database file (default $FLEETD_DB, else apikit's database.path)")
	fs.StringVar(&opts.AdminEmail, "admin-email", "", "the admin's email, for the first start (default $ADMIN_EMAIL)")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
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

// bootstrapCmd is the one-time Job of a cluster: it does the first start on
// the volume and stores the admin token in the Secret fleetd-admin-token of
// its namespace, or does nothing when the Secret exists. It never prints the
// token.
func bootstrapCmd(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := bootstrap.Options{Kube: bootstrapKube, Log: stderr}
	fs.StringVar(&opts.DBPath, "db", "", "database file (default $FLEETD_DB, else apikit's database.path)")
	fs.StringVar(&opts.AdminEmail, "admin-email", "", "the admin's email, for the first start (default $ADMIN_EMAIL)")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := bootstrap.Run(ctx, opts); err != nil {
		fmt.Fprintf(stderr, "fleetd bootstrap: %v\n", err)
		return 1
	}
	return 0
}

// proxy ends TLS in front of the fleet service until SIGTERM or SIGINT.
func proxy(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("proxy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts local.ProxyOptions
	fs.StringVar(&opts.Listen, "listen", fmt.Sprintf(":%d", local.DefaultTLSPort), "address to accept TLS connections on, [host]:port")
	fs.StringVar(&opts.Upstream, "upstream", fmt.Sprintf("127.0.0.1:%d", local.DefaultPlainPort), "the fleet service's plain HTTP address, host:port")
	fs.StringVar(&opts.CertFile, "cert", "", "server certificate, PEM")
	fs.StringVar(&opts.KeyFile, "key", "", "the server certificate's private key, PEM")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}
	if opts.CertFile == "" || opts.KeyFile == "" {
		fmt.Fprintln(stderr, "fleetd proxy: --cert and --key are required")
		return 2
	}
	opts.ErrorLog = log.New(stderr, "fleetd proxy: ", log.LstdFlags)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	p, err := local.ListenProxy(opts)
	if err != nil {
		fmt.Fprintf(stderr, "fleetd proxy: %v\n", err)
		return 1
	}
	served := make(chan error, 1)
	go func() { served <- p.Serve() }()
	fmt.Fprintf(stderr, "fleetd proxy: listening on %s, passing requests to %s\n", p.Addr(), opts.Upstream)

	select {
	case err = <-served:
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), proxyShutdownTimeout)
		err = p.Shutdown(shutdownCtx)
		cancel()
		if serveErr := <-served; err == nil {
			err = serveErr
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "fleetd proxy: %v\n", err)
		return 1
	}
	return 0
}

// brokerCmd runs the MQTT broker until SIGTERM or SIGINT. Its settings are
// environment variables: FLEETD_BROKER_ADDR (default :8883), the server
// certificate in FLEETD_BROKER_CERT_FILE and FLEETD_BROKER_KEY_FILE, and
// the CA certificates a client's certificate must be under in
// FLEETD_CA_CERT_FILE. Its log, one JSON object per line, goes to stderr.
func brokerCmd(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("broker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}

	opts := broker.Options{
		Addr:     os.Getenv(brokerAddrEnv),
		CertFile: os.Getenv(brokerCertFileEnv),
		KeyFile:  os.Getenv(brokerKeyFileEnv),
		CAFile:   os.Getenv(enrollment.CACertFileEnv),
		Log:      stderr,
	}
	// The setting of each file, by the Options field a broker.FileError names.
	settings := []struct{ field, env, value string }{
		{"CertFile", brokerCertFileEnv, opts.CertFile},
		{"KeyFile", brokerKeyFileEnv, opts.KeyFile},
		{"CAFile", enrollment.CACertFileEnv, opts.CAFile},
	}
	for _, s := range settings {
		if s.value == "" {
			fmt.Fprintf(stderr, "fleetd broker: %s is not set\n", s.env)
			return 2
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	b, err := broker.Start(opts)
	if err != nil {
		var fileErr *broker.FileError
		if errors.As(err, &fileErr) {
			for _, s := range settings {
				if s.field == fileErr.Field {
					err = fmt.Errorf("%s: %w", s.env, err)
				}
			}
		}
		fmt.Fprintf(stderr, "fleetd broker: %v\n", err)
		return 1
	}

	<-ctx.Done()
	if err := b.Close(); err != nil {
		fmt.Fprintf(stderr, "fleetd broker: %v\n", err)
		return 1
	}
	return 0
}

// localCmd runs `fleetd local up` and `fleetd local down`.
func localCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, "usage: fleetd local up|down [flags]\n")
		return 2
	}
	switch args[0] {
	case "up":
		return localUp(args[1:], stdout, stderr)
	case "down":
		return localDown(args[1:], stderr)
	default:
		fmt.Fprintf(stderr, "fleetd local: unknown command %q\nusage: fleetd local up|down [flags]\n", args[0])
		return 2
	}
}

// localUp starts the broker and the fleet service behind the TLS proxy, and
// prints how to reach them as one JSON object.
func localUp(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("local up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := local.Options{Log: stderr}
	fs.StringVar(&opts.StateDir, "state-dir", defaultStateDir, "directory of the database, the admin token, the certificates, the process ids and the logs")
	fs.IntVar(&opts.PlainPort, "port", local.DefaultPlainPort, "the fleet service's plain HTTP port on 127.0.0.1")
	fs.IntVar(&opts.TLSPort, "tls-port", local.DefaultTLSPort, "the TLS proxy's port")
	fs.IntVar(&opts.BrokerPort, "broker-port", local.DefaultBrokerPort, "the broker's port")
	fs.StringVar(&opts.DeviceAddress, "device-address", local.DefaultDeviceAddress, "the name or address devices reach this machine by, which they are told as the broker's")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	ep, err := local.Up(ctx, opts)
	if err != nil {
		fmt.Fprintf(stderr, "fleetd local up: %v\n", err)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(ep); err != nil {
		fmt.Fprintf(stderr, "fleetd local up: %v\n", err)
		return 1
	}
	return 0
}

// localDown stops the fleet service, the TLS proxy and the broker, and keeps
// the state directory.
func localDown(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("local down", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := local.Options{Log: stderr}
	fs.StringVar(&opts.StateDir, "state-dir", defaultStateDir, "the state directory local up used")
	if code, ok := parse(fs, args, stderr); !ok {
		return code
	}
	if err := local.Down(opts); err != nil {
		fmt.Fprintf(stderr, "fleetd local down: %v\n", err)
		return 1
	}
	return 0
}

// parse parses a subcommand's flags, which take no arguments. When it
// returns false, the command ends with the code it returns.
func parse(fs *flag.FlagSet, args []string, stderr io.Writer) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return 2, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "fleetd %s: unexpected argument %q\n", fs.Name(), fs.Arg(0))
		return 2, false
	}
	return 0, true
}
