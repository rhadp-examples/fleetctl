---
spec_id: "17"
spec_name: "qm_metrics_collection"
title: "Start and stop Performance Co-Pilot in QM from the desired state"
status: "active"
created_at: "2026-12-13T12:08:30Z"
intent_hash: "c74adffb176077496041a7134bf6dfda8b2d3c4efa1c674bfe539293294cc67d"
contract_hash:
  requirements.json: "491e0a929a98ed9ac7abb84b6af7c72b160aee9a451c6e5fd8f4ac24fcbbfa7a"
  tasks.json: "60d2c4994bb6a624862499a6f2e4879c853374b227f09e4e22923409b9a31c58"
schema_version: 3
source: ".specs/prd/03-device-metrics.md"
---

# Start and stop Performance Co-Pilot in QM from the desired state

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Have a device record resource metrics in QM when its desired state says so, and stop when it says so, with an existing collector. The device image carries Performance Co-Pilot in its QM content, stopped and disabled; the QM agent starts it, sets its sampling interval and stops it, and tells the fleet service in the inventory whether collection is active, inactive or failed. Nothing else on the device is restarted or held up by it.

## Goals

- With `metrics` on in the desired state, Performance Co-Pilot records in QM within 60 s of the desired state arriving, without a restart of any app and without a reboot.
- A change of the interval is in force within 60 s; with `metrics` off, recording stops within 60 s and the files written stay.
- The recording holds, at the interval, CPU, memory, disk and network figures for QM as a whole and CPU and memory figures for every app container in QM.
- `fleetctl device show <did>` shows `actual.metrics.qm`: `Active` with its interval, `Inactive`, or `Failed` with a reason, and `--wait` on the metrics commands returns on it.
- A collection that cannot be started is `Failed`, `metrics-start-failed`, is tried again at every reconcile, and holds no update up; an image without Performance Co-Pilot in QM is `Failed`, `metrics-unavailable`, and is not tried again until the OS image changes.

## Non-goals

- The limits of the recordings (24 h, 50 MB), their survival of an OS update and rollback, a full storage, and their conversion to OpenTelemetry: package `metrics_recordings`, written after this one. This package only says where the files are written.
- The build option `HOST_METRICS`, collection on the host and the host agent's inventory entry: package `host_metrics_image_option`.
- Installing Performance Co-Pilot over the air. It is part of the OS image.
- Sending metrics anywhere, and reading the recordings through `fleetctl`, the REST API or the MCP server.
- New collector software: nothing is written that samples a metric.

## Background

- `16_metrics_desired_state` gives the QM agent `metrics` (`enabled`, `interval_seconds` from 1 to 10) with its desired state, which the agent keeps and so far does nothing with, and makes `fleetctl` and the MCP server wait on `actual.metrics.qm`.
- `11_qm_app_updates` has the QM agent act on QM with `podman` and `systemctl` (`crates/qm-agent/src/apps.rs`), reconcile when a desired state arrives and every `--reconcile-interval-seconds`, and be tested against stand-ins for the two programs that record their calls (`test/device`, `crates/qm-agent/tests`). ADR 19 shows the agent's container QM's systemd and Podman and its own state directory `/var/lib/qm-agent`, which is the same path in QM.
- `10_device_reconcile` sends the inventory within 5 s of a change of its content; `13_safe_mode_approval` holds changes that stop or restart an app in update mode `safe`.
- `08_device_image` builds the image from `device/manifests/device.aib.yml`, whose `qm.content` holds QM's container images and files. QM's `/var` is the host's `/var/qm`.
- Performance Co-Pilot (PCP): `pmcd` collects from agents per source, `pmlogger` writes samples at an interval into archive files. CentOS Stream 10's AppStream carries `pcp` 7.2.3 for aarch64 and x86_64.

## Requirements

The requirements are in `requirements.json`: Performance Co-Pilot in the image, the switching, the inventory's entry, and the failures.

## Design Decisions

