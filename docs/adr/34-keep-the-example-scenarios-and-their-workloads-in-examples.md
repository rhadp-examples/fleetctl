# 34. Keep the example scenarios and their workloads in examples/

Status: accepted (2026-12-15)

## Context

[ADR 32](32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)
took the demo workload `ticker` out of the device image and out of the
Cargo workspace, and left its code (`crates/ticker`) and units
(`device/units/ticker*`) in the tree, unlinked, "until they move to the
repository of examples". It also decided that an OS image for a release is
built only on the cluster, with caib, and that no local build is pushed.

The examples are to show, with real workloads, what the fleet does:
a fleet set up from scratch, an update of the whole OS, an update of one
container in QM, and a feature on demand. They have to build and run on a
developer's machine, and from OpenShift, where devices are Jumpstarter's
virtual devices (QEMU VMs in the cluster, flashed from an OCI image of a
disk and driven through its serial console). The README's local
walk-through was the first of those scenarios.

## Decision

**The examples live in `examples/` of this repository**, not a repository
of their own: everything they need, code, scripts and files, is under that
directory, and they use the repository's own pieces (the device's
manifest, the root Makefile's targets, `fleetctl`) from the same checkout.
The README's walk-through moves there as scenario 1.

**The workloads are a Cargo workspace of their own**, `examples/Cargo.toml`,
which the root workspace excludes, so that `make check` and the device
programs' builds never take them and the images of the workloads build
from `examples/` alone. `crates/ticker` moves to `examples/crates/ticker`
as the engine of two programs: `ticker`, which the OS image carries in QM,
and its variant `tocker`, with its own name, config file and health check
port, which a release installs in QM. A third workload, `watchdog`, runs on
the host, outside QM, and reads from the host's cgroup tree whether QM
runs. Their tests share `proctest`, a copy of the part of `crates/testkit`
they need. `make -C examples check` checks them.

**The example OS image is the device's manifest plus the two workloads**:
`examples/bin/os-image` copies `device/manifests/device.aib.yml` and adds,
at lines it finds exactly once or it fails, `watchdog` with its quadlet to
the host and `ticker` with its quadlet to QM, both from the registry at the
version being built. The example image so follows every change of the
device image without a third copy of the manifest to keep in step.

**The scripts drive the root Makefile with its variables.** `make image`,
`make device-image` and `make vm-run` take the example's manifest and disk
through `MANIFEST` and `DISK`, so the examples build with the same pinned
image builder ([ADR 33](33-build-every-device-image-with-one-pinned-image-builder.md))
and boot local devices the same way.

**Locally built example OS images are pushed.** For the examples to run
without OpenShift, a release's OS image is built locally too:
`os-image` labels the bootc image of `make image` with `device.type` and
`version` and pushes it to the registry, where a device's `bootc switch`
takes it. This narrows ADR 32's "no local build is pushed" to the device
image of the repository's own targets.

**On OpenShift a device is a Jumpstarter lease.** `examples/bin/device`
leases a virtual device, flashes it with the disk caib pushed, powers it
on, and writes its seed over the serial console, logged in as the
development image's root; the QM agent finds a seed that appears after the
boot by itself. The same console runs the commands the scenarios look at a
device with.

## Consequences

- `device/units/ticker*` and `crates/ticker` are gone from their old
  places; the errata of package 07 point to `examples/`.
- The booted-device checks of `test/e2e` (`-tags booted`) stay unlinked
  where they are: they drove devkit, which is gone. The scenarios are how a
  booted device is seen working.
- The example images and OS images go to a registry namespace
  (`ghcr.io/rhadp-examples` unless set) and have to be public for the
  devices and the image builder to pull them; the first push of each
  package needs it made public by hand.
- A Jumpstarter device needs the routes of the fleet service and its
  broker, the registry and NTP from inside the cluster.
