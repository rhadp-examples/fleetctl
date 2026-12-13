---
spec_id: "19"
spec_name: "host_metrics_image_option"
title: "Record host metrics from boot in images built with HOST_METRICS=on"
status: "active"
created_at: "2026-12-13T12:15:27Z"
intent_hash: "e1738eb2e31627b22b3a27e886fa343c657f896d066bce053ec2724d95101252"
contract_hash:
  requirements.json: "c9eab87431de21b15d062b123c98e1ff4e80edb8c3fedce9e9dc17b0336b3a12"
  tasks.json: "ca35d153ebeba32591c180bfc143ac59c680c746d088a4e8404b24a52e2f5622"
schema_version: 3
source: ".specs/prd/03-device-metrics.md"
---

# Record host metrics from boot in images built with HOST_METRICS=on

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Let whoever builds a device image decide whether the host records resource metrics: an image built with `HOST_METRICS=on` carries Performance Co-Pilot on the host and records from boot, at a fixed interval and within the same limits as QM's recording; an image built without it carries none of it. Nothing switches the host's collection at run time: it changes only with the OS image. The inventory tells whether the host records.

## Goals

- `make image DEVICE_TYPE=<type> HOST_METRICS=on` builds an image whose host records, from boot and every 10 s, CPU, memory, disk and network for the host as a whole and CPU and memory for every systemd unit on the host, the QM partition among them.
- An image built with `HOST_METRICS=off`, or without the variable, has no Performance Co-Pilot package on the host.
- Any other value makes the build exit non-zero naming `HOST_METRICS`, and no image is written.
- The host's recording keeps to 24 h and 50 MB, the oldest deleted first, survives a reboot, and converts to OpenTelemetry as QM's does.
- `fleetctl device show <did>` shows `actual.metrics.host`: `Active` or `Inactive`.
- A host collection that does not start costs the device nothing: no failed post-boot check, no rollback.

## Non-goals

- Switching the host's collection, or changing its interval, over the air: not by the host agent, not by the fleet service.
- Stopping the host's collection when the host's storage is full: the two limits bound the recording, and nothing at run time switches the host's collector.
- Sending the metrics anywhere, and reading the recordings through `fleetctl`, the REST API or the MCP server.
- A second image file per device type: an image built with the option replaces the one built without it.

## Background

- `08_device_image` builds the image with `devkit image --device-type <type>` (`internal/devkit/image.go`), called by `make image`, from the one manifest `device/manifests/device.aib.yml`; the build writes the device type to `device/build/device-type`, which the image holds as `/usr/lib/fleet/device-type`. `devkit device-images` (`internal/devkit/images.go`) builds and pushes the OS image a release names. The builder is a stand-in in `internal/devkit`'s tests.
- `07_device_components` has the host agent answer read status (`hostlink::Status`) with the OS images and whether QM runs, read with `systemctl`; `12_os_image_updates` has it check a new OS image after the boot and roll back when a check fails.
- `17_qm_metrics_collection` gave the inventory `metrics.qm`. `18_metrics_recordings` has the QM agent keep QM's recording within 24 h and 50 MB by a look every 30 s, cut it into archives of 5 MB, and put the OpenTelemetry exporter and the label `partition` into QM.
- The host agent changes nothing on the host but the OS image.

## Requirements

The requirements are in `requirements.json`: the build option, the host's recording, the program that keeps its limits, and the inventory's entry.

## Design Decisions

1. **How does the option reach the build?** `make image` and `make device-images` pass `HOST_METRICS` to `devkit` as `--host-metrics on|off`, `off` when not given. `devkit` refuses another value before anything is built, as it refuses a device type. Why: one place checks the value, for both targets.
2. **How does an image tell which it is?** It holds `/usr/lib/fleet/host-metrics` with `on` or `off`, written by the build as the device type's file is. Why: the host agent reads it instead of probing for packages.
3. **What does `on` add to the host?** The packages `pcp` and `pcp-export-pcp2opentelemetry`, `pmcd.service` and `pmlogger.service` enabled, a logger configuration fixed at 10 s, the label `partition` with the value `host`, and the unit of the program of decision 5. `off` adds none of it. Why: the PRD's "no Performance Co-Pilot package is on the host".
4. **Which metrics?** For the host as a whole the kernel-wide CPU, memory, disk and network figures; for every unit `cgroup.cpu.stat.usage` and `cgroup.memory.current` of its control group. `docs/device.md` names each. Why: on the host the kernel-wide figures are the host's own.
5. **Who keeps the host's limits?** A program of its own, `metrics-keeper`, that runs the look of `metrics_recordings` on the host's archive directory: the code of that look moves into a library the QM agent and this program share. Its unit is in the image only with `on`. Why: the host agent stays as it is, and the two limits have one implementation.
6. **Where does the host record?** `/var/log/pcp/pmlogger/fleet` on the host. Why: the same place as in QM, in the host's own writable storage.
7. **What does the host agent report?** `metrics` in its answer to read status: `Active` when the image was built with `on` and `systemctl is-active pmlogger.service` says `active`, else `Inactive`. On an image built without it asks nothing. The QM agent puts it into the inventory as `metrics.host`. Why: the PRD's two states; reading a unit's state changes nothing on the host.
8. **What while the host agent is silent?** `metrics.host` is `{"state": "Unknown", "reason": "host-agent-unreachable"}`, as `os` is. Why: nothing of the host is told as known from an earlier answer.
9. **How is an image with the option checked on a booted device?** `make e2e-device DEVICE_TYPE=<type> HOST_METRICS=on` builds every image of the run with it; without it the same check asserts that the host holds no Performance Co-Pilot. Why: the checks share one image path.

## Dependencies

- `18_metrics_recordings`: the look and its two limits, the exporter and the label.
- `17_qm_metrics_collection`: the inventory's `metrics`.
- `12_os_image_updates`: the post-boot check a failing collector must not touch.
- `08_device_image`: `devkit`, `make image`, `make device-images` and the manifest.
- `07_device_components`: the host agent's read status.
- Performance Co-Pilot 7.2.3 for the host content, and a way for one manifest to add content by a build variable: neither is confirmed.

## Verified External API

### Performance Co-Pilot and the image builder

Read: CentOS Stream 10's AppStream carries `pcp` and `pcp-export-pcp2opentelemetry` 7.2.3; the metric names `cgroup.cpu.stat.usage` and `cgroup.memory.current` in PCP's source.

Assumed: the control groups of the host's units, `qm.service` among them, are instances of those metrics; the image builder lets one manifest add packages, files and enabled services depending on a variable of the build. None of it was tried.

Status: **partly verified**

## Glossary

- **host metrics**: Performance Co-Pilot recording on the host, fixed by the image.
- **recording**: the Performance Co-Pilot archives a partition's collection writes.
- **look**: the check of an archive directory every 30 s that keeps a recording within its limits.
