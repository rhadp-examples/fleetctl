# Building the device image on OpenShift from a DevSpace

`make image DEVICE_TYPE=<type>` builds the device image on the machine it
runs on, with rootful Podman and the image builder in a container
([device.md](device.md#the-device-image)). On OpenShift the same image is
built from an OpenShift Dev Spaces workspace (a DevSpace): the DevSpace
builds the device programs and the images of QM's apps with its own Podman,
and the cluster's build service, the automotive-dev-operator, builds the OS
image and its disk from the device's manifest, through its CLI `caib`.

This document is the sequence of commands that does by hand what
`make image` does, until the steps are settled enough for a make target.
They follow `internal/devkit/image.go` step by step and the Tekton tasks of
the `rhas-bootc` repository (`.tekton/tasks/aib-build.yaml`). They have not
yet been run end to end: where they fail, the step that failed and what it
printed belong here.

## What differs from `make image`

- **QM's images come from a registry.** The manifest
  (`device/manifests/device.aib.yml`) takes `localhost/fleet-ticker` and
  `localhost/fleet-qm-agent` from the local Podman's storage
  (`containers-transport: containers-storage`). The build on the cluster
  cannot read the DevSpace's storage, so the two images are pushed to the
  registry and built from a copy of the manifest that pulls them from
  there. Their names in the image stay `localhost/fleet-ticker:latest` and
  `localhost/fleet-qm-agent:latest`, which the quadlets
  `device/units/ticker.container` and `qm-agent.container` name.
- **The files of the manifest are uploaded.** `caib` uploads every file a
  `source_path` of `content.add_files` or `qm.content.add_files` names, the
  host's programs under `device/build/` and the units under `device/units/`
  included.
- **The OS image is pushed, not kept.** It is pushed to the registry as
  `<registry>/<namespace>/fleet-device-<type>:<commit>`, and the disk as an
  OCI artifact beside it; `make image` keeps the container image as
  `localhost/fleet-device-<type>:latest` and writes the disk to
  `images/<type>-<arch>.qcow2`.
- **The label is a step of its own.** devkit puts the label
  `device.type=<type>` on the container image after the build; `caib` sets
  no label, so step 6 adds it.
- **The image builder differs.** `caib` runs the automotive-image-builder
  version the build service names (1.3.x by default, `--aib-image` names
  another); `make image` runs
  `quay.io/centos-sig-automotive/automotive-image-builder:latest`.

## Prerequisites

- A DevSpace from this repository's `.devfile.yaml`, whose image
  (`ghcr.io/rhadp-examples/rhas-starter`) holds Rust, Go, Podman, `oc` and
  `caib`, with container builds allowed in Dev Spaces.
- The DevSpace runs on the devices' architecture, `aarch64`: nothing below
  cross-compiles.
- The automotive-dev-operator on the cluster, and a login to its build API.
- A login to the registry that may push to its namespace, for ghcr.io a
  personal access token with `write:packages`. The build pulls QM's images
  from there, and the devices pull the OS image: packages the build or the
  devices cannot pull without credentials have to be public.

## 0. Set up the DevSpace

Once per DevSpace:

```sh
cd /projects/fleetctl
uname -m                                   # aarch64
podman info >/dev/null && echo "podman ok"
jmp-login                                  # or: caib login <build API URL>; writes ~/.config/caib/cli.json
podman login ghcr.io --authfile ~/.config/containers/auth.json
```

In every shell the steps run in:

```sh
DEVICE_TYPE=demo-a
REG=ghcr.io/rhadp-examples
TAG=$(git rev-parse --short HEAD)
AUTH=~/.config/containers/auth.json
```

`DEVICE_TYPE` is a name of the catalog, as for `make image`; `REG` is the
registry and namespace `make device-images` pushes to by default.

## 1. Build the device programs

The three stages of `device/Containerfile` that `make image` builds: the
host's programs, ticker and the QM agent.

```sh
for stage in host-programs ticker qm-agent; do
  podman build --file device/Containerfile --ignorefile device/Containerfile.containerignore \
    --target $stage --tag localhost/fleet-$stage:latest . || break
done
```

The first run builds the whole Rust workspace in the container, OpenSSL and
the Paho C client of the QM agent's MQTT transport included. The devfile
gives the DevSpace 4 GiB; a build that is killed needs more, `memoryLimit:
"8Gi"` in `.devfile.yaml` and a restarted workspace.

## 2. Copy out the host's programs

The manifest adds the host's programs from `device/build/`, and two files
that carry what the manifest cannot read as a variable: the device type
and whether the host records metrics.

```sh
mkdir -p device/build
id=$(podman create localhost/fleet-host-programs:latest /usr/bin/device-state)
for p in device-state host-agent metrics-keeper; do
  podman cp $id:/usr/bin/$p device/build/$p && chmod 755 device/build/$p
done
podman rm -f $id
echo $DEVICE_TYPE > device/build/device-type
echo off > device/build/host-metrics
```

`off` is `HOST_METRICS=off`, the default of `make image`. A build with the
host's metrics also needs the manifest devkit writes from
`device/manifests/host-metrics.aib.yml`, which these steps do not cover.

## 3. Push QM's images

```sh
for app in ticker qm-agent; do
  for t in $TAG latest; do
    podman tag localhost/fleet-$app:latest $REG/fleet-$app:$t
    podman push --authfile $AUTH $REG/fleet-$app:$t
  done
done
```

The manifest's `tag` is the tag an image has in the OS image, and the
quadlets name `:latest`, so the build pulls `latest`. The commit's tag
records which build that was.

## 4. Write the cluster's manifest

A copy of the manifest that pulls QM's images from the registry. It goes
under `device/build/`, which git ignores; `device/build/` and
`device/manifests/` are siblings, so the copy's relative paths
(`../build/...`, `../units/...`) name the same files as the original's.

```sh
sed -E -e "s#source: localhost/fleet-(ticker|qm-agent)#source: $REG/fleet-\1#" \
       -e '/containers-transport: containers-storage/d' \
  device/manifests/device.aib.yml > device/build/device.cluster.aib.yml
grep -A2 'source:' device/build/device.cluster.aib.yml
```

Each `source` names the registry, each `name` still `localhost/...`.

## 5. Build the OS image and its disk

```sh
caib image build device/build/device.cluster.aib.yml \
  -n fleet-$DEVICE_TYPE-$TAG \
  --target qemu --arch arm64 --distro autosd \
  --push $REG/fleet-device-$DEVICE_TYPE:$TAG \
  --disk --format qcow2 --push-disk $REG/fleet-device-$DEVICE_TYPE-disk:$TAG \
  --registry-auth-file $AUTH \
  --follow
```

`--target qemu` is the target of `make image`. The build's name has to be
unique; a second build of the same commit needs another `-n`.
`-o images/$DEVICE_TYPE-aarch64.qcow2` also downloads the disk into the
DevSpace, to the path `make image` writes.

## 6. Label the OS image

```sh
printf 'FROM %s\nLABEL device.type=%s\n' $REG/fleet-device-$DEVICE_TYPE:$TAG $DEVICE_TYPE \
  | podman build -t $REG/fleet-device-$DEVICE_TYPE:$TAG -f - . \
  && podman push --authfile $AUTH $REG/fleet-device-$DEVICE_TYPE:$TAG
```

A disk booted as it is does not need the label: the device reads its type
from `/usr/lib/fleet/device-type`. An OS image a release names does: the
host agent checks `device.type` before it stages an update
([ADR 20](adr/20-update-the-os-image-through-the-host-agents-own-checks-and-state.md)),
and `make device-images` also sets `version=<version>`. The label changes
the image's digest, and the disk stays built from the image without it, as
with `make image`.

## When a step fails

| Symptom | Cause |
|---|---|
| `podman build` ends with `Killed` or exit 137 in `cargo build` | the DevSpace's memory limit; raise `memoryLimit` in `.devfile.yaml` |
| `podman info` fails, or `podman build` cannot create a user namespace | container builds are not allowed in Dev Spaces |
| the binaries or images are `x86_64` | the DevSpace runs on an `amd64` node; the device images are `arm64` |
| `caib` cannot reach or authenticate to the build API | no `caib login` (`jmp-login`), or an expired token |
| the build fails pulling `fleet-ticker` or `fleet-qm-agent` | the packages are private: make them public, or check the auth file `--registry-auth-file` names |
| QM's units fail on the device with an image not found | the image's name or tag in the manifest's copy is not `localhost/fleet-...:latest` |
