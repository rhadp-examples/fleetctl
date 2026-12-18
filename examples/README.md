# Examples

Five scenarios that show what fleetctl does with a small fleet of example
devices: from an empty fleet service to devices that update their whole OS,
one container in QM, or take on a new container on demand. Each scenario
says what it shows, how it works, how to run it step by step, and what to
look for on the devices.

Every scenario runs in one of two places, with the same commands:

- **locally**: the fleet service (`make cloud-up`) and the devices (QEMU)
  on your machine, the OS images built with the image builder on your
  machine;
- **on OpenShift**: the fleet service deployed in a namespace of the
  cluster, the OS images built by the cluster's build service with `caib`,
  and the devices Jumpstarter's virtual devices, QEMU VMs in the cluster,
  driven from an OpenShift Dev Spaces workspace (a DevSpace).

Everything the examples need is in this directory. They build on the
repository's own pieces: the device image of `device/manifests/`, the root
`Makefile`'s image and VM targets, and `fleetctl`.

## Contents

- [The example devices](#the-example-devices): what runs where, and the
  three workloads.
- [Before you start](#before-you-start): tools, logins and settings, local
  and on OpenShift, and installing and logging in to
  [Jumpstarter](#jumpstarter).
- [The scripts](#the-scripts): what each script of `bin/` does.
- [Scenario 1: A fleet from scratch](#scenario-1-a-fleet-from-scratch):
  build, boot, enroll, group and roll out a first release.
- [Scenario 2: Update the full OS](#scenario-2-update-the-full-os): a new
  OS image changes an app of the host and a container of QM, with one
  reboot.
- [Scenario 3: Update a container in QM](#scenario-3-update-a-container-in-qm):
  a new image of one app, restarted without a reboot.
- [Scenario 4: Feature on demand](#scenario-4-feature-on-demand): a new
  container in QM for the devices that ask for it.
- [Scenario 5: A fleet without QM](#scenario-5-a-fleet-without-qm):
  scenario 1 with devices that have no QM partition.
- [Tearing down](#tearing-down)
- [When something does not work](#when-something-does-not-work)
- [Developing the workloads](#developing-the-workloads)

## The example devices

An example device is the repository's device image (the host agent, the
device-state service, QM and the app agent; see
[../docs/device.md](../docs/device.md)) with two workloads of its own, one
on each side of the partition, and a third that a release can add:

```
 ┌─ host (root partition) ─────────────────────────────────────────────┐
 │  host-agent   device-state   watchdog ← in the OS image             │
 │ ┌─ QM ─────────────────────────────────────────────────────────────┐│
 │ │  app-agent   ticker ← in the OS image                             ││
 │ │             tocker ← installed by a release (scenarios 3 and 4)  ││
 │ └──────────────────────────────────────────────────────────────────┘│
 └─────────────────────────────────────────────────────────────────────┘
```

| Workload | Where it runs | How it gets there | How it is updated |
|---|---|---|---|
| `watchdog` | on the host, a container of the host's Podman | in the OS image: `/usr/share/containers/systemd/watchdog.container` | with a new OS image |
| `ticker` | in QM, a container of QM's Podman | in the OS image: QM's `/etc/containers/systemd/ticker.container`; the app agent reports it as a platform-bound app | with a new OS image |
| `tocker` | in QM, a container of QM's Podman | a release names its image, and the app agent installs it | with a new release |

All three are small Rust programs of this directory's workspace
(`crates/`). `ticker` writes `ticker: tick` every 10 s and answers a health
check; `tocker` is its variant, with its own name, config file and health
check port, so the two run side by side in QM. `watchdog` looks at QM from
the outside: every 10 s it reads from the host's cgroup tree whether
`qm.service` has processes, and writes `watchdog 1: qm.service is running`.
Each says at its start which version it is, and its image carries the version
as the label `org.opencontainers.image.revision`, which a device's inventory
reports as the app's `image_revision`, so `fleetctl` shows which version a
device runs.

The scenarios use two versions of everything, `1` and `2`:

| What | Version 1 and 2 | Built by |
|---|---|---|
| the images of the three workloads | `REGISTRY/NAMESPACE/{ticker,tocker,watchdog}:<version>` | `bin/images <version>` |
| the OS image, with `watchdog` and `ticker` of that version | `REGISTRY/NAMESPACE/DEVICE_TYPE-os:<version>` | `bin/os-image <version>` |
| its disk, which a new device boots | locally `build/os/<version>/disk.qcow2`; on OpenShift `REGISTRY/NAMESPACE/DEVICE_TYPE-os-disk:<version>` | `bin/os-image <version>` |

`REGISTRY`, `NAMESPACE`, `DEVICE_TYPE` and `FLEET` come from
[config.env](config.env): `ghcr.io`, `rhadp-examples`, `example` and
`example` unless you set them in the environment. With `QM=off` they are
`example-noqm` and `example-noqm`, for the devices without QM of
[scenario 5](#scenario-5-a-fleet-without-qm).

## Before you start

**In both places** you need Podman logged in to the registry with a token
that may push to `NAMESPACE`, `jq`, and Go to build `fleetctl` (the scripts
build it into `build/bin/` at first use):

```sh
podman login ghcr.io --authfile ~/.config/containers/auth.json   # a classic PAT with write:packages
```

The devices and the image builder pull the images without credentials, so
the packages have to be **public**. A new package on ghcr.io starts
private: after the first push of each (`ticker`, `tocker`, `watchdog`,
`<device type>-os` and, on OpenShift, `<device type>-os-disk`; scenario 5
adds `example-noqm-os` and `example-noqm-os-disk`), make it public in its
package settings on GitHub. To use a namespace of your own,
set `NAMESPACE` for every command, for example in your shell's
environment.

That holds with `PRIVATE=off`, which is the default, and in either mode
for the steps that build an OS image and flash a device. With
`PRIVATE=on` the devices pull through the fleet's registry front, and the
packages can be private once the devices run: see
[Private packages](#private-packages).

**Locally** you need what the repository's own local walk-through needs
(see [../README.md](../README.md#building-and-checking) and
[../docs/device.md](../docs/device.md#devices-in-qemu)): Go and Rust for
`make build`, rootful Podman (on macOS a rootful Podman machine: `podman
machine set --rootful`), `qemu-system-<arch>`, `python3`, and the ports
8080, 8443, 8883, 2222 and 2223 free. The first build of an OS image takes
tens of minutes; later ones reuse its work.

**On OpenShift** you work in a DevSpace started from this repository's
[`.devfile.yaml`](../.devfile.yaml), which holds Podman, `oc`, `caib` and
`jmp`, on an `aarch64` node (the devices are `arm64`), and you need:

- the fleet service deployed in a namespace, as
  [../docs/openshift.md](../docs/openshift.md#deploying-step-by-step) says,
  and `oc` logged in to that cluster;
- `caib` logged in to the cluster's build service, as
  [../docs/devspace-build.md](../docs/devspace-build.md#setting-up) says
  (`jmp-login` does it, [below](#jumpstarter));
- a Jumpstarter client whose leases reach exporters with the labels
  `JMP_SELECTOR` (`type=virtual,device=qemu` unless set): the same
  `jmp-login` configures it.

The devices reach the fleet service and its broker through the routes of
the deployment, and the registry over the network: the Jumpstarter
devices need both, and NTP, from inside the cluster.

### Jumpstarter

The devices on OpenShift are leased, flashed and powered through
Jumpstarter's `jmp`. To install it, with the QEMU drivers the exporters of
the examples use, run this from the repository's root:

```sh
make local-venv          # needs uv
. venv/bin/activate      # in every shell that runs the scripts
jmp version
```

`make local-venv` makes the Python virtual environment `venv/` (ignored by
git) from scratch, removing one that is there. It installs `jumpstarter-all`
from `JUMPSTARTER_REPO` at `JUMPSTARTER_VERSION` (the `develop` branch of
`github.com/mickume/jumpstarter` unless set), and the `rhas-driver-qemu`,
`rhas-driver-opendal` and `rhas-driver-power` drivers of
`github.com/rhadp/qemu-exporter`. For another Jumpstarter, name it on the
command line: `make local-venv JUMPSTARTER_VERSION=<branch, tag or commit>`.

Then log `jmp` and `caib` in with your user name of the cluster's single
sign-on:

```sh
oc login https://api.<cluster>:6443                # the cluster that runs Jumpstarter
examples/bin/jmp-login <user name>
jmp get exporters -l type=virtual,device=qemu      # the exporters your leases can reach
```

`jmp-login` needs `oc` logged in, and `jmp` (the activated `venv/`) and
`caib` on `PATH`. It works out the cluster's addresses from `oc`'s server,
then:

1. creates a Jumpstarter client for you in the namespace `auto-jumpstarter`,
   named after your user name (lowercased, other characters turned into `-`,
   at most 63), for the Keycloak user `<user name>`. A client of that name
   that is there already is deleted and made anew;
2. logs `jmp` in to it with the device flow (OAuth 2.0 device authorization):
   it prints a link and a code, which you open and confirm in a browser. The
   client's configuration is kept in
   `~/.config/jumpstarter/clients/<client>.yaml`;
3. logs `caib` in to the build service, replacing `~/.config/caib`.

Run it again when a login has expired.

## The scripts

The scripts live in [bin/](bin/) and are run from the repository's root.
Each prints what it does on stderr and its result, if any, on stdout. They
keep what they make under `build/` (ignored by git): the records of the
pushed images, the OS images and their disks, the devices' seeds and leases.

| Script | What it does |
|---|---|
| `bin/connect local` / `bin/connect openshift <namespace>` | points the examples at a fleet service and writes `build/fleet.env`; `. examples/build/fleet.env` gives your shell `fleetctl` and its credentials |
| `bin/images <version>` | builds the three workload images at a version, pushes them, and records them pinned by digest in `build/images/<version>.json` |
| `bin/os-image <version>` | builds the OS image at a version, with `watchdog` and `ticker` of that version: locally with the image builder, then labels and pushes it; on OpenShift with `caib`. Records it in `build/os/<version>/os.json`. With `QM=off`, the image without QM and without workloads, in `build/os-noqm/<version>/` |
| `bin/release <name> [--os <v>] [--app <app>=<v>] [--signal <app>=<name>=<value>] [--remove <app>]` | creates a release from the one the fleet runs now, changing only what the options name |
| `bin/device start <n>` | starts example device `<n>`: locally boots it in QEMU in the foreground; on OpenShift leases, flashes, powers on and seeds a Jumpstarter device. With `QM=off`, the device `<n>` without QM: VM `example-noqm-<n>`, SSH on port 2231+`<n>` |
| `bin/device run <n> <command>` | runs a command as root on the device's host: over SSH locally, on the serial console on OpenShift. `qmc exec -- <command>` runs one in QM |
| `bin/device did <n>` | prints the device's DID |
| `bin/device console <n>` / `bin/device stop <n>` | on OpenShift: a shell of the device's lease (`j console start` shows its console), and the end of the lease |
| `bin/status` | one line per device and per app: release, change, OS version, and each app's version, unit, health and update |

Two settings of [config.env](config.env) say how the devices pull:

| Setting | What it does |
|---|---|
| `PRIVATE=off` (default) | the devices pull from `REGISTRY` without credentials: the packages are public |
| `PRIVATE=on` with `REGISTRY_URL=https://<registry route host>` | the devices pull through the registry front; `bin/release` first asks `REGISTRY_URL/healthz` and refuses when the front does not answer. Any other value of `PRIVATE` is refused by every script |

The apps a release can install are defined in [apps/](apps/): `tocker`,
an independent app, and `tocker-ondemand`, the same image as a feature on
demand, with a config of its own.

## Scenario 1: A fleet from scratch

**What it shows.** The whole loop, from nothing: build the images, boot two
devices, enroll them, put them in a fleet, and roll out a first release.
It is the repository's generic run-through, with the example devices. The
other scenarios start where it ends.

**How it works.** A new device boots from a disk with a *seed*: the fleet
service's URL, its CA certificate and a one-time enrollment token. Its app
agent asks to enroll with the token; you approve the request, the fleet
service issues the device's certificate, and the device connects to the
broker. A device whose labels match a fleet's selector is a member of the
fleet; a release names an OS image and apps, all pinned by digest; and
setting a fleet's release changes the desired state of each member, which
the members fetch, apply, and report back
([../docs/architecture.md](../docs/architecture.md),
[../docs/desired-state.md](../docs/desired-state.md)).

The release of step 6 names the OS image `os-image` pushed. A device booted
from the disk runs the same content under another digest (the push added
the labels `device.type` and `version`, which change the digest), so it
switches to the pushed image with one reboot: that is the update path the
next scenario uses for a real change.

**1. Start the fleet service and connect the examples to it.**

Locally:

```sh
ADMIN_EMAIL=you@example.com make cloud-up
examples/bin/connect local
```

On OpenShift, once the fleet service is deployed in `<namespace>`:

```sh
examples/bin/connect openshift <namespace>
```

Then, in every shell you run `fleetctl` in:

```sh
. examples/build/fleet.env
fleetctl status            # connected to the broker, no devices yet
```

**2. Build and push the workload images.** Both versions at once: scenario
2 and 3 need version 2, and the builds share their work.

```sh
examples/bin/images 1
examples/bin/images 2
```

Make the packages `ticker`, `tocker` and `watchdog` public now
([Before you start](#before-you-start)): `os-image` pulls two of them in
the next step, in either mode, and with `PRIVATE=off` the devices pull
them too.

**3. Build the OS image of version 1.** It takes `watchdog:1` and
`ticker:1` from the registry.

```sh
examples/bin/os-image 1
```

Make the package `example-os` public (and on OpenShift `example-os-disk`):
the device is flashed from it in either mode, and with `PRIVATE=off` it
pulls its OS updates from it.

**4. Create the device type.** A device can be approved only once its
device type exists. `os_image_repository` is where `os-image` pushes the OS
images; `architecture` is the devices', which is this machine's.

```sh
jq --arg arch "$(uname -m | sed 's/arm64/aarch64/')" \
  '{name: .device_type, os_image_repository: .os_image.repository, architecture: $arch}' \
  examples/build/os/1/os.json | fleetctl device-type create -
```

**5. Start two devices.**

Locally, each in a terminal of its own (Ctrl-A X ends a device):

```sh
examples/bin/device start 1     # SSH on port 2222
examples/bin/device start 2     # in another terminal; SSH on port 2223
```

On OpenShift, one after the other; each returns once its device is seeded:

```sh
examples/bin/device start 1
examples/bin/device start 2
```

**6. Approve the devices, put them in a fleet and roll out version 1.**
Each device asks to enroll within a few minutes of its boot.

```sh
fleetctl enrollment list --state pending

for did in $(fleetctl enrollment list --state pending | jq -r '.items[].did'); do
  fleetctl enrollment approve "$did" --label site=lab
done

echo '{"name": "example", "device_type": "example", "selector": {"site": "lab"}}' \
  | fleetctl fleet create -

examples/bin/release os-1 --os 1
fleetctl fleet set example --release os-1 --wait 1800
```

`--wait` returns once every member has taken the release in; it prints each
device's updates.

**7. Look at the fleet and a device.**

```sh
examples/bin/status
```

```
4f3c…e1  online  release os-1  change 5/5
  os        version 1  update updated  qm running
  app       ticker platform-bound version 1 (baked)  active healthy
…
```

On a device:

```sh
examples/bin/device run 1 'bootc status'                                  # booted: version 1
examples/bin/device run 1 'podman ps'                                     # the host's containers: watchdog
examples/bin/device run 1 'journalctl -u watchdog -n 3 -o cat'            # watchdog 1: qm.service is running
examples/bin/device run 1 'qmc exec -- podman ps'                         # QM's: app-agent and ticker
examples/bin/device run 1 'qmc exec -- journalctl -u ticker -n 3 -o cat'  # ticker 1: started …, ticker: tick
```

Locally you can also log in: `ssh -p 2222 -o StrictHostKeyChecking=no -o
UserKnownHostsFile=/dev/null root@localhost`, password `password`.

## Scenario 2: Update the full OS

**What it shows.** One release changes an app of the host and a container
of QM at once, with a new OS image: `watchdog` and `ticker` go from version
1 to 2. The device switches to the new image with bootc and reboots into
it, checks itself, and goes back to the old image by itself if the check
fails.

**How it works.** The new release names a new OS image digest. The app agent
asks the host agent to stage it; the host agent stages only an image whose
label `device.type` is its own, runs `bootc switch`, and on the app agent's
word reboots into it. After the reboot it checks, for up to 300 s, that QM
runs, that the app agent talks to it, and that every platform-bound app,
`ticker` among them, is healthy. When the check passes the update is
`updated`; when it does not, the host agent runs `bootc rollback` and
reboots into the previous image
([../docs/device.md](../docs/device.md#the-os-update)). Nothing of the old
image is changed in place: the previous image stays as bootc's rollback
image.

**1. Build the OS image of version 2.** It takes `watchdog:2` and
`ticker:2`, which scenario 1 pushed.

```sh
examples/bin/os-image 2
```

**2. Roll it out.** The release keeps the apps of the fleet's release and
changes only the OS image.

```sh
examples/bin/release os-2 --os 2
fleetctl fleet set example --release os-2 --wait 1800
examples/bin/status          # os version 2, update updated; ticker version 2
```

**3. Look at a device.**

```sh
examples/bin/device run 1 'bootc status'                         # booted: version 2; rollback: version 1
examples/bin/device run 1 'journalctl -u watchdog -n 3 -o cat'   # watchdog 2: qm.service is running
examples/bin/device run 1 'qmc exec -- journalctl -u ticker -n 3 -o cat'   # ticker 2: started …
examples/bin/device run 1 'journalctl --list-boots | tail -2'    # one boot more than before
```

To go back, set the fleet's release to `os-1` again: a release never
changes, so it names exactly what the devices ran before, and the devices
switch back to version 1 the same way.

## Scenario 3: Update a container in QM

**What it shows.** One container in QM gets a new image; the rest of the
device is not touched. The app agent restarts that container, and the OS
does not reboot.

**How it works.** An independent app of a release is a container image,
pinned by digest, and its config files. The app agent pulls the image into
QM, writes the app's quadlet unit, starts it, and gives it 120 s to be
active and healthy (the image's `HEALTHCHECK`, here `tocker health`). An
app that is not healthy in time gets its previous revision back, by itself
([../docs/device.md](../docs/device.md#the-apps)). A release whose OS image
is the one the device runs asks nothing of the host agent, so nothing
reboots, and an app whose revision does not change is left alone.

**1. Install `tocker` at version 1.** The release adds the app
[apps/tocker.json](apps/tocker.json) to what the fleet runs, with the image
`tocker:1`.

```sh
examples/bin/release tocker-1 --app tocker=1
fleetctl fleet set example --release tocker-1 --wait 600
examples/bin/status          # app tocker independent version 1 active healthy, update updated
```

**2. Note the boot and the containers.** A container that is restarted is
a new container, with a new id. (Its age says less: the device's clock
jumps once chrony sets it after the boot.)

```sh
examples/bin/device run 1 'cat /proc/sys/kernel/random/boot_id'
examples/bin/device run 1 "podman ps --format '{{.Names}} {{.ID}}'"
examples/bin/device run 1 "qmc exec -- podman ps --format '{{.Names}} {{.ID}} {{.Image}}'"
```

**3. Update `tocker` to version 2.**

```sh
examples/bin/release tocker-2 --app tocker=2
fleetctl fleet set example --release tocker-2 --wait 600
examples/bin/status          # tocker version 2, update updated
```

**4. Look again.** The boot id is the same; `tocker` is a new container,
of the image of version 2; `watchdog`, `ticker` and the app agent are the
containers they were.

```sh
examples/bin/device run 1 'cat /proc/sys/kernel/random/boot_id'
examples/bin/device run 1 "podman ps --format '{{.Names}} {{.ID}}'"
examples/bin/device run 1 "qmc exec -- podman ps --format '{{.Names}} {{.ID}} {{.Image}}'"
examples/bin/device run 1 'qmc exec -- journalctl -u tocker -n 4 -o cat'   # tocker 2: started …
```

## Scenario 4: Feature on demand

**What it shows.** A new container is added to QM of only the devices that
get it, and nothing else on them changes. The fleet's release lists the
feature, but a device installs it only when an operator adds it to the
device (or its fleet), when the device holds an entitlement to it, or,
for a feature with a signal, while the device's signal is on.

**How it works.** A feature is an app of class `feature-on-demand` in the
release. A device's desired state lists it only once the device gets it,
and the app agent then installs it like an independent app and starts it
([../docs/desired-state.md](../docs/desired-state.md#features),
[../docs/device.md](../docs/device.md#features)). The feature here is
[apps/tocker-ondemand.json](apps/tocker-ondemand.json): the `tocker` image
again, under another name and with its own health check port, so it runs
beside a `tocker` of scenario 3.

**1. Offer the feature.** The release adds it to what the fleet runs. The
devices take the release in, and nothing is installed: they only learn that
the feature exists.

```sh
examples/bin/release feature-1 --app tocker-ondemand=1
fleetctl fleet set example --release feature-1 --wait 600
examples/bin/status                                                # no feature
fleetctl device show "$(examples/bin/device did 1)" | jq .desired.available_features
```

**2. Add it to one device.**

```sh
did=$(examples/bin/device did 1)
fleetctl feature add tocker-ondemand --device "$did"
sleep 60; examples/bin/status        # device 1: feature tocker-ondemand active; device 2: none
examples/bin/device run 1 'qmc exec -- journalctl -u tocker-ondemand -n 3 -o cat'
```

The add takes effect at once: the fleet service nudges the device, which
fetches its new desired state. `--prestage` would install a feature with a
signal before its signal turns on.

**3. Take it away again.**

```sh
fleetctl feature remove tocker-ondemand --device "$did"
sleep 60; examples/bin/status        # no feature: its container and unit are gone
```

**4. Optional: a feature that runs on a signal.** The vehicle's own software
tells the device-state service on the host when an accessory is there; the
app agent starts the feature while the signal is on, without a round trip to
the cloud. An entitlement gives the device the feature for a time.

```sh
examples/bin/release feature-2 --app tocker-ondemand=1 --signal tocker-ondemand=trailer=attached
fleetctl fleet set example --release feature-2 --wait 600
fleetctl entitlement grant "$did" tocker-ondemand --until 2030-01-31

examples/bin/device run 1 'device-state set trailer=attached'     # tocker-ondemand starts: active
sleep 30; examples/bin/status
examples/bin/device run 1 'device-state set trailer=detached'     # it stops and stays installed: staged
sleep 30; examples/bin/status
fleetctl entitlement revoke "$did" tocker-ondemand
```

## Scenario 5: A fleet without QM

**What it shows.** Scenario 1 with devices that have no QM partition: the
same enrollment, fleet and first release, for a device type whose host
runs everything. The fleet service does not care: the devices report `qm`
as `absent`, and everything else works as with QM.

**How it works.** The OS image is the repository's image without QM
(`device/manifests/device-noqm.aib.yml`, `make image QM=off`): the host
runs the host agent, the device-state service and the app agent, the
last as a container of the host's Podman in an SELinux domain of its own;
the apps a release installs are the host's containers. It carries no
workload: no `watchdog`, no `ticker`. A device type is built with QM or
without it, so these devices are a device type of their own,
`example-noqm`, in a fleet of their own, `example-noqm`
([../docs/device.md](../docs/device.md#an-image-without-qm)).

Every script takes `QM=off` from the environment and then works on the
devices without QM: their device type, fleet, OS images and disks
(`build/os-noqm/`), and devices (`build/devices-noqm/`, VMs
`example-noqm-<n>` with SSH on ports 2232 and up), apart from those with
QM. Both kinds can run at once. In the shell you run this scenario in:

```sh
export QM=off
```

**1. Start the fleet service and connect**, as in scenario 1, if it does
not run yet.

**2. Build the OS image of version 1.** It needs no workload image.

```sh
examples/bin/os-image 1
```

Make the package `example-noqm-os` public (and on OpenShift
`example-noqm-os-disk`), as in scenario 1: for the flashing in either
mode, and for the device's pulls with `PRIVATE=off`.

**3. Create the device type.**

```sh
jq --arg arch "$(uname -m | sed 's/arm64/aarch64/')" \
  '{name: .device_type, os_image_repository: .os_image.repository, architecture: $arch}' \
  examples/build/os-noqm/1/os.json | fleetctl device-type create -
```

**4. Start two devices**, each in a terminal of its own locally (with
`QM=off` set there too):

```sh
examples/bin/device start 1     # SSH on port 2232
examples/bin/device start 2     # SSH on port 2233
```

**5. Approve the devices, put them in a fleet and roll out version 1.**

```sh
for did in $(fleetctl enrollment list --state pending | jq -r '.items[] | select(.device_type == "example-noqm") | .did'); do
  fleetctl enrollment approve "$did" --label site=lab-noqm
done

echo '{"name": "example-noqm", "device_type": "example-noqm", "selector": {"site": "lab-noqm"}}' \
  | fleetctl fleet create -

examples/bin/release noqm-1 --os 1
fleetctl fleet set example-noqm --release noqm-1 --wait 1800
```

**6. Look at the fleet and a device.**

```sh
examples/bin/status
```

```
9c41…07  online  release noqm-1  change 3/3
  os        version 1  update updated  qm absent
  app       app-agent platform-bound version … (baked)  active none
…
```

```sh
examples/bin/device run 1 'podman ps'                          # the host's containers: app-agent
examples/bin/device run 1 'ps -eZ | grep app-agent'            # its domain: fleet_app_agent_t
examples/bin/device run 1 'journalctl -u app-agent -n 5 -o cat'
```

From here, a release can install `tocker` on them as in scenario 3
(`examples/bin/release noqm-2 --app tocker=1`, with `bin/images 1` built):
it runs as a container of the host.

## Private packages

With a registry front the devices need no public packages: they pull
every image through the front, which checks each device's certificate and
pulls from ghcr.io with a token only it holds
([../docs/registry.md](../docs/registry.md)). The examples run that way
with `PRIVATE=on`.

It needs the fleet service **on OpenShift**, deployed with its registry
front, and a certificate at the front's registry Route that the devices
trust without being told: a publicly trusted one, as the cluster's router
has when its default certificate is. A local fleet service
(`examples/bin/connect local`) has no front, and its examples stay
`PRIVATE=off`.

Private mode covers what **devices** pull: app images, feature images and
OS updates. `examples/bin/os-image` and `examples/bin/device` pull from
ghcr.io themselves, when they build an OS image and when they flash a
device, and the scripts give them no login. So the order is:

1. Build and flash while the packages are public: scenario 1 up to the
   devices being enrolled (and `bin/images`, `bin/os-image` for every
   version you will use).
2. Make the packages private in their settings on GitHub.
3. Give the front a token that may read them: the Secret
   `fleetreg-upstream`, as
   [../docs/registry.md](../docs/registry.md) describes, with a token for
   `ghcr.io` that has `read:packages`.
4. Switch the examples over, and go on with the releases and updates of
   the scenarios:

   ```sh
   export PRIVATE=on REGISTRY_URL=https://<registry route host>
   examples/bin/release example-2 --os 2
   ```

`bin/release` refuses with `PRIVATE=on` when `REGISTRY_URL` is not set or
the front does not answer `GET $REGISTRY_URL/healthz` with 200 inside
10 s: a release made then would name images no device could pull. What the
devices are given is the same release either way; the fleet service
rewrites each reference for the front when it hands a device its desired
state.

## Tearing down

Locally: end each device with Ctrl-A X in its terminal, then `make
cloud-down` stops the fleet service and keeps its state. `make clean` at
the repository's root deletes the devices (`.vms/`), the fleet service's
state and the images Podman holds; `make -C examples clean` deletes
`examples/build/`.

On OpenShift: end each device's lease, then delete the examples' state:

```sh
examples/bin/device stop 1
examples/bin/device stop 2
make -C examples clean
```

The fleet service keeps its device type, releases, fleet and devices; a
device whose lease ended stays in it as `offline` until you delete it
(`fleetctl device delete <did> --confirm`). What was pushed stays in the
registry.

## When something does not work

| Symptom | What to check |
|---|---|
| `images` or `os-image` cannot push | the Podman login to `REGISTRY` and its right to push to `NAMESPACE` |
| `os-image` fails pulling `watchdog` or `ticker`, or a device cannot pull `tocker` | the package is still private: make it public. `os-image` and the flashing of a device need that in either mode; a device's pulls need it with `PRIVATE=off` |
| `release` refuses with `PRIVATE=on needs …` | `REGISTRY_URL` is the `https://` address of the front's registry Route, and `curl $REGISTRY_URL/healthz` answers 200: the front runs once its two Secrets exist ([../docs/registry.md](../docs/registry.md)) |
| with `PRIVATE=on` an app or OS update ends `failed`, `registry-…` | the front refused the device a credential: `registry-not-enrolled` for a device the fleet does not know, `registry-expired` or `registry-untrusted` for its certificate |
| a local `os-image` fails in osbuild with `Unknown pipeline '…'` | a failure of the image builder's cache, seen once: run `os-image` again |
| no enrollment request appears | locally the device's console; on OpenShift `examples/bin/device run <n> 'qmc exec -- journalctl -u app-agent -o cat -n 20'`: `fleet-service-unreachable` means the device does not reach the fleet service's route |
| an OS update ends `failed`, `pull-failed` | the device reaches the registry and, with `PRIVATE=off`, the package is public; with `PRIVATE=on` the front's log says what it refused or could not get upstream; `journalctl -u host-agent` on the device |
| an OS update ends `rolled-back` | `failed_checks` in `fleetctl device show`: `app-unhealthy:ticker` means `ticker` was not healthy after the reboot |
| an app does not start on a device without QM | `examples/bin/device run <n> 'journalctl -u app-agent -o cat'`: `Access denied` from `systemctl`, or `Permission denied`, is SELinux; its other denials are in `journalctl \| grep 'avc:  denied'` (the device has no audit daemon) |
| an app ends `rolled-back` or `failed`, `health-check-failed` | `qmc exec -- journalctl -u <app>` on the device |
| `device run` on OpenShift hangs | another session holds the device's console: end `j console start` |

[../docs/device.md](../docs/device.md#logging-in-and-troubleshooting) has
more on reading a device.

## Developing the workloads

The workloads are a Cargo workspace of their own, apart from the device's
programs at the repository's root, so that neither builds the other:

```sh
make -C examples check     # cargo fmt --check, clippy -D warnings and the tests
```

`crates/ticker` is the engine of `ticker` and `tocker` (a library and the
`ticker` program); `crates/tocker` runs it with its own name and defaults;
`crates/watchdog` is the host's workload; `crates/proctest` is what their
tests share. `containers/Containerfile` builds any of the three images:
`bin/images` gives it `PROGRAM` and `VERSION`. The OS image's units are in
`os/units/`, and `bin/os-image` adds them, with the two images, to the
device's own manifest, `device/manifests/device.aib.yml`, so the example
image follows every change of the device image.
