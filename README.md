# fleetctl

Fleet Control - Experiments with managing fleets of AutoSD devices

fleetctl manages fleets of AutoSD devices from the cloud. You describe
what a group of devices should run: an OS image and a set of containerized
apps, pinned by digest. fleetctl works out what each device needs, delivers
it, and shows you what every device actually runs. The devices apply
changes themselves: they reboot into a new OS image or restart an app only
when the rules allow it, and they roll back on their own when a new
version fails its checks.

With fleetctl you can:

- **enroll devices** with one-time tokens and an operator's approval, and
  give each device its own certificate;
- **group devices into fleets** by labels, and roll a release out to a
  fleet with one command, waiting until every device has taken it in;
- **update the OS image** of a device (a bootc image) and the **apps** in
  its QM partition, with automatic rollback when a check fails;
- **hold disruptive changes** (a reboot, an app restart) until both the
  operator and the device agree that now is a good time;
- **switch features on demand** for single devices or whole fleets, and
  collect **metrics** from devices;
- **drive all of it from scripts or AI agents**: `fleetctl` prints JSON and
  never prompts, and the fleet service offers an MCP server.

## Contents

- [How it works](#how-it-works): the programs, in one paragraph each.
- [Building and checking](#building-and-checking): toolchains and `make`
  targets.
- [Running the fleet service on OpenShift](#running-the-fleet-service-on-openshift)
- [Running the fleet service locally](#running-the-fleet-service-locally)
- [Examples](#examples): a fleet end to end, locally or on OpenShift,
  step by step.
- [Documentation](#documentation): where to read on.

## How it works

The cloud side is written in Go (module `github.com/rhadp/fleetctl`), the
programs on a device in Rust (one Cargo workspace, its crates under
`crates/`). [docs/architecture.md](docs/architecture.md) shows how they
work together.

- **`fleetd`**, the fleet service, stores device types, releases, fleets
  and devices, works out what each device should run, and offers it all
  through a REST API under `/api/v1` and an MCP server at `/mcp`. Every
  action needs a credential with the right permission and lands in an audit
  log. `fleetd broker` runs the MQTT broker that enrolled devices connect
  to.
- **`fleetctl`** is the CLI that people, scripts and AI agents use to drive
  the fleet service.
- **`app-agent`** runs in the device's QM partition. It enrolls the device,
  holds its one connection to the broker, reports the device's state, and
  brings the apps to what the desired state names.
- **`host-agent`** runs on the device's host. It answers a small, fixed set
  of requests from the app agent, and updates the OS image with bootc,
  checking each new image after the reboot.
- **`device-state`** holds the device's signals, such as
  `safe-to-update=true`, that the vehicle's own software sets.

A device image is an AutoSD bootc system whose QM partition holds the app
agent and no workload of its own. `make image` builds a disk image to boot
in QEMU, and `make device-image` builds the OS image a release rolls out, on
OpenShift with caib. GitHub Actions builds the container images (the fleet
service's and the device programs') from `containers/`. Example workloads,
on the host and in QM, are in [examples/](examples/README.md)
([ADR 34](docs/adr/34-keep-the-example-scenarios-and-their-workloads-in-examples.md)).

## Building and checking

`make build` and `make check` need Go 1.27 and Rust 1.88 or later with
`rustfmt` and `clippy`. `go build ./...` alone needs no Rust, and
`cargo build` alone needs no Go. The Rust workspace also needs a C compiler,
CMake and Perl: the app agent's MQTT transport builds the Paho C client and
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
`ghcr.io/rhadp/fleetd`, `ghcr.io/rhadp/app-agent` and
`ghcr.io/rhadp/host-programs` from `containers/<name>/Containerfile` (see
[docs/openshift.md](docs/openshift.md#the-image)). A device image takes the
app agent and the host's programs from the last two.

## Running the fleet service on OpenShift

Copy `deploy/openshift/overlays/example`, set the namespace, the image, the
admin email and the route's host, and run
`make deploy OVERLAY=<the copy>` on it, on a cluster
with cert-manager and its `openshift-routes` controller. The admin token ends up in the Secret
`fleetd-admin-token`; [docs/openshift.md](docs/openshift.md) says the rest.

## Running the fleet service locally

```sh
ADMIN_EMAIL=you@example.com make cloud-up
```

This starts everything a fleet needs on your machine: the fleet service on
`127.0.0.1:8080` behind a TLS proxy on port 8443, and the MQTT broker on
port 8883. The first run needs `ADMIN_EMAIL`: it creates the admin token
(kept in `.fleetd/admin-token`), a certificate authority, and server
certificates that are also valid for `10.0.2.2`, the address under which a
QEMU device sees your machine. Once everything answers, it prints where to
find it:

```json
{"endpoint_url":"https://localhost:8443","admin_token_file":"/abs/path/.fleetd/admin-token","ca_file":"/abs/path/.fleetd/ca.crt","broker_url":"tls://localhost:8883"}
```

Devices learn the broker's address when their enrollment is approved:
`tls://10.0.2.2:8883`, unless `fleetd local up --device-address` names
another host ([docs/broker.md](docs/broker.md)).

Later runs reuse the CA, the certificates, the admin token and the
database, and need no `ADMIN_EMAIL`. `make cloud-down` stops the fleet
service and keeps `.fleetd/`; `STATE_DIR=<dir>` selects another state
directory. If a port is already in use, nothing starts and the error names
the port.

Pass the three printed values to `fleetctl`:

```sh
bin/fleetctl ca show \
  --endpoint-url https://localhost:8443 \
  --api-key "$(cat .fleetd/admin-token)" \
  --ca-file .fleetd/ca.crt
```

or set `FLEETCTL_ENDPOINT_URL`, `FLEETCTL_API_KEY` and `FLEETCTL_CA_FILE`, or
put `endpoint_url`, `api_key` and `ca_file` in `~/.fleetctl/config.toml`.

## Examples

[examples/README.md](examples/README.md) runs the whole loop, on your
machine or on OpenShift, with example devices that carry workloads of their
own: on the host, and in QM. Four scenarios, step by step:

1. **A fleet from scratch**: build the images, boot two devices in QEMU (or
   lease two Jumpstarter devices on OpenShift), enroll them, put them in a
   fleet, and roll out a first release.
2. **Update the full OS**: a new OS image changes an app of the host and a
   container of QM, with one reboot, and rolls back by itself when its
   check fails.
3. **Update a container in QM**: a new image of one app, restarted without
   a reboot; nothing else on the device changes.
4. **Feature on demand**: a new container in QM for the devices that get
   it, added and removed per device, or started by a signal of the device.

[docs/cli.md](docs/cli.md) has every `fleetctl` command,
[docs/device.md](docs/device.md) the device image, the images of a release
and the devices in QEMU.

## Documentation

Start with [docs/architecture.md](docs/architecture.md) for the big
picture: the programs, how a device enrolls, how a change reaches a device,
and how a device updates itself. [docs/README.md](docs/README.md) is the
map of all documents, by what you want to do: run the fleet service, manage
a fleet with the CLI, the API or an AI agent, or build and run devices. The
decisions behind the design are recorded in [docs/adr/](docs/adr/).
