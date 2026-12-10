# Collect device metrics on demand for diagnostics

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this PRD and the specs derived from it talk about "devices" and not "vehicles".

Let an operator look closer at a device when something needs diagnosing: switch on, over the air, the recording of basic resource metrics (CPU, memory, disk, network) for the QM partition and each workload in it, and switch it off again, using an existing collector. The recordings stay on the device for now, in a form that can later be sent to an OpenTelemetry infrastructure.

## Goals

- `fleetctl device metrics enable <did>` has Performance Co-Pilot recording in QM within 60 s of the change reaching the device, without a restart of any app or a reboot; `disable` stops the recording within 60 s.
- With collection on, the recording holds, at the chosen interval of 1 to 10 s, CPU, memory, disk and network figures for QM as a whole, and CPU and memory figures for every app container in QM.
- The recording never takes more than 50 MB and never holds samples older than 24 h.
- An image built with `HOST_METRICS=on` records the same for the host from boot; one built without records nothing on the host.
- Every recorded sample can be converted to an OpenTelemetry metric that keeps its name, unit, value, timestamp, and the partition and unit or container it belongs to.

## Non-goals

- Sending metrics to the cloud, and an OpenTelemetry collector on OpenShift to receive them. A later PRD; this one only keeps the recordings convertible.
- Anything in the cloud side that receives, stores or displays metric values, locally or on OpenShift. The fleet service knows only whether collection is on.
- Reading the recordings through `fleetctl`, the REST API or the MCP server. They are files on the device, read there with Performance Co-Pilot's own tools.
- Switching, or changing the interval of, the host's collection over the air. The host changes only with its OS image.
- New collector software. Nothing is written to sample metrics.
- Alerts, thresholds, dashboards and any analysis of the metrics.
- Logs and traces.

## Background

- `.specs/prd/01-fleet-service.md` specifies the fleet service, its interfaces and rules, and a device's desired state. `.specs/prd/02-device-ota.md` specifies the device image and how it is built, the host agent and the QM agent, the inventory, and how a change of desired state reaches a device. In it the host agent changes nothing on the host but the OS image.
- Performance Co-Pilot (PCP, github.com/performancecopilot/pcp) is an existing metrics toolkit: a collector daemon (`pmcd`) with agents per source, and a logger (`pmlogger`) that writes samples at a set interval into archive files, which PCP's own tools read and convert.
- QM's writable state lives under `/var/qm` and survives an OS update and an OS rollback.

## Requirements

### Flow: Switching metrics collection in QM over the air

An optional component the operator switches on for a device when something needs a closer look, and off again afterwards.

Constraint: the collector is Performance Co-Pilot. Its packages are part of the device image's QM content, stopped and disabled until switched on. Nothing is installed over the air.

Metrics collection is part of a device's desired state: off by default, set per fleet and overridden per device, with a sampling interval of 1 to 10 s, 10 s when not given. The commands, each with its endpoint and MCP tool under the rules of `01-fleet-service.md`:

| `fleetctl` command | Permission |
|---|---|
| `device metrics enable <did> [--interval <seconds>]`, `device metrics disable <did>`, `device metrics clear <did>` | `devices:write` |
| `fleet metrics enable <fleet> [--interval <seconds>]`, `fleet metrics disable <fleet>` | `fleets:write` |

`enable` and `disable` on a device set its override; `clear` removes it, so the device follows its fleet again. The change reaches the device as any change of desired state does. Switching collection on, off or to another interval restarts no app and needs no reboot, so in safe mode it needs no approval.

When collection is switched on, the QM agent starts it in QM within 60 s of the change arriving. It records, at the interval: CPU, memory, disk and network for QM as a whole, and CPU and memory for every app container in QM. When the interval changes, recording continues at the new interval within 60 s. When collection is switched off, recording stops within 60 s and the files already written stay until they are 24 h old.

The inventory of `02-device-ota.md` gains one entry for QM's collection: `Active` with its interval, `Inactive`, or `Failed` with a reason. It carries no metric values. `--wait` on these commands returns when the entry is `Active`, `Inactive` or `Failed`.

Failures: an interval below 1 or above 10, or not a whole number, is refused with 400 `invalid-request` naming `interval`, and the desired state is unchanged. When collection cannot be started, the entry is `Failed`, reason `metrics-start-failed`, every update proceeds unaffected, and the agent tries again at the next reconcile. A device whose image has no Performance Co-Pilot in QM reports `Failed`, reason `metrics-unavailable`, and does not try again until the OS image changes.

### The recordings and their limits

The samples are written to Performance Co-Pilot archive files in QM's writable storage under `/var/qm`, at a path the repository's documentation names. They are kept for 24 h, the oldest deleted first, and never take more than 50 MB: when that is reached before 24 h, the oldest are deleted early. They survive a reboot, an OS update and an OS rollback. One logs in to the device and reads them with Performance Co-Pilot's own tools.

