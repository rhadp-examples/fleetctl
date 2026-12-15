# Building the device OS image on the cluster with caib

This guide is for you if you produce the OS image that a release rolls out
to devices. `make device-image` has the cluster's build service, the
automotive-dev-operator, build the device's OS image through its CLI
`caib`, and pushes the OS image and a bootable disk to a registry. Because
the heavy lifting happens on the cluster, you can run it from an OpenShift
Dev Spaces workspace (a DevSpace) as well as from any machine with `caib`
and Podman. For where the OS image fits in an update, see
[architecture.md](architecture.md) and
[device.md](device.md#the-images-a-release-names).

## Contents

- [Two builds, one image builder](#two-builds-one-image-builder): why
  there is `make image` and `make device-image`, and what they share.
- [Prerequisites](#prerequisites): `caib`, Podman, a registry login, and a
  DevSpace if you use one.
- [Setting up](#setting-up): the one-time logins.
- [Running `make device-image`](#running-make-device-image): the command,
  its output, its variables and its refusals.
- [The steps by hand](#the-steps-by-hand): the same build as three
  commands, to find out which step fails.
- [When a step fails](#when-a-step-fails): symptoms and their causes.

## Two builds, one image builder

The repository builds the device image in two ways, for two purposes:

| | `make image` | `make device-image` |
|---|---|---|
| Purpose | A bootable disk for a device in QEMU on your machine ([device.md](device.md#the-device-image)) | The OS image a release names, which enrolled devices update to |
| Where it builds | Locally, with the image builder in a privileged container | On the cluster, through `caib` |
| Needs | Rootful Podman, not inside a container | Any Podman that can build and push, `caib` and a cluster login |
| Result | `localhost/fleet-device-<type>:latest` in Podman's storage, and the disk `images/<type>-<arch>.qcow2` | `<registry>/<namespace>/<type>-os:<tag>` and the disk `<registry>/<namespace>/<type>-os-disk:<tag>`, pushed |
| Labels | `device.type=<type>` | `device.type=<type>`, `org.opencontainers.image.version=<tag>` and `version=<tag>` |

Both build from the same manifest (`device/manifests/device.aib.yml`, or
`device-host-metrics.aib.yml` with `HOST_METRICS=on`) and with the same
image builder: the Makefile variables `AIB_IMAGE`
(`quay.io/centos-sig-automotive/automotive-image-builder:1.3.8`) and
`DISTRO` (`autosd`). That is not a detail. Two versions of the image
builder can produce different boot layouts, and bootc does not switch a
device from one layout to the other. A device booted from a `make image`
disk can only take an OS image of `make device-image` when both came from
the same builder. If you change `AIB_IMAGE`, you change it for both builds,
and devices built with the earlier builder need to be built again
([ADR 33](adr/33-build-every-device-image-with-one-pinned-image-builder.md)).

Neither build compiles a program or builds a container. The device
programs come from the images GitHub Actions builds: the host's programs
are copied out of `ghcr.io/rhadp/host-programs`, and the manifest pulls the
app agent from `ghcr.io/rhadp/app-agent:latest` and names it
`localhost/fleet-app-agent:latest` in the image, the name its unit
`device/units/app-agent.container` runs
([ADR 32](adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)).

```mermaid
sequenceDiagram
    actor You
    participant Make as make device-image
    participant Podman
    participant Caib as caib / build service
    participant Reg as Registry
    You->>Make: DEVICE_TYPE=demo-a
    Make->>Make: check NAMESPACE, TAG, caib, registry login
    Make->>Podman: copy host programs out of host-programs image
    Make->>Caib: image build (manifest, files, AIB_IMAGE, DISTRO)
    Caib->>Reg: push <type>-os:<tag> and <type>-os-disk:<tag>
    Make->>Podman: pull <type>-os:<tag>
    Make->>Podman: add labels device.type and version
    Podman->>Reg: push labelled OS image, record digest
    Make-->>You: JSON on stdout (repository, digest, disk)
```

## Prerequisites

- `caib` on `PATH`, logged in to the build API of the
  automotive-dev-operator on the cluster.
- Podman, rootless or rootful, with network access to `ghcr.io/rhadp`,
  where GitHub Actions pushes the image of the host's programs
  ([ADR 31](adr/31-build-the-container-images-in-github-actions-from-containers.md)).
- A Podman login to the registry that may push to its namespace. For
  ghcr.io that is a classic personal access token with `write:packages`.
  The build and the devices pull from there, so packages they cannot pull
  without credentials must be public.
- In a DevSpace: one started from this repository's `.devfile.yaml`, with
  container builds allowed in Dev Spaces. Its image
  (`ghcr.io/rhadp-examples/rhas-starter`) holds Podman, `oc` and `caib`. The
  devfile gives Podman's storage its own ephemeral 30Gi volume on the node's
  disk, because with Dev Spaces' `per-user` PVC strategy every persistent
  volume shares one PVC (10Gi here) with the sources, and the OS image that
  the label step pulls does not fit there. The images are gone when the
  workspace restarts.

## Setting up

Once per machine or DevSpace:

```sh
uname -m                                   # aarch64 builds the devices' arm64 image
podman info >/dev/null && echo "podman ok"
jmp-login                                  # or: caib login <build API URL>; writes ~/.config/caib/cli.json
podman login ghcr.io --authfile ~/.config/containers/auth.json
```

Log in with `--authfile ~/.config/containers/auth.json`. A plain `podman
login` keeps the login in `$XDG_RUNTIME_DIR`, which a restarted DevSpace
loses.

The image is built for the architecture of the machine that runs `make`:
`arm64` on an `aarch64` machine, `amd64` otherwise. The devices are
`arm64`, so build on an `aarch64` machine or DevSpace.

## Running `make device-image`

In a checkout of the repository:

```sh
make device-image DEVICE_TYPE=demo-a                   # HOST_METRICS=on|off, default off; NAMESPACE, TAG
```

What the tools print goes to stderr. Stdout is one JSON object on one line:

```json
{"device_type": "demo-a", "os_image": {"repository": "ghcr.io/rhadp-examples/demo-a-os", "digest": "sha256:<64 hex>"}, "disk": "ghcr.io/rhadp-examples/demo-a-os-disk:<tag>"}
```

`os_image.repository` is what a device type's `os_image_repository` names,
and `os_image.digest` is what a release's `os_image_digest` names
([device.md](device.md#the-images-a-release-names)). The digest is that of
the labelled image, not the one `caib` pushed.

**Why the labels.** `caib` sets no labels, so the Makefile pulls the OS
image, adds `device.type=<type>`, `org.opencontainers.image.version=<tag>`
and `version=<tag>`, and pushes it again. The host agent checks
`device.type` before it stages an update
([ADR 20](adr/20-update-the-os-image-through-the-host-agents-own-checks-and-state.md)),
and reports the booted image's version as bootc does, from
`org.opencontainers.image.version`, which the image builder sets to
`unversioned`.
A disk booted as it is does not need the labels: the device reads its type
from `/usr/lib/fleet/device-type`. Adding labels changes the image's digest;
the disk stays built from the image without them.

### Variables

| Variable | Default | Meaning |
|---|---|---|
| `DEVICE_TYPE` | none, required | A device type of the catalog, as for `make image`. |
| `NAMESPACE` | `rhadp-examples` | The registry namespace to push to. Empty is refused. |
| `REGISTRY` | `ghcr.io` | The registry to push to. |
| `TAG` | the short commit id | The tag of the OS image and its disk, and the OS image's version: its labels `org.opencontainers.image.version` and `version`. |
| `HOST_METRICS` | `off` | `on` builds the host with Performance Co-Pilot, from `device/manifests/device-host-metrics.aib.yml`, as `make image HOST_METRICS=on` does. |
| `HOST_PROGRAMS_IMAGE` | `ghcr.io/rhadp/host-programs:latest` | The image the host's programs are copied out of. |
| `QM` | `on` | `off` builds the image without QM, from `device/manifests/device-noqm.aib.yml`, as `make image QM=off` does. |
| `SELINUX` | `enforcing` | SELinux's mode on the device, as for `make image`: `enforcing` or `permissive`. |
| `FLEET_RPMS_IMAGE` | `ghcr.io/rhadp/fleet-rpms:latest` | The RPM repository in an image that the device's own RPMs, `fleet-selinux`, come from. caib is given it pinned by the digest Podman pulled, as `--extra-repo oci:<image>@<digest>`; the cluster pulls it, so it has to be public. `FLEET_RPMS=build`, which `make image` takes, is refused. |
| `PULL` | `newer` | `newer` pulls `HOST_PROGRAMS_IMAGE` when the registry has a newer one; `never` uses the one in Podman's storage. |
| `AUTH_FILE` | see below | The file holding the registry login. |
| `AIB_IMAGE` | `quay.io/centos-sig-automotive/automotive-image-builder:1.3.8` | The image builder; shared with `make image`. |
| `DISTRO` | `autosd` | The distro to build for; shared with `make image`. |

One login file serves the whole build: `AUTH_FILE` when set, else
`REGISTRY_AUTH_FILE`, else the first of
`$XDG_RUNTIME_DIR/containers/auth.json` and
`~/.config/containers/auth.json` that exists. Podman's login check, pull and
push get it with `--authfile`, and `caib` gets it with
`--registry-auth-file`. Naming it explicitly matters: Podman on its own may
read only the file in its runtime directory and miss a login under HOME.

The cluster build is named `fleet-<type>-<tag>-<UTC time>` (lowercased, at
most 48 characters before the time), so you can build the same commit again.

### Refusals

Before anything is built, it refuses, in this order:

| Refusal | Message on stderr |
|---|---|
| An empty `NAMESPACE` | `NAMESPACE is not set: ...` |
| A `TAG` a registry does not take: 1 to 128 of `A-Z`, `a-z`, `0-9`, `_`, `.` and `-`, not starting with `.` or `-` | `TAG "<tag>" is no tag a registry takes: ...` |
| No `caib` on `PATH` | `caib is not on PATH: ...` |
| No Podman login to `REGISTRY` in the login file | `Podman holds no login to <registry> in <auth file>: ...` |
| `FLEET_RPMS=build` | `FLEET_RPMS=build makes an image the cluster cannot pull: ...` |
| A missing or unusable `DEVICE_TYPE`, a `HOST_METRICS` other than `on` or `off`, a `SELINUX` other than `enforcing` or `permissive`, no `podman` on `PATH`, or a `FLEET_RPMS_IMAGE` that cannot be pulled or holds no RPM repository | the same messages as `make image` ([device.md](device.md#the-device-image)) |

The login check asks `podman login --get-login`, which only says that a
login exists, not that it may push. A token without push rights still fails
at the first push, with what `caib` or Podman printed. A failed cluster
build ends with what `caib` printed, and the OS image is neither pulled nor
labelled. In every one of these cases `make` exits 2 and stdout is empty.

## The steps by hand

These commands do what the `device-image` recipe in the `Makefile` does,
one step at a time, so you can see which step fails. When a step fails on a
cluster in a way this guide does not cover, add the step and what it
printed to [When a step fails](#when-a-step-fails).

Set these in every shell you run the steps in:

```sh
DEVICE_TYPE=demo-a
REG=ghcr.io/rhadp-examples
TAG=$(git rev-parse --short HEAD)
AUTH=~/.config/containers/auth.json
ARCH=arm64                                 # amd64 on an x86_64 machine
AIB_IMAGE=quay.io/centos-sig-automotive/automotive-image-builder:1.3.8
```

`REG` is the registry and namespace `make device-image` pushes to by
default.

### 1. Copy out the host's programs

The manifest adds the host's programs from `device/build/`, plus three
files carrying what the manifest cannot take as a variable: the device
type, whether the host records metrics, and whether the image has QM. `make device-build DEVICE_TYPE=...` does
this step alone; by hand:

```sh
mkdir -p device/build
id=$(podman create --pull=newer --platform linux/$ARCH ghcr.io/rhadp/host-programs:latest /usr/bin/host-agent)
for p in device-state host-agent metrics-keeper; do
  podman cp $id:/usr/bin/$p device/build/$p
done
podman rm $id
echo $DEVICE_TYPE > device/build/device-type
echo off > device/build/host-metrics
echo on > device/build/qm
podman pull ghcr.io/rhadp/fleet-rpms:latest
RPMS=ghcr.io/rhadp/fleet-rpms:latest@$(podman image inspect --format '{{.Digest}}' ghcr.io/rhadp/fleet-rpms:latest)
```

`off` matches `HOST_METRICS=off` and the manifest
`device/manifests/device.aib.yml`. For `on`, write `on` and use
`device/manifests/device-host-metrics.aib.yml` in the next step. For an
image without QM, write `off` to `device/build/qm` too, and use
`device/manifests/device-noqm.aib.yml` with `--define
pregenerate_quadlets=false` in the next step.

### 2. Build the OS image and its disk

```sh
caib image build device/manifests/device.aib.yml \
  --name fleet-$DEVICE_TYPE-$TAG-$(date -u +%Y%m%d%H%M%S) \
  --target qemu --arch $ARCH --distro autosd --aib-image $AIB_IMAGE \
  --extra-repo oci:$RPMS --define selinux_mode=enforcing \
  --push $REG/$DEVICE_TYPE-os:$TAG \
  --disk --format qcow2 --push-disk $REG/$DEVICE_TYPE-os-disk:$TAG \
  --registry-auth-file $AUTH \
  --follow
```

`caib` uploads every file that a `source_path` of the manifest names, the
host's programs under `device/build/` and the units under `device/units/`
included. `--extra-repo` gives the build the repository that `fleet-selinux`,
which the manifest lists, is installed from, and `--define` sets SELinux's
mode, which the manifest does not ([ADR
38](adr/38-make-qm-images-enforcing-with-a-policy-module-of-the-fleet.md)).
`--target qemu` is the target `make image` builds too. The build's
name must be unique, which the timestamp ensures. Adding
`-o images/$DEVICE_TYPE-aarch64.qcow2` also downloads the disk, to the path
`make image` writes.

### 3. Label the OS image

```sh
podman pull --authfile $AUTH $REG/$DEVICE_TYPE-os:$TAG
printf 'FROM %s\n' $REG/$DEVICE_TYPE-os:$TAG \
  | podman build --pull=never --label device.type=$DEVICE_TYPE --label version=$TAG \
      --label org.opencontainers.image.version=$TAG \
      --tag $REG/$DEVICE_TYPE-os:$TAG - \
  && podman push --authfile $AUTH --digestfile device/build/os-image-digest $REG/$DEVICE_TYPE-os:$TAG
cat device/build/os-image-digest
```

The Containerfile comes on stdin without a context, so the build changes
nothing in the image but its labels. The digest it prints is the one the
JSON output names.

## When a step fails

| Symptom | Cause and fix |
|---|---|
| `podman info` fails, or `podman create` or `podman build` cannot create a user namespace | Container builds are not allowed in Dev Spaces. |
| `no space left on device` while an image is pulled or committed | Podman's storage is on the workspace's PVC: the workspace was started from a devfile without the volume `container-storage`. `podman info --format '{{.Store.GraphRoot}}'` and `df -h` on that path show where it is. |
| `Podman holds no login to ...` | None of the login files holds a login to the registry (the message names the file it read). A plain `podman login` keeps it in `$XDG_RUNTIME_DIR`, which a restarted DevSpace loses: log in with `--authfile ~/.config/containers/auth.json`. |
| A push fails after `Requesting bearer token: ... 403 Forbidden` | The login may not push to the namespace. For ghcr.io use a classic personal access token with `write:packages`, authorized for the organization's SSO where it has one; fine-grained tokens do not work with ghcr.io. |
| `podman create` cannot pull `ghcr.io/rhadp/host-programs` | No network access to the registry, or no image for the machine's architecture. Build the image yourself from `containers/host-programs/Containerfile`, name it in `HOST_PROGRAMS_IMAGE`, and set `PULL=never`. |
| The image is `amd64` | The machine runs on `x86_64`, as a DevSpace on an `amd64` node does; the devices are `arm64`. |
| `caib` cannot reach or authenticate to the build API | No `caib login` (`jmp-login`), or an expired token. |
| The build fails pulling `ghcr.io/rhadp/app-agent` | The package is private: make it public, or check the login file `--registry-auth-file` names. |
| QM's unit fails on the device with an image not found | The image's `name` in the manifest is not `localhost/fleet-app-agent:latest`, the name `app-agent.container` runs. |
