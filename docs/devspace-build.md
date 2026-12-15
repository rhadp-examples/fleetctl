# Building the device image on the cluster with caib

`make image DEVICE_TYPE=<type>` builds the device image on the machine it
runs on, with rootful Podman and the image builder in a container, and runs
nowhere inside a container ([device.md](device.md#the-device-image)).
`make device-image DEVICE_TYPE=<type>` has the cluster's build service, the
automotive-dev-operator, build the same image from the same manifest
through its CLI `caib`, and push the OS image and its disk to a registry.
It builds no program and no container image itself, so it runs from an
OpenShift Dev Spaces workspace (a DevSpace) as well as from any other
machine with `caib`
([ADR 32](adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)).

The steps it runs follow below as commands to run by hand, which show which
step fails. They follow the recipe of `device-image` in the `Makefile`.
Where a step fails on a cluster, the step and what it printed belong here.

## `make device-image`

After the setup of [Setting up](#setting-up), in a checkout of the
repository:

```sh
make device-image DEVICE_TYPE=demo-a                   # HOST_METRICS=on|off, default off; NAMESPACE, TAG
```

It checks its variables and logins, copies the host's programs into
`device/build/` as `make image` does, has `caib` build the OS image and its
disk and push both, then pulls the OS image, labels it with its device type
and version, and pushes it again. What the tools print goes to stderr;
stdout is one JSON object, on one line:

```json
{"device_type": "demo-a", "os_image": {"repository": "ghcr.io/rhadp-examples/demo-a-os", "digest": "sha256:<64 hex>"}, "disk": "ghcr.io/rhadp-examples/demo-a-os-disk:<tag>"}
```

`os_image.digest` is the labelled image's, the one a device type's
`os_image_repository` and a release's `os_image_digest` name
([The images a release names](device.md#the-images-a-release-names)).

| Variable | Default | Meaning |
|---|---|---|
| `DEVICE_TYPE` | none, required | A name of the catalog, as for `make image`. |
| `NAMESPACE` | `rhadp-examples` | The registry's namespace; an empty one is refused. |
| `REGISTRY` | `ghcr.io` | The registry. |
| `TAG` | the short commit id | The tag of the OS image and of its disk, and the OS image's label `version`. |
| `HOST_METRICS` | `off` | `on` builds from `device/manifests/device-host-metrics.aib.yml`, the host with Performance Co-Pilot, as `make image HOST_METRICS=on` does. |
| `HOST_PROGRAMS_IMAGE` | `ghcr.io/rhadp/host-programs:latest` | The image the host's programs are copied out of. |
| `PULL` | `newer` | What Podman does about `HOST_PROGRAMS_IMAGE`: `newer` pulls it when the registry holds a newer one, `never` takes the one in Podman's storage. |
| `AUTH_FILE` | see below | The file of the registry's login. |
| `AIB_IMAGE` | `quay.io/centos-sig-automotive/automotive-image-builder:1.3.8` | The image builder caib runs, the one `make image` runs too. |
| `DISTRO` | `autosd` | The distro caib builds for, the one `make image` builds for too. |

One file of the registry's login serves the whole build: `AUTH_FILE` when
set, else `REGISTRY_AUTH_FILE` when set, else
`$XDG_RUNTIME_DIR/containers/auth.json` or
`~/.config/containers/auth.json`, whichever exists first. Podman's login
check, its pull and its push are given it with `--authfile`, and `caib`
with `--registry-auth-file`: Podman on its own may read only the file of
its runtime directory, and miss a login under HOME. `caib`'s build is named
`fleet-<type>-<tag>-<UTC time>`, so the same commit can be built again.

The image is built for the architecture of the machine that runs `make`:
`arm64` on an `aarch64` machine, `amd64` otherwise. Unlike `make image` it
builds inside a container, as a DevSpace is one: it needs a Podman that can
create a container and build and push an image, not a rootful one, because
the image builder runs on the cluster.

Before anything is built it refuses, in this order:

| Refusal | stderr |
|---|---|
| an empty `NAMESPACE` | `NAMESPACE is not set: ...` |
| a `TAG` a registry does not take: 1 to 128 of `A-Z`, `a-z`, `0-9`, `_`, `.` and `-`, not starting with `.` or `-` | `TAG "<tag>" is no tag a registry takes: ...` |
| no `caib` on `PATH` | `caib is not on PATH: ...` |
| no login of Podman to `REGISTRY` in the auth file | `Podman holds no login to <registry> in <auth file>: ...` |
| a `DEVICE_TYPE`, a `HOST_METRICS` or a Podman that `make image` refuses | the same messages as there ([The device image](device.md#the-device-image)) |

The login is asked of `podman login --get-login`, which says that Podman
holds one, not that it may push: a token without the right to push still
fails at the first push, with what `caib` or Podman printed. A failed build
of the cluster ends with what `caib` printed, and the OS image is neither
pulled nor labelled. `make` exits 2 for any of these, and stdout is empty.

## What differs from `make image`

- **The manifest is the same.** Both take QM's image of the QM agent from
  `ghcr.io/rhadp/qm-agent:latest` and name it
  `localhost/fleet-qm-agent:latest` in the image, which the quadlet
  `device/units/qm-agent.container` names, so the build on the cluster pulls
  it from the registry as a local build does.
- **The files of the manifest are uploaded.** `caib` uploads every file a
  `source_path` of `content.add_files` or `qm.content.add_files` names, the
  host's programs under `device/build/` and the units under `device/units/`
  included.
- **The OS image is pushed, not kept.** It is pushed to the registry as
  `<registry>/<namespace>/<type>-os:<tag>`, and the disk as an OCI artifact
  beside it, `<registry>/<namespace>/<type>-os-disk:<tag>`; `make image`
  keeps the container image as `localhost/fleet-device-<type>:latest` and
  writes the disk to `images/<type>-<arch>.qcow2`.
- **The labels are a step of their own.** `caib` sets no label, so the
  Makefile adds `device.type=<type>` and `version=<tag>` to the pushed OS
  image and pushes it again. `make image` puts `device.type=<type>` alone
  on the image it keeps.
- **The image builder is the same.** Both build with `AIB_IMAGE` for
  `DISTRO`: `caib` is given them as `--aib-image` and `--distro`, `make
  image` runs that image for that distro. Two builder versions can build
  different boot layouts, which bootc does not switch between, so a device
  of `make image` could not take an OS image of another version
  ([ADR 33](adr/33-build-every-device-image-with-one-pinned-image-builder.md)).

## Prerequisites

- `caib` on `PATH`, and a login of it to the build API of the
  automotive-dev-operator on the cluster.
- Podman, rootless or rootful, and network access to `ghcr.io/rhadp`, where
  GitHub Actions pushes the image of the host's programs
  ([ADR 31](adr/31-build-the-container-images-in-github-actions-from-containers.md)).
- A login to the registry that may push to its namespace, for ghcr.io a
  classic personal access token with `write:packages`. The devices pull the
  OS image from there: packages the build or the devices cannot pull
  without credentials have to be public.
- In a DevSpace: one from this repository's `.devfile.yaml`, whose image
  (`ghcr.io/rhadp-examples/rhas-starter`) holds Podman, `oc` and `caib`,
  with container builds allowed in Dev Spaces. The devfile gives Podman's
  storage an ephemeral volume of its own, 30Gi on the node's disk: with Dev
  Spaces' `per-user` PVC strategy every persistent volume of a workspace
  shares one PVC (10Gi here) with the sources, and the OS image the label
  step pulls does not fit beside them. The images are gone when the
  workspace restarts.

## Setting up

Once per machine or DevSpace:

```sh
uname -m                                   # aarch64 builds the devices' arm64 image
podman info >/dev/null && echo "podman ok"
jmp-login                                  # or: caib login <build API URL>; writes ~/.config/caib/cli.json
podman login ghcr.io --authfile ~/.config/containers/auth.json
```

A plain `podman login` keeps the login in `$XDG_RUNTIME_DIR`, which a
restarted DevSpace loses; `--authfile ~/.config/containers/auth.json`
keeps it under HOME.

For the steps by hand, in every shell they run in:

```sh
DEVICE_TYPE=demo-a
REG=ghcr.io/rhadp-examples
TAG=$(git rev-parse --short HEAD)
AUTH=~/.config/containers/auth.json
ARCH=arm64                                 # amd64 on an x86_64 machine
```

`DEVICE_TYPE` is a name of the catalog, as for `make image`; `REG` is the
registry and namespace `make device-image` pushes to by default.

## 1. Copy out the host's programs

The manifest adds the host's programs from `device/build/`, and two files
that carry what the manifest cannot read as a variable: the device type and
whether the host records metrics. `make device-build DEVICE_TYPE=...` does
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
```

`off` is `HOST_METRICS=off`, which builds from
`device/manifests/device.aib.yml`; with `on`, the file says `on` and the
next step builds from `device/manifests/device-host-metrics.aib.yml`.

## 2. Build the OS image and its disk

```sh
caib image build device/manifests/device.aib.yml \
  --name fleet-$DEVICE_TYPE-$TAG-$(date -u +%Y%m%d%H%M%S) \
  --target qemu --arch $ARCH --distro autosd \
  --push $REG/$DEVICE_TYPE-os:$TAG \
  --disk --format qcow2 --push-disk $REG/$DEVICE_TYPE-os-disk:$TAG \
  --registry-auth-file $AUTH \
  --follow
```

`--target qemu` is the target of `make image`. The build's name has to be
unique, which the time makes it. `-o images/$DEVICE_TYPE-aarch64.qcow2`
also downloads the disk, to the path `make image` writes.

## 3. Label the OS image

```sh
podman pull --authfile $AUTH $REG/$DEVICE_TYPE-os:$TAG
printf 'FROM %s\n' $REG/$DEVICE_TYPE-os:$TAG \
  | podman build --pull=never --label device.type=$DEVICE_TYPE --label version=$TAG \
      --tag $REG/$DEVICE_TYPE-os:$TAG - \
  && podman push --authfile $AUTH --digestfile device/build/os-image-digest $REG/$DEVICE_TYPE-os:$TAG
cat device/build/os-image-digest
```

The Containerfile comes on stdin without a context, as in the Makefile, so
the build changes nothing in the image but its labels. The digest is the
one the JSON object names.

A disk booted as it is does not need the labels: the device reads its type
from `/usr/lib/fleet/device-type`. An OS image a release names does: the
host agent checks `device.type` before it stages an update
([ADR 20](adr/20-update-the-os-image-through-the-host-agents-own-checks-and-state.md)).
The labels change the image's digest, and the disk stays built from the
image without them.

## When a step fails

| Symptom | Cause |
|---|---|
| `podman info` fails, or `podman create` or `podman build` cannot create a user namespace | container builds are not allowed in Dev Spaces |
| `no space left on device` while an image is pulled or committed | Podman's storage is on the workspace's PVC: the workspace was started from a devfile without the volume `container-storage`; `podman info --format '{{.Store.GraphRoot}}'` and `df -h` on it show where it is |
| `Podman holds no login to ...` | none of the auth files holds a login to the registry (the message names the file it read); a plain `podman login` keeps it in `$XDG_RUNTIME_DIR`, which a restarted DevSpace loses: log in with `--authfile ~/.config/containers/auth.json` |
| a push fails after `Requesting bearer token: ... 403 Forbidden` | the login may not push to the namespace: for ghcr.io a classic personal access token with `write:packages`, authorized for the organization's SSO where it has one (fine-grained tokens do not work with ghcr.io) |
| `podman create` cannot pull `ghcr.io/rhadp/host-programs` | no network access to the registry, or no image for the machine's architecture; `PULL=never` with an image built by hand from `containers/host-programs/Containerfile` and named `HOST_PROGRAMS_IMAGE` builds without it |
| the image is `amd64` | the machine runs on `x86_64`, as a DevSpace on an `amd64` node does; the devices are `arm64` |
| `caib` cannot reach or authenticate to the build API | no `caib login` (`jmp-login`), or an expired token |
| the build fails pulling `ghcr.io/rhadp/qm-agent` | the package is private: make it public, or check the auth file `--registry-auth-file` names |
| QM's unit fails on the device with an image not found | the image's `name` in the manifest is not `localhost/fleet-qm-agent:latest`, the name `qm-agent.container` names |
