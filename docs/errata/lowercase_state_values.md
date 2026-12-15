# State values are lowercase

Every state value is lowercase, in the API, in `fleetctl`, in the MCP tools
and in what a device reports, as every other value of the API already was
(token states, decisions, update modes, reasons). A state of more than one
word has a hyphen between them, as a reason has.

## The fleet service's states

These are the fleet service's own:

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

## The states a device reports

A device's report, the status the host agent gives the QM agent and the
inventory, writes these lowercase too:

| What | Was | Is |
|---|---|---|
| An app's or a feature's `update.state` | `Staging`, `Activating`, `Updated`, `RolledBack`, `Failed`, `Blocked`, `AwaitingApproval`, `Denied` | `staging`, `activating`, `updated`, `rolled-back`, `failed`, `blocked`, `awaiting-approval`, `denied` |
| `os_update.state` | `Staging`, `ReadyToActivate`, `Activating`, `Updated`, `Failed`, `RolledBack`, `AwaitingApproval`, `Denied` | `staging`, `ready-to-activate`, `activating`, `updated`, `failed`, `rolled-back`, `awaiting-approval`, `denied` |
| A held change's `state`, and an approval's in `GET /api/v1/approvals` | `AwaitingApproval`, `Denied` | `awaiting-approval`, `denied` |
| A feature's `state` | `Active`, `Staged`, `Pending`, `NotEntitled`, `Failed` | `active`, `staged`, `pending`, `not-entitled`, `failed` |
| `metrics.qm.state` and `metrics.host.state` | `Active`, `Inactive`, `Failed` | `active`, `inactive`, `failed` |
| `qm` | `Running`, `Stopped`, `Unknown` | `running`, `stopped`, `unknown` |
| The `state` of `signals`, of `os` and of `metrics.host` when they cannot be read | `Known`, `Unknown` | `known`, `unknown` |
| The `changes` entry of a desired state that is none | `Failed` | `failed` |

**The packages still name the capitalized values.** `11_qm_app_updates`,
`12_os_image_updates`, `13_safe_mode_approval`, `14_features_on_demand`,
`16_metrics_desired_state`, `08_device_image`, `10_device_reconcile`,
`17_qm_metrics_collection`, `18_metrics_recordings` and
`19_host_metrics_image_option` were written, and
implemented, with them. Where a package names one of the values above, read
it lowercase.

**A device of an earlier QM agent is still understood.** A device keeps the
QM agent of its OS image until it runs one with a later agent, so its
reports stay capitalized until then. The fleet service and `fleetctl` read
such a state as its lowercase form wherever they act on it: the waits of
`fleet set`, `device override set` and the metrics commands, and their MCP
tools, print it lowercase and rest on it as on the lowercase one, and the
approvals take a capitalized held change and list it lowercase. The
device's report itself, `actual` of `GET /api/v1/devices/<did>`, is kept
as the device sent it. Approvals stored before the change are lowercased
when the fleet service opens the database.

**An agent reads what it kept before.** The QM agent reads the update
states an earlier agent kept in `apps/<name>/state.json` in their
capitalized form too, and writes them lowercase. The host agent and the QM
agent of a device come with the same OS image, so the status between them
needs no such reading.
