# State values the fleet service defines are lowercase

The fleet service's own state values are now lowercase, in the API, in
`fleetctl` and in the MCP tools, as every other value of the API already
was (token states, decisions, update modes):

| What | Was | Is |
|---|---|---|
| An enrollment request's `state` | `Pending`, `Approved`, `Rejected` | `pending`, `approved`, `rejected` |
| A device's `state` | `Enrolled`, `Online`, `Offline` | `enrolled`, `online`, `offline` |
| A nudge's `state` in an update's answer | `Acknowledged`, `Sent`, `Expired` | `acknowledged`, `sent`, `expired` |

So `fleetctl enrollment list --state pending` and
`fleetctl device list --state online` are how the filters are written, and
`?state=Pending` is now 400.

**The packages still name the capitalized values.** `03_fleets_and_devices`,
`04_enrollment`, `05_mcp_server`, `06_fleet_service_openshift`,
`08_device_image`, `09_device_link`, `10_device_reconcile`,
`11_qm_app_updates` and `16_metrics_desired_state` were written, and
implemented, with them. Where a package names one of the values above, read
it lowercase.

**Stored states are rewritten on start.** A database made before the change
holds the capitalized states of its enrollment requests and devices; the
fleet service lowercases them when it opens the database.

**A device must run a qm-agent of the same change.** The qm-agent reads the
enrollment outcome's `state`, and one built before the change does not
recognize `pending`, `approved` or `rejected`: it cannot enroll against a
fleet service built after it. A device that is already enrolled is not
affected.

**What stays capitalized.** The states a device reports are its own words,
not the fleet service's, and are unchanged: an app's or the OS image's
update state (`Staging`, `Updated`, `AwaitingApproval`, …), a feature's
state, the metrics collection's state, and the state of a change held back
in safe mode (`AwaitingApproval`, `Denied`), which the fleet service lists
as the device reported it.
