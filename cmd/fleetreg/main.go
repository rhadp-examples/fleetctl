// Command fleetreg is the registry front: the registry devices pull every
// image through. It holds the credentials of the upstream registries, gives
// an enrolled device a pull credential for its device certificate, and
// serves each device the images its desired state names and no others.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/rhadp/fleetctl/internal/registry"
)

// version is the version the line started names; the Makefile links
// VERSION into it.
var version = "dev"

// The settings of fleetreg, all of the environment.
const (
	certFileEnv       = "FLEETREG_TLS_CERT_FILE"
	keyFileEnv        = "FLEETREG_TLS_KEY_FILE"
	caFileEnv         = "FLEETREG_CA_FILE"
	signingKeyFileEnv = "FLEETREG_SIGNING_KEY_FILE"
	upstreamFileEnv   = "FLEETREG_UPSTREAM_CREDENTIALS_FILE"
	brokerURLEnv      = "FLEETREG_BROKER_URL"
	clientCertFileEnv = "FLEETREG_BROKER_CLIENT_CERT_FILE"
	clientKeyFileEnv  = "FLEETREG_BROKER_CLIENT_KEY_FILE"
	registryAddrEnv   = "FLEETREG_REGISTRY_ADDR"
	credentialAddrEnv = "FLEETREG_CREDENTIAL_ADDR"
	upstreamCAFileEnv = "FLEETREG_UPSTREAM_CA_FILE"
)

const usage = `usage: fleetreg

The registry front. It takes no flag and no argument; its settings are these
variables of the environment.

Required:
  FLEETREG_TLS_CERT_FILE              the credential endpoint's server certificate, PEM
  FLEETREG_TLS_KEY_FILE               its private key, PEM
  FLEETREG_CA_FILE                    the CA certificates device certificates and the broker's are under, PEM
  FLEETREG_SIGNING_KEY_FILE           the key pull credentials are signed with, 32 bytes or more
  FLEETREG_UPSTREAM_CREDENTIALS_FILE  {"registries": {"<host>": {"username": "…", "password": "…"}}}
  FLEETREG_BROKER_URL                 the broker, tls://host:port
  FLEETREG_BROKER_CLIENT_CERT_FILE    the certificate shown to the broker, common name fleet-registry, PEM
  FLEETREG_BROKER_CLIENT_KEY_FILE     its private key, PEM

Optional:
  FLEETREG_REGISTRY_ADDR              where the registry endpoint listens, plain HTTP (default :8884)
  FLEETREG_CREDENTIAL_ADDR            where the credential endpoint listens, TLS (default :8885)
  FLEETREG_UPSTREAM_CA_FILE           CA certificates of upstream registries beside the system's, PEM
`

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// run runs fleetreg until SIGTERM or SIGINT and returns its exit code: 0
// after a stop, 1 for a setting it cannot use, 2 for a flag, an argument or
// a required setting that is not set.
func run(args []string, stdout, stderr io.Writer) int {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" {
			fmt.Fprint(stdout, usage)
			return 0
		}
	}
	if len(args) > 0 {
		what := "argument"
		if strings.HasPrefix(args[0], "-") {
			what = "flag"
		}
		fmt.Fprintf(stderr, "fleetreg: unknown %s %q\n\n%s", what, args[0], usage)
		return 2
	}

	opts := registry.Options{
		RegistryAddr:            os.Getenv(registryAddrEnv),
		CredentialAddr:          os.Getenv(credentialAddrEnv),
		CertFile:                os.Getenv(certFileEnv),
		KeyFile:                 os.Getenv(keyFileEnv),
		CAFile:                  os.Getenv(caFileEnv),
		SigningKeyFile:          os.Getenv(signingKeyFileEnv),
		UpstreamCredentialsFile: os.Getenv(upstreamFileEnv),
		UpstreamCAFile:          os.Getenv(upstreamCAFileEnv),
		BrokerURL:               os.Getenv(brokerURLEnv),
		BrokerClientCertFile:    os.Getenv(clientCertFileEnv),
		BrokerClientKeyFile:     os.Getenv(clientKeyFileEnv),
		Version:                 version,
		Log:                     stderr,
	}
	// The setting of each field a registry.FileError names.
	settings := []struct {
		field, env, value string
		required          bool
	}{
		{"CertFile", certFileEnv, opts.CertFile, true},
		{"KeyFile", keyFileEnv, opts.KeyFile, true},
		{"CAFile", caFileEnv, opts.CAFile, true},
		{"SigningKeyFile", signingKeyFileEnv, opts.SigningKeyFile, true},
		{"UpstreamCredentialsFile", upstreamFileEnv, opts.UpstreamCredentialsFile, true},
		{"BrokerURL", brokerURLEnv, opts.BrokerURL, true},
		{"BrokerClientCertFile", clientCertFileEnv, opts.BrokerClientCertFile, true},
		{"BrokerClientKeyFile", clientKeyFileEnv, opts.BrokerClientKeyFile, true},
		{"UpstreamCAFile", upstreamCAFileEnv, opts.UpstreamCAFile, false},
	}
	for _, s := range settings {
		if s.required && s.value == "" {
			fmt.Fprintf(stderr, "fleetreg: %s is not set\n", s.env)
			return 2
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	front, err := registry.Start(opts)
	if err != nil {
		var fileErr *registry.FileError
		if errors.As(err, &fileErr) {
			for _, s := range settings {
				if s.field == fileErr.Field {
					err = fmt.Errorf("%s: %w", s.env, err)
				}
			}
		}
		fmt.Fprintf(stderr, "fleetreg: %s\n", strings.ReplaceAll(err.Error(), "\n", " "))
		return 1
	}

	<-ctx.Done()
	if err := front.Close(); err != nil {
		fmt.Fprintf(stderr, "fleetreg: %v\n", err)
		return 1
	}
	return 0
}
