# fleetctl

Fleet Control - Experiments with managing fleets of AutoSD devices

The repository builds the cloud side in Go (module
`github.com/rhadp/fleetctl`), on [apikit](https://github.com/txsvc/apikit)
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

The device side is three programs, described in
[docs/device.md](docs/device.md):

- `device-state`, the service on the host that holds the device's signals
  as `name=value` pairs, and the commands that set and read them.
- `host-agent`, the OTA agent on the host: it answers a fixed list of
  operations over a socket shared with QM and refuses everything else.
- `qm-agent`, the OTA agent in QM: it reads the host agent's status and
  signals over that socket, enrolls the device with the seed it was given,
  and holds the device's connection to the MQTT broker.

The device image is an AutoSD bootc system with a QM partition that holds
the three and no workload of its own. `make image` builds it locally with
the image builder, `make device-image` on OpenShift with caib, and `make
vm-run` boots a device from it in QEMU against the local fleet service.
GitHub Actions builds the container images, the fleet service's and the
device programs', from `containers/`; the Makefile builds none. The demo
workload `ticker` is still in `crates/ticker`, but nothing builds or ships
it: it moves to a repository of examples
([ADR 32](docs/adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)).

## Building and checking

`make build` and `make check` need Go 1.27 and Rust 1.88 or later with
`rustfmt` and `clippy`. `go build ./...` alone needs no Rust, and
`cargo build` alone needs no Go. The Rust workspace also needs a C compiler,
CMake and Perl: the QM agent's MQTT transport builds the Paho C client and
OpenSSL from source.

```sh
make build   # bin/fleetd and bin/fleetctl, and the device programs under target/release/
make check   # gofmt check and go vet ./..., then go test ./... -count=1 at the same time as
             # cargo fmt --all --check, cargo clippy --workspace --all-targets -- -D warnings, cargo test --workspace
make image DEVICE_TYPE=<device type>          # build the device image images/<device type>-<arch>.qcow2 locally
make vm-run DEVICE_TYPE=<device type>         # boot a device from it in QEMU, in the foreground
make device-image DEVICE_TYPE=<device type>   # build the device image on OpenShift with caib and push it
make clean                                    # stop the local setup and delete everything it left
```

The container images are not built by the Makefile: GitHub Actions builds
`ghcr.io/rhadp/fleetd`, `ghcr.io/rhadp/qm-agent` and
`ghcr.io/rhadp/host-programs` from `containers/<name>/Containerfile` (see
[docs/openshift.md](docs/openshift.md#the-image)). A device image takes the
QM agent and the host's programs from the last two.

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
start`), `qemu-system-<arch>` and `python3` on `PATH`, `jq`, and the ports
8080, 8443, 8883, 2222 and 2223. The release of step 5 is built on
OpenShift, so that step needs `caib` too. The device type is `demo-a`
throughout.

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
`os_image_repository` is where `make device-image` pushes the OS image in
step 5.

```sh
echo '{"name": "demo-a", "os_image_repository": "ghcr.io/rhadp-examples/demo-a-os", "architecture": "aarch64"}' \
  | bin/fleetctl device-type create -
```

**3. Build the device image and start two devices.** The first build of
the image takes tens of minutes; later ones reuse its work. It takes the
host's programs and the QM agent from the images GitHub Actions publishes,
`ghcr.io/rhadp/host-programs` and `ghcr.io/rhadp/qm-agent`. `make vm-run`
boots one device in the foreground, its serial console on the terminal
(Ctrl-A X ends it), so each device has a terminal of its own. Each creates
one enrollment token with the credential exported above and gives the
device its seed.

```sh
make image DEVICE_TYPE=demo-a                          # images/demo-a-<arch>.qcow2
make vm-run DEVICE_TYPE=demo-a                         # the first device, SSH on port 2222
make vm-run DEVICE_TYPE=demo-a VM=2 SSH_PORT=2223      # in another terminal: the second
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

**5. Roll out a release.** `make device-image` has the cluster's build
service build the OS image of `demo-a` with caib, pushes it to
`ghcr.io/rhadp-examples` with the login Podman holds (`podman login
ghcr.io`), and prints its digest. It needs `caib` on `PATH` and logged in
to the cluster (`caib login`); [docs/devspace-build.md](docs/devspace-build.md)
says how. To push to a namespace of your own, add `NAMESPACE=<namespace>`
and use it in the device type of step 2 too. The devices pull the image
without credentials, so the package has to be public.

The release names the OS image by its digest and no apps: the image
carries no workload of its own. `fleet set --wait` returns once every
device of the fleet has taken the release in.

```sh
make device-image DEVICE_TYPE=demo-a TAG=1 > release-1.json

jq '{name: "r1", device_type: .device_type, os_image_digest: .os_image.digest, apps: []}' release-1.json \
  | bin/fleetctl release create -

bin/fleetctl fleet set lab --release r1 --wait 1800
bin/fleetctl device show <did>         # desired state, and the device's last inventory in actual
```

**6. Log in to a device.** To see what the roll-out did on a device, log
in to it over SSH, on the port `make vm-run` gave it (2222 for the first
device, 2223 for the second). `root` logs in with the password `password`:
the image is a development image. Every device of every run has a new host
key, so the options below keep it out of `~/.ssh/known_hosts`.

```sh
ssh -p 2222 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null root@localhost
```

On the host, the OS image and the host agent:

```sh
bootc status                                  # booted, staged and rollback images
journalctl -b -u host-agent --no-pager        # the host agent's log
```

QM is the partition beside the host, where the QM agent and the apps of a
release run; `qmc exec --` runs a command there:

```sh
qmc exec -- podman ps                         # QM's containers: the QM agent
qmc exec -- journalctl -b -u qm-agent -o cat --no-pager   # the QM agent's log
qmc exec -t -- sh                             # a shell in QM: -t gives it a terminal
```

**7. Tear it down.** End each device with Ctrl-A X in its terminal, then:

```sh
make cloud-down   # stops the fleet service, keeps .fleetd/
```

A later `make cloud-up` starts the same fleet service again, with its
admin token, CA, device types, releases and fleets, and a later `make
vm-run` boots the same devices again from their disks under `.vms/`.

**8. Reset the local setup.** To start over from nothing, stop the
devices, then `make clean` stops the fleet service, when it runs, and
deletes everything the walk-through left on this machine:

```sh
make clean
```

- in the working tree: `.vms/` (the devices), `.fleetd/` (the fleet
  service's database, admin token, CA and logs), `images/` and
  `device/build/` (the device image and what its build took), `bin/` and
  `target/` (the programs' builds) and the `release-*.json` files of
  step 5;
- in Podman: the device images the builds made (`localhost/fleet-*`), the
  OS images `make device-image` labelled for `ghcr.io/rhadp-examples`
  (`NAMESPACE=<namespace>` names another namespace, as in step 5), the
  images of the host's programs and of the QM agent the builds took, and
  the image builder's image.

When the fleet service does not stop, it ends there with an error and
deletes nothing more. Without a Podman that answers it deletes the files
and leaves the images, saying so. What was pushed to `ghcr.io` stays
there. The next run starts again at step 1, with a first build of the
device image.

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
  image on OpenShift with caib through `make device-image`, from a DevSpace
  or any machine with caib.
- [docs/adr/](docs/adr/): the decisions the code alone does not show.
