# fleetctl

Fleet Control - Experiments with managing fleets of AutoSD devices

The repository builds the cloud side in Go (module
`github.com/txsvc/fleetctl`), on [apikit](https://github.com/txsvc/apikit)
v0.5.0, and the programs that run on a device in Rust (one Cargo workspace,
its crates under `crates/`).

The cloud side is two programs:

- `fleetd`, the fleet service: apikit's REST API under `/api/v1` with the
  fleet's permissions, the CA endpoint, the audit log, device types and
  releases, fleets and devices with each device's desired state, and the
  enrollment of devices with one-time tokens and operator approval, the
  MCP server at `/mcp` with one tool for every action, plus the commands
  that run it locally behind a TLS proxy and do its first start on
  OpenShift.
- `fleetctl`, the CLI people and AI agents drive the fleet service with. It
  prints JSON only on stdout and never prompts.

The device side is four programs, described in
[docs/device.md](docs/device.md):

- `ticker`, the demo workload: it logs a message at an interval and answers
  a health check.
- `device-state`, the service on the host that holds the device's signals
  as `name=value` pairs, and the commands that set and read them.
- `host-agent`, the OTA agent on the host: it answers a fixed list of
  operations over a socket shared with QM and refuses everything else.
- `qm-agent`, the OTA agent in QM: it reads the host agent's status and
  signals over that socket, enrolls the device with the seed it was given,
  and holds the device's connection to the MQTT broker.

`devkit`, a third Go program behind the make targets `image`,
`device-images` and `vm-up`, `vm-list` and `vm-down`, builds the four into
a device image, an AutoSD bootc system with a QM partition, and starts
devices from it in QEMU against the local fleet service.

## Building and checking

`make build` and `make check` need Go 1.27 and Rust 1.88 or later with
`rustfmt` and `clippy`. `go build ./...` alone needs no Rust, and
`cargo build` alone needs no Go. The Rust workspace also needs a C compiler,
CMake and Perl: the QM agent's MQTT transport builds the Paho C client and
OpenSSL from source.

```sh
make build   # bin/fleetd, bin/fleetctl and bin/devkit, and the device programs under target/release/
make check   # gofmt check and go vet ./..., then go test ./... -count=1 at the same time as
             # cargo fmt --all --check, cargo clippy --workspace --all-targets -- -D warnings, cargo test --workspace
make images NAMESPACE=<registry namespace>   # build and push the fleet service's image
make image DEVICE_TYPE=<device type>         # build the device image images/<device type>-<arch>.qcow2
make vm-up N=2 DEVICE_TYPE=<device type>     # start two devices in QEMU; make vm-list, make vm-down
```

`make images` pushes to `$(REGISTRY)/$(NAMESPACE)/fleetd:$(TAG)`
(`REGISTRY` is `quay.io` and `TAG` the short commit id unless set) with
`CONTAINER_TOOL` (`podman` unless set), for `PLATFORM` (`linux/amd64`
unless set), and prints the image reference as the last line of stdout.

## Running the fleet service on OpenShift

Copy `deploy/openshift/overlays/example`, set the namespace, the image, the
admin email and the route's host, and run `oc apply -k` on it, on a cluster
with cert-manager and its `openshift-routes` controller. The admin token ends up in the Secret
`fleetd-admin-token`; [docs/openshift.md](docs/openshift.md) says the rest.

## Running the fleet service locally

```sh
ADMIN_EMAIL=you@example.com make cloud-up
```

The first run does apikit's first start with `ADMIN_EMAIL`, keeps the admin
token in `.fleetd/admin-token` (mode 0600), creates a certificate authority
(valid for 10 years) and a server certificate for `localhost`, the
machine's addresses and 10.0.2.2 (the machine as a QEMU device sees it), starts the MQTT broker
(`fleetd broker`) on port 8883, `fleetd serve` on `127.0.0.1:8080` and the TLS
proxy on port 8443, and prints one JSON object once the broker accepts a TLS
connection and the fleet service answers through the proxy:

```json
{"endpoint_url":"https://localhost:8443","admin_token_file":"/abs/path/.fleetd/admin-token","ca_file":"/abs/path/.fleetd/ca.crt","broker_url":"tls://localhost:8883"}
```

The broker is where enrolled devices connect, with the certificate the fleet
service issued them; it has a server certificate under the same CA, and the
fleet service connects to it with a client certificate of its own
([docs/broker.md](docs/broker.md)). A device is told the broker's address
when its enrollment is approved: `tls://10.0.2.2:8883`, unless
`fleetd local up --device-address` names another host.

Later runs reuse the CA, the certificates, the admin token and the
database, need no `ADMIN_EMAIL`, and print the same. `make cloud-down` stops
the three processes and keeps `.fleetd/`. `STATE_DIR=<dir>` selects another state
directory. A first run without `ADMIN_EMAIL`, or with port 8080, 8443 or 8883 in
use, starts nothing and exits non-zero naming the variable or the port.

Pass the three printed values to `fleetctl`:

```sh
bin/fleetctl ca show \
  --endpoint-url https://localhost:8443 \
  --api-key "$(cat .fleetd/admin-token)" \
  --ca-file .fleetd/ca.crt
```

or set `FLEETCTL_ENDPOINT_URL`, `FLEETCTL_API_KEY` and `FLEETCTL_CA_FILE`, or
put `endpoint_url`, `api_key` and `ca_file` in `~/.fleetctl/config.toml`.

## Documentation

- [docs/broker.md](docs/broker.md): the MQTT broker between the devices and
  the fleet service: who it admits, the topics, the list of enrolled devices
  and its log.
- [docs/cli.md](docs/cli.md): `fleetctl` and `fleetd`, their commands,
  settings, output and exit codes.
- [docs/api.md](docs/api.md): the REST API, its errors, permissions and the
  audit log; [api/openapi.yaml](api/openapi.yaml) describes the fleet
  service's own endpoints.
- [docs/mcp.md](docs/mcp.md): the MCP server for AI agents, its tools,
  results and refusals, and how another part of the fleet service adds tools.
- [docs/desired-state.md](docs/desired-state.md): fleet membership and how
  each device's desired state is worked out.
- [docs/enrollment.md](docs/enrollment.md): how a device enrolls, its
  endpoints, the signed request for the outcome, and the signer.
- [docs/device.md](docs/device.md): the programs that run on a device, the
  socket between the host agent and the QM agent, the Rust workspace, the
  device image, the images a release names and devices in QEMU.
- [docs/openshift.md](docs/openshift.md): the image, the manifests, the
  first start as a Job, cert-manager's certificates and the checks on a
  cluster.
- [docs/adr/](docs/adr/): the decisions the code alone does not show.