1. **Which packages, and how are they kept off?** `pcp` in `qm.content.rpms`; neither `pmcd.service` nor `pmlogger.service` nor a timer of PCP is enabled in QM. Why: PRD decision 7; the agent starts what the desired state asks for, also after every boot.
2. **How does the agent run it?** With QM's systemd, as it runs the apps: `systemctl start` of `pmcd.service` and `pmlogger.service`, `restart` of `pmlogger.service` alone for another interval, `stop` of both. Why: ADR 16 and 19; PCP's own units stay the ones that run it.
3. **How does the interval reach pmlogger?** The agent writes pmlogger's configuration, the metrics and `every <n> sec`, to `/var/lib/qm-agent/metrics/pmlogger.config`, and the image's QM content holds the PCP control file that names that configuration and the archive directory. Why: the state directory is the one place the agent's container and QM both see under the same path.
4. **Where are the files written?** QM's `/var/log/pcp/pmlogger/fleet`, which is `/var/qm/log/pcp/pmlogger/fleet` on the host. Why: PCP's own place for archives, under QM's writable storage; `metrics_recordings` limits it.
5. **What is "QM as a whole"?** CPU and memory of QM's own control group, disk as the I/O of that group, network as the interfaces QM sees; per app, CPU and memory of the control group of its unit. `docs/device.md` names each metric. Why: QM is a container, so the kernel-wide figures a collector reads in it are the whole device's.
6. **When is collection `Active`?** When `systemctl is-active pmlogger.service` says `active` and the configuration on disk has the desired interval. A start is asked for without waiting for it; a unit that is not active 60 s after it was asked for is `Failed`. Why: PCP's unit may take up to 120 s to report its start, and a reconcile must not wait that long.
7. **What tells that Performance Co-Pilot is not there?** `systemctl cat pmlogger.service` fails. The agent remembers it for the booted OS image's digest and asks again only when the host agent names another. Why: the PRD's "until the OS image changes".
8. **What if stopping fails?** The entry is `Failed`, reason `metrics-stop-failed`, and the stop is tried at the next reconcile. Why: the PRD names no reason for it, and `Inactive` would be untrue.
9. **How long may a call take?** 30 s; a call that has not returned is ended and counts as failed. Why: a hanging `systemctl` must not stop the apps' reconcile.
10. **Is the real collector checked?** Yes, on a device booted from the image (`test/e2e`), beside the checks against stand-ins. Why: nothing of PCP in QM was tried when the PRD was written.

## Dependencies

- `16_metrics_desired_state`: the setting in the desired state, and the waits that read the entry.
- `11_qm_app_updates`: the reconcile, QM's programs and their stand-ins.
- `10_device_reconcile`: the inventory.
- `13_safe_mode_approval`: what is held in update mode `safe`, of which collection is no part.
- `08_device_image`: the image's QM content.
- Performance Co-Pilot 7.2.3 from CentOS Stream 10's AppStream. That the image builder installs it into QM, and that it runs there, is not confirmed.

## Verified External API

### Performance Co-Pilot

Read: the package list of CentOS Stream 10's AppStream (`pcp`, `pcp-pmda-podman`, `pcp-pmda-systemd`, `pcp-export-pcp2opentelemetry`, each 7.2.3, aarch64 and x86_64); in PCP's source, the unit `pmlogger.service` (`Type=notify`, `TimeoutStartSec=120`, `Wants=pmcd.service`, runs as PCP's user) and the metric names `cgroup.cpu.stat.usage` and `cgroup.memory.current`.

Assumed: the image builder offers AppStream's packages to `qm.content.rpms`; `pmcd` and `pmlogger` run in QM; the control groups of QM's units are instances of the `cgroup` metrics there; a control file can name a configuration and an archive directory outside PCP's defaults. None of it was tried.

Status: **partly verified**

## Glossary

- **metrics collection**: Performance Co-Pilot recording resource figures into files on the device.
- **recording**: the Performance Co-Pilot archive files the collection writes.
- **sampling interval**: the time between two samples of the same metric, 1 to 10 s.
