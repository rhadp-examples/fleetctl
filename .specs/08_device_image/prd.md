---
spec_id: "08"
spec_name: "device_image"
title: "Build the device image and run QEMU devices from it"
status: "active"
created_at: "2026-12-11T18:18:29Z"
intent_hash: "2527be6dca34c14278e9909c00746ed88c4fc763fd16865c31016b0b98775884"
contract_hash:
  requirements.json: "dd0647aaebdf87f814e43527de26b8bf22a00e41a06e5d691a7254e562beaa37"
  tasks.json: "c10ada092a4d4b1187a0340ecab1453a84d43bbfc2ded0d5427f803e317bfe81"
schema_version: 3
source: ".specs/prd/02-device-ota.md"
---

# Build the device image and run QEMU devices from it

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Turn the device programs of this repository into a device that boots: one command builds a minimal AutoSD bootc image with a QM partition that holds the host agent, the device-state service, the QM agent and the demo workload `ticker`; one builds and pushes the images a release names and prints their digests; and one starts up to eight such devices in QEMU on a developer machine, each with its own disk and with what it needs to find the local fleet service at its first boot.

## Goals

- `make image DEVICE_TYPE=demo-a` writes `images/demo-a-<arch>.qcow2` on Linux and on macOS on Apple silicon, with Podman as the only tool installed, and nothing but the device type differs between two types' images.
- `make device-images DEVICE_TYPE=demo-a VERSION=1 NAMESPACE=<ns>` pushes the OS image and the `ticker` image and prints their repositories and digests as JSON.
- `make vm-up N=2 DEVICE_TYPE=demo-a` starts two QEMU devices against the fleet service `make cloud-up` started; `make vm-list` prints them, and `make vm-down` stops them and deletes their disks.
- A device started this way has, within 180 s, a machine id of its own, a running host agent and a QM agent that reached it, and the fleet service's URL, CA certificate and a one-time enrollment token where the QM agent can read them.
- Every refusal (no Podman, no rootful Podman machine, no built image, no local fleet service, more than 8 devices, a credential without `enrollments:write`) exits non-zero, names what is missing and starts or writes nothing.

## Non-goals

- Enrolling: the QM agent of this package does not read what it was given. `device_link` makes it enroll, and `Pending` within 180 s of `vm-up` is checked there.
- The MQTT broker, inventory, updates, approval, features and certificate renewal: the later packages `device_link`, `device_reconcile`, `qm_app_updates`, `os_image_updates`, `safe_mode_approval`, `features_on_demand` and `certificate_renewal`.
- Physical hardware, building with `caib` on a cluster, Jumpstarter, simulated devices.
- Signing images, registry credentials on a device.
- CI pipelines that build and publish the images.
- Changing the fleet service's image and `make images`, which stay as `fleet_service_openshift` left them.

## Background

- `07_device_components` built the four programs (`ticker`, `device-state`, `host-agent`, `qm-agent`) as a Cargo workspace; `make build` leaves them under `target/release/` for the machine that builds, which on macOS is not what a device runs.
- github.com/rhadp-examples/autosd-example, read at commit 77bc8fd, builds AutoSD images with `aib` inside a privileged container through `bin/auto-image-builder.sh` under rootful Podman, and starts them in QEMU with `bin/air`.
- This repository's `.gitignore` excludes `bin/`, where `make build` writes `fleetd` and `fleetctl`.
- `fleetd local up` (`internal/local`) runs the fleet service behind a TLS proxy on port 8443 of every interface, with a server certificate under a CA in the state directory `.fleetd/`; `fleetctl enrollment token create` makes one-time enrollment tokens.

## Requirements

The requirements are in `requirements.json`: building the image, what the image holds, the images a release names, starting devices, listing and stopping them, and reaching the local fleet service from a device.

## Design Decisions

1. **Where do the two helpers live?** `device/bin/auto-image-builder.sh` and `device/bin/air`, copied from autosd-example at commit 77bc8fd, with the manifest and the units beside them under `device/`. Why: `bin/` is ignored by git and holds build output.
2. **What runs the commands?** One Go program, `cmd/devkit`, behind the make targets. Why: everything offboard is Go, and the refusals can be tested with stand-ins for Podman, the builder and `air`.
3. **How are stand-ins given to `devkit`?** `DEVKIT_BUILDER` and `DEVKIT_AIR` name the helper to run instead of the copies under `device/bin/`; Podman, QEMU and `fleetctl` are found on `PATH`. Why: the tests of `make check` have no Podman machine and no QEMU.
4. **How does a device get a machine id of its own?** The image ships none, so systemd makes one at the first boot of each disk copy. Why: `air` passes no kernel arguments, and writing into a disk image needs tools beyond Podman.
5. **How does `vm-list` learn a device's DID?** From the device's serial log: a unit on the host writes `fleet-device did=<machine id>` to the console at every boot. Why: it needs no login and no fleet service.
6. **How is a device given the URL, the CA and its token?** As three files, `endpoint`, `ca.crt` and `token`, in a directory `vm-up` shares with the device through `air --sharedir`; a unit on the host copies them to `/var/lib/fleet/seed`, which QM sees read-only at `/etc/fleet/seed`. Why: `air` offers a shared directory and nothing else that reaches the guest before its first boot.
7. **What address does a device use for the local fleet service?** `https://10.0.2.2:8443`, QEMU's address for the machine that runs it; the local server certificate names that address. Why: `air` uses QEMU's user networking.
8. **How does the host agent learn the booted image's device type?** The build writes the device type into the image twice: as the label `device.type` and as the file `/usr/lib/fleet/device-type`. Why: `bootc status` does not show labels; the file is part of the image and changes only with it.
9. **What does a second `vm-up` do?** It is refused while devices exist; `vm-down` comes first. Why: numbering ports and disks across two runs is not worth its rules.
10. **What tests the real build and boot?** `make e2e-device`, as `make e2e-openshift` tests the cluster: `make check` skips it. Why: it needs rootful Podman, QEMU and tens of minutes.
11. **Exit codes of `devkit`.** 2 for a calling mistake, 1 for a failure, 0 otherwise; one line on stderr, `devkit: <type>: <message>`. Why: the same split the device programs use.

## Dependencies

- `01_fleet_service_core`: the Makefile, `fleetd local up` and its state directory, `fleetctl`.
- `04_enrollment`: enrollment tokens and the permission `enrollments:write`.
- `07_device_components`: the four device programs and their sockets.
- github.com/rhadp-examples/autosd-example at commit 77bc8fd, the container image `quay.io/centos-sig-automotive/automotive-image-builder:latest`, rootful Podman and QEMU.

## Glossary

- **device image**: The QCOW2 disk image of one device type that `make image` writes.
- **seed**: The three files a device is given for its first boot: the fleet service's URL, its CA certificate and a one-time enrollment token.
- **devkit**: New. The Go program behind `make image`, `make device-images` and the `vm-` targets.
