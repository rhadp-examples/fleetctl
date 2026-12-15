# 32. Build the device image with aib and caib from the Makefile

Status: accepted (2026-12-15)

## Context

`devkit`, a Go program of the repository, did everything around the device
image (packages `08_device_image` and `19_host_metrics_image_option`, ADRs
[10](10-build-the-device-image-as-aib-builds-a-bootc-image.md),
[11](11-build-only-device-types-that-are-image-names.md) and
[29](29-build-the-host-metrics-image-from-a-manifest-devkit-writes.md)): it
built the device programs from the stages of `device/Containerfile`, the
image locally with the image builder (`make image`), the images a release
names and pushed them (`make device-images`), the image on the cluster with
caib (`make devspace-image`), and started, listed and stopped devices in
QEMU (`make vm-up`, `vm-list`, `vm-down`), on which the booted-device checks
(`make e2e-device`) ran. The image carried the demo workload `ticker` in QM
beside the QM agent.

The repository is to hold only what the system needs to work. A real
example, with its workloads, goes to a repository of its own, and the local
example here is an image with nothing but the device's own programs. The
container images are built by GitHub Actions from `containers/`
([ADR 31](31-build-the-container-images-in-github-actions-from-containers.md)).
The image builder and caib are what remains to build an image with, as the
repository `autosd-example` builds one with the image builder alone.

## Decision

**The image carries no workload.** The manifests name no `ticker`: not its
image, its unit, its configuration or `/etc/ticker`. `crates/ticker` is out
of the Cargo workspace (`exclude`), so no build, test or lint takes it, and
nothing builds its image. Its code and `device/units/ticker*` stay in the
tree, unlinked, until they move to the repository of examples.

**The device programs come from the images GitHub Actions builds.** The
manifests take the QM agent's image from `ghcr.io/rhadp/qm-agent:latest`
in the registry, under the name its unit runs
(`localhost/fleet-qm-agent:latest`), as devkit's copy of the manifest for
the cluster did. The host's programs, which a manifest can add only from a
file, the Makefile copies out of `ghcr.io/rhadp/host-programs`
(`HOST_PROGRAMS_IMAGE`, pulled when the registry has a newer one unless
`PULL` says otherwise) into `device/build/`, beside the one-line files
`device-type` and `host-metrics` it writes, which devkit wrote.
`device/Containerfile` is gone.

**Two manifests, not a merge.** `device/manifests/device.aib.yml` is the
image without the host's metrics, `device-host-metrics.aib.yml` the same
with the host's Performance Co-Pilot, as devkit's merge of the fragment
`host-metrics.aib.yml` produced it. `HOST_METRICS=on` picks the second; a
change of the first is made in the second too. This replaces ADR 29's
manifest that devkit wrote; the fragment is gone.

**Three Makefile targets, plain commands.**

- `make image DEVICE_TYPE=<type> [HOST_METRICS=on|off]` builds the image
  locally with `device/bin/auto-image-builder.sh` (rootful Podman), as
  `localhost/fleet-device-<type>:latest` and the disk
  `images/<type>-<arch>.qcow2`, whose path is the last line of stdout.
- `make device-image DEVICE_TYPE=<type> [HOST_METRICS] [NAMESPACE] [TAG]`
  replaces `device-images` and `devspace-image`: caib builds the OS image
  and its disk on the cluster and pushes them as
  `$(REGISTRY)/$(NAMESPACE)/<type>-os:$(TAG)` and `<type>-os-disk:$(TAG)`;
  the Makefile then labels the OS image `device.type=<type>` and
  `version=<TAG>`, pushes it again, and prints `device_type`, `os_image`
  (repository and digest) and `disk` as one JSON object. It runs anywhere
  caib and Podman are logged in, a DevSpace or not.
- `make vm-run DEVICE_TYPE=<type> [VM] [SSH_PORT]` replaces `vm-up`,
  `vm-list` and `vm-down`: it boots one device with `device/bin/air`, in
  the foreground, from its own copy of the disk under `.vms/<VM>/`, with a
  seed it makes once (the local fleet service's URL, its CA certificate and
  a token `fleetctl` creates). Another device is another `VM` and
  `SSH_PORT`.

The Makefile refuses, before anything runs, what devkit refused first: a
missing `DEVICE_TYPE` or one that is no image name (ADR 11's rule), a
`HOST_METRICS` that is not `on` or `off`, a missing `NAMESPACE`, a `TAG` a
registry does not take, a missing caib or Podman login. What devkit added
beyond that (the build's lock, its typed errors and exit codes, a second
try of the builder, the list of devices) is not kept.

**The booted-device checks are unlinked.** `make e2e-device` is gone, and
the checks in `test/e2e` that booted devices through devkit and checked
`ticker` on them (`device`, `apps`, `features`, `metrics`, `os`) build
only with `-tags booted`. They move with the example.

## Consequences

- A change of a device program reaches a device image only once GitHub
  Actions has built its image, and `:latest` only from `main`. A host
  programs' image built by hand is used with `PULL=never`; the QM agent's
  the manifests always take from the registry.
- The images under `ghcr.io/rhadp` have to be readable by the image
  builder without a login, and the OS images by the devices.
- An OS image for a release is built only on the cluster, with caib: no
  local build is pushed.
- Nothing in the repository checks a booted device any more; the tests
  with stand-ins (`test/device`, the crates' tests) stay as they are.
- The spec packages that name devkit, its targets, `ticker` in the image
  or the booted checks are not changed; the errata say where they no
  longer hold: [the project-wide errata](../errata/device_image_without_devkit.md)
  and those of packages
  [07](../errata/07_device_image_without_ticker.md),
  [08](../errata/08_device_image_without_devkit.md),
  [09](../errata/09_local_devices.md) and
  [19](../errata/19_host_metrics_manifests.md).
