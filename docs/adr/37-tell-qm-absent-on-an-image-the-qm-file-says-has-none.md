# 37. Tell QM absent on an image the QM file says has none

Status: accepted (2026-12-15)

## Context

A device image without a QM partition is to be supported beside the QM
images: its apps and the app agent
([ADR 36](36-rename-the-qm-agent-the-app-agent.md)) run on the host. The
host agent reported QM's state from `systemctl is-active qm.service`, and
its check after an OS update's reboot failed with `qm-not-running` unless
QM was active. On an image without QM every OS update would therefore be
rolled back, and every status would say QM `stopped`, which reads as a
fault.

## Decision

**The image says whether it has QM, in a file.** `/usr/lib/fleet/qm` holds
`on` or `off` on one line, as `/usr/lib/fleet/host-metrics` says whether the
image records host metrics. The host agent reads it once at the start
(`--qm-file` names another file, for tests).

**Only `off` means no QM.** A host without the file, or whose file holds
anything else or cannot be read, has QM. An image whose QM is missing or
failed to start is thus never taken for one without QM: it still fails the
post-boot check, and the images built before the file existed keep their
check.

**No QM is a state of its own, `absent`.** On an image without QM the host
agent asks `systemctl` nothing about `qm.service`; the status, and with it
the inventory's `qm`, is `absent`, beside `running`, `stopped` and
`unknown`. The post-boot check leaves QM out and still requires the app
agent to have asked and every platform-bound app to be healthy.

## Consequences

- The fleet service and `fleetctl` pass the inventory's `qm` through
  without reading it, so they need no change; what shows a device's
  inventory shows `absent`.
- A no-QM manifest has to ship the file with `off`; the QM manifests may
  ship it with `on` or not at all.
