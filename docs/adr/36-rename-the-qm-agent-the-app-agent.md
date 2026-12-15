# 36. Rename the QM agent the app agent

Status: accepted (2026-12-15)

## Context

The device program that enrolls the device, talks to the fleet service and
brings the apps to the revisions of the desired state was named after the
partition it runs in: the QM agent, `qm-agent`. A device image without a
QM partition is to be supported as a variant of its own, in which the same
program runs on the host, with the host's Podman, systemd and units
directory. There the name would be wrong, and it already says where the
program runs rather than what it does.

## Decision

**The QM agent is the app agent, everywhere at once.** The crate is
`crates/app-agent` (library `app_agent`), the program `app-agent`, the
container image `ghcr.io/rhadp/app-agent`, built from
`containers/app-agent`, named `localhost/fleet-app-agent` in the device
image, and run by the quadlet `app-agent.container` as the container
`app-agent`. Its state directory is `/var/lib/app-agent`. The host agent's
failed check of the post-boot check is `app-agent-not-connected`. The
documentation, the examples and the tests say "app agent".

**A clean break.** Nothing reads `/var/lib/qm-agent` or accepts the old
names: a device that ran the QM agent loses its key, its certificate, its
apps' state and its desired state when it boots an image with the app
agent, and is flashed again or enrolled again. No device runs in the field.

**The records keep the old name.** The spec packages under `.specs/`, the
ADRs before this one and the errata say "QM agent" and `crates/qm-agent`,
as they were written: read them as the app agent.

## Consequences

- `ghcr.io/rhadp/app-agent` is a new package: it has to be made public, as
  the other images are, before a device image can be built with it.
- Devices of the old images, among them the example fleet, are flashed and
  enrolled again.
- The inventory lists the agent's baked unit as the platform-bound app
  `app-agent`.
