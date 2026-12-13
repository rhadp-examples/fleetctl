---
spec_id: "18"
spec_name: "metrics_recordings"
title: "Keep the metrics recordings within 24 h and 50 MB and convertible to OpenTelemetry"
status: "active"
created_at: "2026-12-13T12:12:42Z"
intent_hash: "bbe81f6ef8c97db15d2cb74642dc6d877bed9cf73d8510b6c2f57d7f2797ce4f"
contract_hash:
  requirements.json: "d93417ef2008426f0e431f5a5488bc0bba76268f42cbe64a3361f1b45d391518"
  tasks.json: "16116a129330dc2708c05a89578fe24e87f169fbf24366a2c4da58745ea9984d"
schema_version: 3
source: ".specs/prd/03-device-metrics.md"
---

# Keep the metrics recordings within 24 h and 50 MB and convertible to OpenTelemetry

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Keep what a device records of its resource metrics in QM bounded and useful: the recordings stay on the device for 24 h and within 50 MB, survive a reboot, an OS update and an OS rollback, never fill QM's storage, and can be converted to OpenTelemetry metrics without losing what a metric is, what it measured and when.

## Goals

- The recording in QM never holds a sample older than 24 h and never takes more than 50 MB; the oldest samples go first, also before they are 24 h old.
- After collection is switched off, the files stay until they are 24 h old, and are then gone.
- The files are there after a reboot, an OS update and an OS rollback.
- When QM's storage is full, collection stops with `Failed`, `storage-full`, nothing else on the device stops, and collection starts again once space is free.
- One documented command converts a recording to OpenTelemetry metrics that keep each sample's name, unit, value, timestamp, partition and control group.

## Non-goals

- Sending the converted metrics anywhere, and an OpenTelemetry collector to receive them: a later PRD.
- Reading or converting recordings through `fleetctl`, the REST API or the MCP server. One logs in to the device.
- The host's recording and its limits: package `host_metrics_image_option`, written after this one.
- Changing the limits per fleet or per device. They are 24 h and 50 MB.
- Alerts, thresholds, dashboards and any analysis of the metrics.

## Background

- `17_qm_metrics_collection` has the QM agent start and stop Performance Co-Pilot's logger in QM, which writes its archive files to `/var/log/pcp/pmlogger/fleet` in QM, `/var/qm/log/pcp/pmlogger/fleet` on the host, and report `metrics.qm` in the inventory. Nothing limits those files yet.
- A Performance Co-Pilot archive is a set of files with one base name: metadata, an index and one or more data volumes. PCP's own tools read an archive by that name, and `pcp2opentelemetry` (package `pcp-export-pcp2opentelemetry`) prints an archive as OpenTelemetry metrics.
- `12_os_image_updates` updates and rolls back the OS image; QM's `/var` is not part of it. Its booted-device check is `test/e2e/os_test.go`.
- The QM agent takes the times its tests shorten as options with defaults (`crates/qm-agent/src/lib.rs`).

## Requirements

The requirements are in `requirements.json`: the archives and their survival, the two limits, a full storage, and the conversion.

## Design Decisions

1. **What is deleted?** Whole archives, never part of one. The agent has the logger begin a new archive whenever the one being written reaches 5 MB, so a recording is a row of archives of at most about 5 MB, and the oldest can go without touching the others. Why: PCP's tools read an archive as a whole, and 5 MB keeps the step of an early deletion at a tenth of the limit.
2. **Who enforces the limits?** The QM agent, in a look at the archive directory every 30 s for as long as it holds an archive, whether collection is on or off. Why: PCP's own housekeeping counts in days and runs from timers this image keeps off; no sample is taken by the agent, so nothing new collects metrics.
3. **How is "never more than 50 MB" kept between two looks?** The agent deletes the oldest archives until at most 40 MB are left whenever it finds more than 40 MB. Why: 10 MB are room for what the logger writes in 30 s at a 1 s interval.
4. **How old is an archive?** As old as its newest file's modification time. An archive is deleted when that is more than 24 h ago, so no sample older than 24 h plus the span of one archive is kept. Why: the agent reads no samples.
5. **When is the storage full?** When the file system of the archive directory has less than 20 MB free at a look or at a start. The agent then stops the logger and reports `storage-full`; it starts the logger again at the first reconcile that finds 20 MB or more. Why: stopping before the last block keeps QM's apps writing.
6. **How do tests reach the limits?** Through options of the QM agent with the PRD's values as defaults: `--metrics-max-megabytes` (50), `--metrics-max-age-seconds` (86400), `--metrics-look-seconds` (30), `--metrics-min-free-megabytes` (20) and `--metrics-dir`. The image sets none of them. Why: the agent's other times are shortened the same way.
7. **Where does the conversion run?** In QM, where the files are: the image's QM content holds `pcp-export-pcp2opentelemetry`. Why: "one logs in to the device and reads them with Performance Co-Pilot's own tools".
8. **How does a converted metric name its partition?** By a Performance Co-Pilot label `partition` with the value `qm`, which the image sets in QM and the logger records with every metric; the control group is the metric's instance. Why: the archive itself must say where a sample is from, since the conversion happens later and elsewhere.
9. **Is survival of an OS update checked?** Yes, in the existing booted-device check of an OS update and rollback. Why: it is a property of the image's layout that no stand-in shows.

## Dependencies

- `17_qm_metrics_collection`: the logger in QM, its archive directory, the agent's switching and the inventory's entry.
- `12_os_image_updates`: the OS update and rollback a recording has to survive.
- `08_device_image`: the image's QM content.
- Performance Co-Pilot 7.2.3: that the logger begins a new archive on request, that the exporter keeps labels and units, and that a label set in QM is recorded, are not confirmed.

## Verified External API

### Performance Co-Pilot

Read: CentOS Stream 10's AppStream carries `pcp-export-pcp2opentelemetry` 7.2.3; in PCP's source, `pcp2opentelemetry` takes `-a/--archive`, `-F/--output-file`, `-t/--interval` and `-r/--raw`.

Assumed: `pmlogger` ends its archive and begins a new one when told to, without losing more than one sample; `pcp2opentelemetry` writes each sample with its unit, its timestamp, its instance and the archive's labels; a label file in QM's `/etc/pcp/labels` is recorded by the logger. None of it was tried.

Status: **partly verified**

## Glossary

- **recording**: the Performance Co-Pilot archives the collection in QM writes.
- **archive**: one set of Performance Co-Pilot files with a common base name, read as a whole.
- **look**: the QM agent's check of the archive directory, every 30 s.
