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
`device-images`, `devspace-image` and `vm-up`, `vm-list` and `vm-down`,
builds the four into a device image, an AutoSD bootc system with a QM
partition, locally or on OpenShift, and starts devices from it in QEMU
against the local fleet service.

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
make images                                  # build and push the fleet service's image
make image DEVICE_TYPE=<device type>         # build the device image images/<device type>-<arch>.qcow2
make vm-up N=2 DEVICE_TYPE=<device type>     # start two devices in QEMU; make vm-list, make vm-down
make devspace-image DEVICE_TYPE=<device type>   # in a DevSpace on OpenShift: build the device image on the cluster
make clean                                   # stop the local setup and delete everything it left
```

`make images` pushes to `$(REGISTRY)/$(NAMESPACE)/fleetd:$(TAG)` and then
to `$(REGISTRY)/$(NAMESPACE)/fleetd:latest` (`REGISTRY` is `ghcr.io`,
`NAMESPACE` `rhadp-examples` and `TAG` the short commit id unless set) with
`CONTAINER_TOOL` (`podman` unless set), for `PLATFORM` (`linux/amd64`
unless set), and prints the reference with `TAG` as the last line of stdout.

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

## End to end: a local fleet

This walk-through runs the whole loop on one machine: the fleet service,
two devices in QEMU, their enrollment, a fleet, and a release rolled out to
it. Besides what `make build` needs, it needs rootful Podman (on macOS a
rootful Podman machine: `podman machine set --rootful`, `podman machine
start`), `qemu-system-<arch>` on `PATH`, `jq`, and the ports 8080, 8443,
8883, 2222 and 2223. The device type is `demo-a` throughout.

**1. Start the fleet service and point `fleetctl` at it.**

```sh
make build
ADMIN_EMAIL=you@example.com make cloud-up

export FLEETCTL_ENDPOINT_URL=https://localhost:8443
export FLEETCTL_API_KEY="$(cat .fleetd/admin-token)"
export FLEETCTL_CA_FILE=.fleetd/ca.crt

bin/fleetctl status        # connected to the broker, no devices yet
```

**2. Create the device type.** A device's enrollment can be approved only
once its device type exists. `architecture` is the one of this machine,
`aarch64` or `x86_64`, as the devices' image is built for it;
`os_image_repository` is where `make device-images` pushes the OS image in
step 5.

```sh
echo '{"name": "demo-a", "os_image_repository": "ghcr.io/rhadp-examples/demo-a-os", "architecture": "aarch64"}' \
  | bin/fleetctl device-type create -
```

**3. Build the device image and start two devices.** The first build of
the image takes tens of minutes; later ones reuse its work. `make vm-up`
creates one enrollment token per device with the credential exported above
and gives each device its seed.

```sh
make image DEVICE_TYPE=demo-a          # images/demo-a-<arch>.qcow2
make vm-up N=2 DEVICE_TYPE=demo-a
make vm-list                           # each device's DID once it has booted
```

**4. Approve the devices and put them in a fleet.** Each device sends its
enrollment request once it has booted, within a few minutes. Approval
issues its certificate, and the label puts it in the fleet's selector.

```sh
bin/fleetctl enrollment list --state Pending

for did in $(bin/fleetctl enrollment list --state Pending | jq -r '.items[].did'); do
  bin/fleetctl enrollment approve "$did" --label site=lab
done

echo '{"name": "lab", "device_type": "demo-a", "selector": {"site": "lab"}}' \
  | bin/fleetctl fleet create -

