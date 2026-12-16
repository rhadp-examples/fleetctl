package fleetd

import (
	"cmp"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/rhadp/fleetctl/internal/fleets"
)

// The two settings that tell the fleet service of a registry front. Both or
// neither are set.
const (
	// RegistryPublicURLEnv names the front's registry endpoint as devices
	// reach it, https://host or https://host:port: every image reference a
	// device is given names this host.
	RegistryPublicURLEnv = "FLEETD_REGISTRY_PUBLIC_URL"
	// RegistryCredentialURLEnv names the front's credential endpoint as
	// devices reach it, in the same form: a device asks there for its pull
	// credential.
	RegistryCredentialURLEnv = "FLEETD_REGISTRY_CREDENTIAL_URL"
)

// registryOf reads the registry front's two addresses from opts and the
// environment. Without either there is no front. One without the other, and
// one that is not https://host or https://host:port with nothing else, is an
// error that names the setting at fault.
func registryOf(opts Options) (fleets.Registry, error) {
	r := fleets.Registry{
		PublicURL:     cmp.Or(opts.RegistryPublicURL, os.Getenv(RegistryPublicURLEnv)),
		CredentialURL: cmp.Or(opts.RegistryCredentialURL, os.Getenv(RegistryCredentialURLEnv)),
	}
	switch {
	case r.PublicURL == "" && r.CredentialURL == "":
		return fleets.Registry{}, nil
	case r.PublicURL == "":
		return fleets.Registry{}, fmt.Errorf("%s is not set, which %s needs", RegistryPublicURLEnv, RegistryCredentialURLEnv)
	case r.CredentialURL == "":
		return fleets.Registry{}, fmt.Errorf("%s is not set, which %s needs", RegistryCredentialURLEnv, RegistryPublicURLEnv)
	}
	for _, s := range []struct{ env, value string }{
		{RegistryPublicURLEnv, r.PublicURL},
		{RegistryCredentialURLEnv, r.CredentialURL},
	} {
		u, err := url.Parse(s.value)
		// A colon without a port is no port: the host would end in it.
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || u.User != nil || u.Opaque != "" ||
			u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return fleets.Registry{}, fmt.Errorf("%s: %q is not https://host or https://host:port", s.env, s.value)
		}
	}
	return r, nil
}
