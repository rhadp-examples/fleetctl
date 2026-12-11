---
spec_id: "10"
spec_name: "device_reconcile"
title: "Report each device's inventory and deliver its desired state"
status: "active"
created_at: "2026-12-11T18:21:23Z"
intent_hash: "1a57b87f9cf977345e260a980ef8888f15911557b03015149ea2b11c3460ec11"
contract_hash:
  requirements.json: "7af69696bb8dca56786cdd2805e0f265b651cfbb7212d4b3f32d793e8dc1d20f"
  tasks.json: "75cb63a240b1d12da1e50aa5aa4edcee8533e1c5dde58d77350a51e5aca7207f"
schema_version: 3
source: ".specs/prd/02-device-ota.md"
---

# Report each device's inventory and deliver its desired state

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Let the fleet service see what each device runs and tell each device what it should run. Every enrolled device reports its inventory over its connection to the broker on every change and at least every 60 s, the fleet service shows the last report as `actual` beside `desired` and calls a device `Offline` when none arrived for 180 s. When a device's desired state changes, the fleet service nudges the device, which fetches the desired state and takes it in within 10 s; an operator can send that nudge by hand with "update now".

## Goals

- `fleetctl device show <did>`, the REST API and the MCP server show a device's last inventory, with the booted, staged and rollback OS images, QM's state and the signals, no later than 60 s after any of them changes on the device.
- A device is `Online` while its reports arrive and `Offline` 180 s after the last one; `fleetctl status` prints whether the fleet service is connected to the broker and how many devices are `Online`.
- A change of a device's desired state reaches the device within 10 s while it is online, at its next connection otherwise, and every 15 min without any nudge.
- `fleetctl device update <did> --now` and `fleetctl fleet update <fleet> --now` nudge the devices concerned and list each as `Acknowledged`, `Sent` or `Expired`.
- While the host agent does not answer, the inventory still arrives, with the OS part and the signals marked `Unknown`.
- While the broker cannot be reached, the fleet service keeps answering, a change of desired state is stored, and "update now" lists every device as `Expired`.

## Non-goals

- Applying anything: an app's revision, an OS image, an approval, a feature. This package's reconcile fetches the desired state and reports that it has it; `qm_app_updates` and `os_image_updates` make it act.
- `--force` on "update now": `safe_mode_approval`.
- The apps, the pending changes and the features in the inventory. Their places exist and are empty; the later packages fill them.
- Device metrics, staged rollouts, schedules.
- The broker, enrollment and the connection, which `device_link` built.

## Background

- `device_link` gives an enrolled device a connection to the broker on which it may publish on `<did>/fleet` and receive on `fleet/<did>`, and gives the fleet service a connection as `fleet-service`.
- `03_fleets_and_devices` works out each device's desired state (`internal/fleets`): its release, its update mode and the release's apps with their config files filled in, numbered by the change that produced it. A device's `state` is `Enrolled` from its addition on. `fleetctl device show` prints the device with `desired`; `--wait` on a fleet change waits until every member's desired state has taken the change in.
- `05_mcp_server` gives every `fleetctl` command one MCP tool through `internal/mcpserver`'s registry.
- The host agent's read status answers the DID, the architecture and the device type; the QM agent reads status and signals at its start and logs them.

## Requirements

The requirements are in `requirements.json`: the messages between a device and the fleet service, the inventory a device sends, what the fleet service keeps and shows of it, delivering the desired state, and updating on demand.

## Design Decisions

1. **Which messages are there?** Three, as uProtocol messages in JSON. The inventory is a notification from `//<did>/2/1/8001` to `//fleet/1/1/0`. Reading the desired state is a request from the device to the method `//fleet/1/1/1`. The nudge is a request from the fleet service to the method `//<did>/2/1/1`, whose response is the acknowledgement. Why: the QM agent is entity 2 as on the local link, the fleet service is entity 1, and a notification has the sink the off-vehicle topic needs.
2. **Who writes the Go side of uProtocol's MQTT 5 mapping?** This repository, in `internal/uplink`, against the properties `up-transport-mqtt5` 0.4.0 writes and reads. Why: no Go library for uProtocol was found.
3. **What does the fleet service do with a report's content?** It checks the DID and that the report is a JSON object, and keeps it as it came. Fields it does not know are kept and shown. Why: the later packages add to the inventory without changing the fleet service's store.
4. **What are a device's states?** `Enrolled` until its first report, then `Online` while the last report is younger than 180 s, else `Offline`. Why: the PRD's two states, and a name for a device that never reported.
5. **What does the device's desired state hold beyond the stored one?** The OS image as one reference, `<repository>@<digest>`, and for every app its `revision` and `config_digest`, worked out by the fleet service. Why: the device and the fleet service must name a revision the same way, so one side computes it.
6. **What is an app's revision?** `sha256:` and the hex SHA-256 of the JSON of its image and its config files in path order. Why: a change to either makes a new revision, and nothing else does.
7. **When does "update now" answer?** After every device acknowledged, or its time-to-live ended, or `wait_seconds` passed (10 unless given, at most 300), whichever is first. A device that has not answered while its time-to-live still runs is listed `Sent`. Why: a request cannot stay open for a day; with a wait of at least the time-to-live the list holds only `Acknowledged` and `Expired`, as the PRD says.
8. **Is a nudge sent again to a device that connects late?** No. Why: a device reconciles when it connects.
9. **How often does the QM agent ask the host agent?** Every 2 s (`--poll-interval-seconds`), so a changed signal or OS state is in an inventory within 5 s. Why: the PRD's "on every change", without a second channel from the host.
10. **How does the host agent read the OS images and QM's state?** From `bootc status --json` and `systemctl is-active qm.service`, through the programs `--bootc` and `--systemctl` name. Why: the tests give stand-ins; on a machine without bootc the OS part is `Unknown`, reason `bootc-unavailable`.

## Dependencies

- `03_fleets_and_devices`, `05_mcp_server`, `09_device_link`, and through them the fleet service, enrollment and the device programs.
- bootc's status output on AutoSD, which nobody read here.

## Glossary

- **inventory**: A device's report of what it runs.
- **nudge**: A message from the fleet service telling a device to reconcile now; it carries a time-to-live.
- **reconcile**: The QM agent fetching the desired state and taking it in; from the later packages on, applying the difference.
- **change number**: The number of the change that produced a desired state, which `03_fleets_and_devices` assigns.