bin/fleetctl device list --fleet lab   # both devices, Online once connected to the broker
bin/fleetctl status
```

**5. Roll out a release.** `make device-images` builds the OS image of
`demo-a` and the image of `ticker`, pushes both to
`ghcr.io/rhadp-examples` with the login Podman holds (`podman login
ghcr.io`), and prints their digests. To push to a namespace of your own,
add `NAMESPACE=<namespace>` and use it in the device type of step 2 too.
The devices pull the images without credentials, so the packages have to
be public.

The release names the OS image by its digest and two apps. `ticker` comes
with the OS image, as the unit `ticker.container` in QM, so the release
names it `platform-bound`, without an image, and only gives it a config,
which it reads again on `reload`. The image of `ticker` that was pushed
runs beside it as an independent app under a name of its own, `clock`: a
release that named it `ticker` would meet the OS image's unit, which the QM
agent does not overwrite, and the app would end `Failed`, reason
`unit-not-ours`. QM's containers share one network, so `clock` answers its
health check on a port of its own. `fleet set --wait` returns once every
device of the fleet has taken the release in.

```sh
make device-images DEVICE_TYPE=demo-a VERSION=1 > release-1.json

jq '{name: "r1", device_type: .device_type, os_image_digest: .os_image.digest,
     apps: [
       {name: "ticker", class: "platform-bound", activation: "reload",
        config_files: [{path: "/etc/ticker/config.toml", content: "message = \"hello from r1\"\n"}]},
       {name: "clock", class: "independent", activation: "restart", image: .apps[0].image,
        config_files: [{path: "/etc/ticker/config.toml",
                        content: "name = \"clock\"\nmessage = \"tock\"\nhealth_listen = \"127.0.0.1:8081\"\n"}]}
     ]}' release-1.json \
  | bin/fleetctl release create -

bin/fleetctl fleet set lab --release r1 --wait 1800
bin/fleetctl device show <did>         # desired state, and the device's last inventory in actual
```

**6. Log in to a device.** To see what the roll-out did on a device, log
in to it over SSH. Device `<index>` of `make vm-list` listens on port
`2221 + <index>` of this machine (2222 for the first, 2223 for the
second), and `root` logs in with the password `password`: the image is a
development image. Every device of every run has a new host key, so the
options below keep it out of `~/.ssh/known_hosts`.

```sh
ssh -p 2222 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null root@localhost
```

On the host, the OS image and the host agent:

```sh
bootc status                                  # booted, staged and rollback images
journalctl -b -u host-agent --no-pager        # the host agent's log
```

The apps run in QM, the partition beside the host; `qmc exec --` runs a
command there:

```sh
qmc exec -- podman ps                         # the apps' containers: ticker and clock
qmc exec -- systemctl status ticker           # the unit of an app
qmc exec -- journalctl -b -u qm-agent -o cat --no-pager   # the QM agent's log
qmc exec -t -- sh                             # a shell in QM: -t gives it a terminal
```

**7. Tear it down.**

```sh
make vm-down      # stops the devices and deletes .vms/
make cloud-down   # stops the fleet service, keeps .fleetd/
```

A later `make cloud-up` starts the same fleet service again, with its
admin token, CA, device types, releases and fleets.

**8. Reset the local setup.** To start over from nothing, `make clean`
stops the devices and the fleet service, when they run, and deletes
everything the walk-through left on this machine:

```sh
make clean
```

- in the working tree: `.vms/` (the devices), `.fleetd/` (the fleet
  service's database, admin token, CA and logs), `images/` and
  `device/build/` (the device image and what its build took), `bin/` and
  `target/` (the programs' builds) and the `release-*.json` files of
  step 5;
- in Podman: the images the builds made (`localhost/fleet-*`), the images
  `make device-images`, `make devspace-image` and `make images` tagged for
  `ghcr.io/rhadp-examples` (`NAMESPACE=<namespace>` names another
  namespace, as in step 5), and the image builder's image.

When the devices or the fleet service do not stop, it ends there with an
error and deletes nothing more. Without a Podman that answers it deletes the files and leaves the
images, saying so. What was pushed to `ghcr.io` stays there. The next run
starts again at step 1, with a first build of the device image.

[docs/cli.md](docs/cli.md) has every `fleetctl` command,
[docs/device.md](docs/device.md) the device image, the images of a release
and the devices in QEMU.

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
- [docs/devspace-build.md](docs/devspace-build.md): building the device
  image on OpenShift from a DevSpace with `make devspace-image`, and the
  steps it runs by hand.
- [docs/adr/](docs/adr/): the decisions the code alone does not show.
