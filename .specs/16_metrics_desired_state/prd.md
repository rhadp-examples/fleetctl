---
spec_id: "16"
spec_name: "metrics_desired_state"
title: "Switch metrics collection for a fleet or a device through the desired state"
status: "active"
created_at: "2026-12-13T12:04:11Z"
intent_hash: "671bcb1e8fdc7d3d823984a0177e780409ad4b924c55e0aab545ef107e16b6df"
contract_hash:
  requirements.json: "b90d505390defce9e5755fae256af1f8227234ec3bb60a156905a2c8c2f3fb10"
  tasks.json: "2e593cecc58bef8a0828556a12d4d0e9e63737c686c257a0a022b6421136ec59"
schema_version: 3
source: ".specs/prd/03-device-metrics.md"
---

# Switch metrics collection for a fleet or a device through the desired state

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Let an operator say, for a fleet or for one device, whether resource metrics are to be recorded in QM and at which sampling interval, and have that reach the device as part of its desired state. The fleet service knows only whether collection is on and how often it samples; it never sees a metric value.

## Goals

- `fleetctl fleet metrics enable <fleet> --interval 5` puts `metrics` on with 5 s into the desired state of every member within the time any change of a fleet takes, and `disable` puts it off.
- `fleetctl device metrics enable|disable <did>` overrides the fleet's setting for one device, and `clear` makes the device follow its fleet again.
- An interval below 1, above 10 or not a whole number is refused and changes nothing.
- The device is given `metrics` with its desired state, and a QM agent takes that desired state in.
- `--wait` on these commands returns when every device concerned reports where its collection stands: `Active`, `Inactive` or `Failed`.
- The REST API, `fleetctl` and the MCP server offer the same five actions.

## Non-goals

- Starting, stopping or configuring Performance Co-Pilot on a device, and the QM agent reporting its collection in the inventory: package `qm_metrics_collection`, written after this one. Until it lands, a device takes the setting in and does nothing with it.
- Where the recordings are kept, their limits of 24 h and 50 MB, and their conversion to OpenTelemetry: package `metrics_recordings`, after `qm_metrics_collection`.
- The build option `HOST_METRICS` and the host agent's inventory entry: package `host_metrics_image_option`, after `metrics_recordings`.
- Anything in the fleet service that receives, stores or displays metric values, and reading recordings through `fleetctl`, the REST API or the MCP server.
- Switching the host's collection over the air.

## Background

- `03_fleets_and_devices` keeps fleets and devices in `internal/fleets`: a fleet has a release, an update mode and config values, a device an override of the release and the update mode, and `WorkOut` (`internal/fleets/desired.go`) derives each device's desired state. Every change of a fleet or of an override takes a change number, which the fleet or the device carries as `change` and each device concerned reaches as `desired.change`.
- `10_device_reconcile` delivers the desired state to the QM agent on request (`fleets.Deliver`, `internal/fleetd/desired.go`), nudges a device whose desired state changed, and keeps the device's last inventory whole as `actual`. The QM agent holds an answer to its whole shape (`crates/qm-agent/src/desired.rs`): an answer with a key it does not know is no desired state.
- `fleetctl fleet set --wait` (`internal/cli/wait.go`) and the tool `fleet_set` with `wait_seconds` (`internal/mcpserver/wait.go`) list the devices concerned once a second until each shows the change's number and rests.
- `05_mcp_server` serves each tool through the REST handler of its action (`internal/mcpserver/tools_write.go`); `feature_add` is one tool over a fleet's and a device's endpoint.

## Requirements

The requirements are in `requirements.json`: the setting and its endpoints, its delivery to the device, the commands, the tools, and the waits.

## Design Decisions

1. **Where is the setting kept?** On the fleet as `metrics` (`enabled`, `interval_seconds`), off and 10 for a new fleet, and on the device as `metrics_override`, null for none. It is not part of the device's `override` of release and update mode. Why: `device metrics clear` takes back the metrics override alone, and `device override clear` must not switch a collection.
2. **Which endpoints?** `PUT /api/v1/fleets/{name}/metrics`, `PUT /api/v1/devices/{did}/metrics` and `DELETE /api/v1/devices/{did}/metrics`, with the body `{"enabled": <bool>, "interval_seconds": <1..10>}`. `disable` is a PUT with `enabled` false. Why: one resource per setting, as the features have.
3. **What is the interval of a setting that names none?** 10 s, also when the setting before named another. Why: the PRD's default; a PUT replaces the whole setting.
4. **Does a setting that changes nothing take a change number?** Yes, as every accepted change of a fleet or of an override does. Why: a wait reads the number from the answer and needs each device concerned to reach it.
5. **What does a device without a fleet and without an override get?** Off, 10 s. Why: off is the PRD's default.
6. **Which MCP tools?** `metrics_set`, over the fleet's and the device's endpoint with exactly one of `fleet` and `device`, and `metrics_clear` for a device. Why: the pattern of `feature_add`; enable and disable differ in one argument.
7. **How is the device given the setting before it can act on it?** As the key `metrics` of the delivered desired state, and the QM agent learns the key in this package. Why: the agent refuses an answer with a key it does not know, so the fleet service and the agent change together.
8. **What does the inventory's entry look like?** `actual.metrics.qm` is `{"state": "Active"|"Inactive"|"Failed", "interval_seconds": <n or null>, "reason": <string or null>}`. This package only reads it, in the waits; `qm_metrics_collection` makes the agent send it. Why: the wait and the agent need one shape, and the wait comes first.
9. **When is a waited-for device done?** When its desired state shows the change's number or a later one, and it is `Enrolled` or `Offline`, or its last report names that desired state's change and carries `metrics.qm` in one of the three states. Apps and the OS image are not looked at. Why: switching collection restarts nothing; a device that is away cannot report.
10. **What is an interval that is out of range to `fleetctl`?** A usage error before any request, as a `--wait` out of range is. Why: ADR 02; the fleet service refuses it all the same for every other client.

## Dependencies

- `03_fleets_and_devices`: fleets, devices, overrides, the working-out of the desired state and the change numbers.
- `05_mcp_server`: the tools' registry and the wait of `fleet_set`.
- `10_device_reconcile`: the delivery of the desired state, the nudge, the inventory the fleet service keeps, and the QM agent's reading of the answer.

## Glossary

- **metrics collection**: Performance Co-Pilot recording resource figures into files on the device. In QM it is switched through the desired state.
- **metrics setting**: whether collection in QM is on, and its sampling interval in whole seconds from 1 to 10.
- **metrics override**: a device's own metrics setting, which holds in place of its fleet's until it is cleared.
