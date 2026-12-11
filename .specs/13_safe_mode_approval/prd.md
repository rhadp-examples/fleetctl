---
spec_id: "13"
spec_name: "safe_mode_approval"
title: "Hold disruptive changes in safe mode until the operator and the device approve"
status: "active"
created_at: "2026-12-11T18:27:24Z"
intent_hash: "b07cf5bcc4c881d65480cf630bb8ecb3855270ab432590156d42c6dd0ed0de5c"
contract_hash:
  requirements.json: "f82c3c6382da6de036e922b8aa5b609aa9d72897c1852c41656e474735f0b0e0"
  tasks.json: "0fc9ce498cd705d612fb904a0b03c2b1a76930addcbb4ab502d648215542c870"
schema_version: 3
source: ".specs/prd/02-device-ota.md"
---

# Hold disruptive changes in safe mode until the operator and the device approve

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Decide when a staged change may disturb a device. In automatic mode a change is activated as soon as it is staged. In safe mode a change that restarts an app or reboots the device waits until both the operator and the device approve it, in either order: the operator through `fleetctl approval`, the REST API or the MCP server, the device through its one signal `safe-to-update`. An operator with the permission `approvals:force` can activate such changes at once with `--force` on "update now", and every forced change is recorded.

## Goals

- In safe mode, no app restart and no reboot happens until both the operator and the device approve it, unless an operator forces it; a change that needs no restart applies without approval.
- A change both have approved is activated within 10 s of the second approval.
- `fleetctl approval list` prints the pending changes with an id, the device and what each would do; `approve` and `deny` decide one, from any credential that carries `approvals:write`, and the decision is recorded with it.
- A denied change stays staged in `Denied` until it is approved or the desired state changes; an approval holds until the device activates the change or the change leaves the desired state.
- While the device-state service cannot be reached or `safe-to-update` was never set, a disruptive change waits and is never treated as approved.
- `--force` without `approvals:force` is refused with 403 and sends nothing.

## Non-goals

- A prompt on the device, and rules that derive `safe-to-update` from other signals. Whatever sets the signal is outside; the demo sets it by hand with `device-state set`.
- Approving a return to an earlier revision or image: a rollback is never held (`qm_app_updates`, `os_image_updates`).
- Features on demand: `features_on_demand` adds the stop of a running feature as a third kind of disruptive change, under this package's rules.
- Expiring approvals, approving several changes at once, approving ahead of a change that does not exist yet.
- Staged rollouts and schedules.

## Background

- `qm_app_updates` and `os_image_updates` stage changes and, on a device whose update mode is `safe`, hold an app restart and a reboot in `AwaitingApproval`; nothing can approve them yet. The inventory has an empty `changes` list beside the per-app `update` and `os_update`.
- `device_reconcile` delivers the desired state on a nudge, on connecting and every 15 min, and has "update now" (`POST /api/v1/devices/<did>/update`, `POST /api/v1/fleets/<name>/update`) without force; the QM agent reads the signals from the host agent every 2 s.
- `01_fleet_service_core` defines permissions (`internal/fleetd/permissions.go`), the audit log and the error envelope; `05_mcp_server` gives each command one tool.
- `07_device_components` built the device-state service with `device-state set name=value`.

## Requirements

The requirements are in `requirements.json`: the pending changes and the device's approval, the operator's approval, forcing, and the commands, tools and permissions.

## Design Decisions

1. **What names a pending change?** An id the device makes: `app-<name>-<12 hex of the revision>` or `os-<12 hex of the digest>`. Why: it is the same on the device and in the cloud without either asking the other, and a new revision is a new change.
2. **Where do pending changes come from?** From the device's inventory: its `changes` list holds every disruptive change it holds back, with what it would do and whose approval is missing. Why: only the device knows what is staged.
3. **How does the operator's decision reach the device?** In the desired state the device fetches, as `approvals`, a list of `{id, decision}`; a decision nudges the device. Why: the device already fetches that state on a nudge, on connecting and on a timer, so a decision made while it is offline still arrives.
4. **When is a stored decision dropped?** When a report of the device no longer lists the change. Why: PRD decision 17; the change was activated or left the desired state.
5. **How does the fleet service tell a change that is over from one that never was?** It keeps the ids it has seen per device until the device is deleted. Why: the PRD asks for 409 for the first and 404 for the second.
6. **How does force reach the device?** As `force: true` in the desired state it fetches, bound to that state's change number; the device then activates every disruptive change of that state without either approval. Why: it covers the changes that wait and the ones that would, and a later desired state is not forced by an old command.
7. **Is a denied change forced?** No. Why: the PRD names the changes that wait in `AwaitingApproval` or would; a denial is a decision an operator made and has to take back with `approve`.
8. **Which reason does a waiting change show when both approvals are missing?** The device's first: `device-state-unavailable`, else `device-not-safe`, else `operator-approval-missing`. Why: one reason per change, and the device's state is what an operator cannot see otherwise.
9. **What is the value that approves?** Exactly `true`. Why: any other spelling would give a signal's value a meaning nobody wrote down.

## Dependencies

- `11_qm_app_updates`, `12_os_image_updates`, `10_device_reconcile`, `05_mcp_server` and what they build on.

## Glossary

- **disruptive change**: A change that restarts an app or reboots the device.
- **pending change**: A disruptive change a device in safe mode holds back.
- **operator's approval**: The decision `approved` stored for a pending change by a credential with `approvals:write`.
- **device's approval**: The signal `safe-to-update` having the value `true`.
- **forced**: Activated without either approval by "update now" with `--force`.