Constraint: what is recorded must be convertible to OpenTelemetry metrics without loss of the metric's name, unit, value, timestamp, and the partition and unit or container it belongs to. The repository's documentation names the command that converts an archive, and a test runs it on a recording.

Failures: when QM's storage is full, collection stops with `Failed`, reason `storage-full`, and nothing else on the device is stopped; it starts again at the next reconcile once space is free.

### Host metrics as a build option of the image

`make image` of `02-device-ota.md` takes `HOST_METRICS=on|off`, `off` when not given. With `on`, the image has Performance Co-Pilot on the host, started at boot, recording at a fixed 10 s interval: CPU, memory, disk and network for the host as a whole, and CPU and memory for every systemd unit on the host, the QM partition being one of them. The same limits apply: 24 h, 50 MB, oldest deleted first, in the host's writable storage, surviving a reboot. With `off`, no Performance Co-Pilot package is on the host.

Nothing switches the host's collection at run time: not the host agent, not the fleet service. Changing it means building a new OS image and releasing it. The inventory gains one entry for the host's collection, reported by the host agent: `Active` or `Inactive`.

Failures: `HOST_METRICS` with any other value makes `make image` exit non-zero naming the variable and write no image. When the host's collection fails to start at boot, the entry is `Inactive`, the post-boot check of an OS update is unaffected, and the device runs on.

## Design Decisions

1. **What collects device metrics?** Performance Co-Pilot, as an optional component switched on and off over the air for diagnostics; not new software. Why: The person's decision.
2. **Where can it be switched over the air?** In QM only. On the host it is a build option of the image, `HOST_METRICS`, off by default. Why: The person's decision; the host stays untouched outside its OS image.
3. **What is measured?** CPU, memory, disk and network for a partition as a whole, and CPU and memory for every app container in QM and every systemd unit on the host. Why: The person's decision.
4. **How often, and how much is kept?** In QM a sampling interval the operator sets from 1 to 10 s; kept 24 h, at most 50 MB per partition. Why: The person's decision.
5. **How are the metrics read, and do they reach the cloud?** They are files on the device; nothing of this PRD reads them, and sending them to the cloud is a later PRD. What is recorded must be convertible to OpenTelemetry, for an OpenTelemetry infrastructure on OpenShift; the local deployment needs none of it. Why: The person's decision.
6. **How is QM's collection switched?** Through the desired state: off by default, per fleet with a per-device override, default interval 10 s; non-disruptive, so no approval in safe mode; the inventory shows the state but no values. Why: Over the air means the path every other change takes, and it keeps REST, `fleetctl` and MCP in step.
7. **Are the packages always in the image's QM content?** Yes, installed and disabled; switching on starts them. Why: QM's root filesystem is part of the OS image, so a component there can be switched but not installed over the air.
8. **What is the host's sampling interval?** Fixed at 10 s in the image. Why: A setting on the host can only come with the image, and one value keeps the build option to on or off.
9. **Does a failing collector hold anything else up?** No: neither an update nor the post-boot check of an OS update depends on it. Why: A diagnostic aid must not be able to cause a rollback.
10. **Is this a separate PRD?** Yes, after `02-device-ota.md`. Why: The person's decision to split.

## Dependencies

- `.specs/prd/01-fleet-service.md`: desired state, the rules for commands and tools, permissions and the audit log. No package exists for it yet.
- `.specs/prd/02-device-ota.md`: the device image and `make image`, the QM agent and host agent, the inventory, delivery of desired state. No package exists for it yet; this PRD comes after its parts `device_image` and `device_link`.
- Performance Co-Pilot packages for AutoSD, installable into the image's QM content and its host content. Whether AutoSD's repositories carry them is not confirmed.

## Verified External API

### Performance Co-Pilot on AutoSD

Assumed: AutoSD's repositories carry the `pcp` packages; `pmcd` and `pmlogger` run inside the QM partition and on the host; `pmlogger` records at a 1 s interval and can be held to a size and an age limit; CPU and memory per container are available for QM's nested containers and per systemd unit on the host (from PCP's process, cgroup or podman agents); and PCP ships a converter from its archives to OpenTelemetry. None of it was read or tried; the PCP version AutoSD ships is not known.

Status: **unverified**

## Glossary

- **metrics collection**: New. Performance Co-Pilot recording resource figures into files on the device: in QM switched through the desired state, on the host fixed by the image.
- **recording**: The Performance Co-Pilot archive files a partition's collection writes.
- **sampling interval**: The time between two samples of the same metric, 1 to 10 s in QM, 10 s on the host.
