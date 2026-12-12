# 21. Hold disruptive changes on the device's word and the operator's stored decision

Status: accepted (2026-12-12, package `13_safe_mode_approval`)

## Context

In update mode `safe` a device held every app restart, every removal of a
running app and every reboot until its mode was `automatic`; nothing could
approve one
([ADR 16](16-apply-app-revisions-with-qms-own-programs-and-report-them-from-the-inventory.md),
[ADR 17](17-hold-a-removal-that-stops-or-restarts-an-app-in-safe-mode.md),
[ADR 20](20-update-the-os-image-through-the-host-agents-own-checks-and-state.md)).
Such a change now waits for two approvals, in either order: the operator's,
stored by the fleet service and delivered in the desired state, and the
device's, its signal `safe-to-update`. An operator with `approvals:force`
can let a device act without either. The package says what happens; several
things of how were decided while it was built, some against its text.

## Decision

**The device decides, from what it holds.** The QM agent's module `approval`
gives every disruptive change an id and decides it from the `approvals` of
the desired state it holds and the signals of its last round with the host
agent. The app reconciler asks it where it held a restart or a removal, and
the OS driver where it held the activation. Nothing is asked of the fleet
service at that moment.

**The device approves with `safe-to-update` exactly `true`.** Any other
value is `not-safe`. Signals that are unknown (the host agent or the
device-state service does not answer) and a signal that was never set are
`unavailable`, and never an approval.

**A held removal is a pending change too.** ADR 17 left its name to this
package: `app-<name>-removal`, kind `app`, summary `remove <name>`. It is
approved, denied and forced as a restart is. The app's own `update` keeps
the reason `removal` and no revision.

**The states mirror, the reason is in `changes` only.** An app's `update`
and `os_update` show `AwaitingApproval` or `Denied` as the change does;
their `reason` stays what it was (null, or `removal`). Why a change waits
is told in the inventory's `changes`.

**A denied change gives the device's reason first.** The package orders the
reasons of a change that waits: `device-state-unavailable`, else
`device-not-safe`, else `operator-approval-missing`. A change the operator
denied is in `Denied` with the same first two, and `operator-denied` when
the device approves; the package names no reason for that case.

**The apps are reconciled again only when the device's word changed for a
change that waits.** A reconcile tries a revision that could not be staged
again, so it does not run for every signal that changes: it runs when a
held change was decided with another reading of the device than the one
the agent now has. The OS driver decides anew with every round.

**The fleet service keeps the changes its devices list, not their
inventories.** `internal/approvals` is fed from every inventory that was
kept and holds, per device and change id, what the report said of the
change, whether the last report lists it, and the decision with who made it
and when. The list and the decisions are served from that table
([ADR 14](14-report-and-reconcile-over-the-devices-one-topic-pair.md):
whoever needs less than the inventories does not read them). A report that
no longer lists a change ends its decision; the id stays known, so that a
later decision on it is refused as over (409) and not as unknown (404).
A report for the desired change 0, which is what an agent sends when it
starts and has looked at nothing yet, ends no change: a decision outlives
the restart of an agent and the reboot of a device. The agent, for its
part, lists a restart that is staged and held from the first report of
every reconcile, so that no report in between lacks it.

**A device's word is bounded.** Of a report's `changes`, an entry counts
when it has an `id` of 1 to 300 characters of `A-Z a-z 0-9 . _ -` and the
state `AwaitingApproval` or `Denied`; the entry of an invalid desired state
and anything malformed is ignored. At most 256 entries of one report are
taken, and each text is cut to 256 characters. The ids of changes that are
over are forgotten once a device has more than 1024 ids: a decision on such
an id is then answered 404 `unknown-change`, where the package asks for 409
until the device is deleted.

**A deleted device's rows go in the transaction that deletes it.** The
store is registered with `fleets.Store.OnDeviceDelete`; the fleets store
does not import it.

**A decision nudges whatever `NoNudges` says, and is stored without a
broker.** That option silences the nudges of desired-state changes. A
decision made while the fleet service is not connected is answered 200, and
the device finds it when it connects.

**The desired state always carries `approvals`, and `force` and `forced`
only when true.** `approvals` is `[]` for none. The agent takes a desired
state without either key, as an older fleet service answers it and as a
`desired.json` from before holds it.

**The audit log names the device and the change in the resource.** An
entry has no field for details. `approval.approve` and `approval.deny` are
on `approvals/<did>/<change>`. `approval.force` is written once per device
of a forced update, beside the request's own entry and with its user,
credential and request id, on `approvals/<did>/<id>,<id>,…`: the ids that
waited in `AwaitingApproval` then, in their order, or `approvals/<did>` for
none. `approval.forced`, for a change a report shows as forced that was not
recorded for the device, is on `approvals/<did>/<change>` with the user
`device` and the credential kind `device`, so that it cannot be taken for an
operator's. Which ids were recorded is kept in the approvals store, since
the audit log's entries are removed after 90 days.

**Force is bound to a change number, and never touches a denial.** The
fleet service stores, per device, the change number of the desired state
the command forced, and delivers `force` only with that number; a later
desired state comes without it. The agent then activates every disruptive
change of that desired state that the operator did not deny.

**`forced` marks what force decided.** A change both had approved is
activated as approved under a forced desired state too, and is not marked.
The mark of an app is kept with what the agent keeps of the app, and the
OS image's in the file `os-forced` of the state directory, so both outlive
the agent's restart, which a reboot brings.

**A forced removal leaves no mark on the device.** The app is gone from the
inventory with its removal, so nothing reports `forced` for it. The
command's `approval.force` names a removal that waited.

**`force` without the permission is refused before anything is read.** The
endpoint's own permission is checked, then the body, then
`approvals:force`: an unknown device or fleet is answered 403 as well, and
nothing is stored, sent or recorded.

**A desired state that names the rollback image is held as any reboot.** "A
rollback is never held" is the return a device makes by itself, after a
failed health check or a failed boot check; no code holds those.

**The tests of the commands are in `cmd/fleetctl`.** The package puts them
in `internal/cli`, which has none (ADR 14, ADR 16).

## Consequences

- A device in safe mode whose device-state service is away never restarts
  an app or reboots, whatever the operator approved, until an operator
  forces it or the mode is `automatic`.
- An agent of before this package refuses a desired state with the key
  `approvals`, which the fleet service now always sends: the fleet service
  and the devices' agents are updated together.
- A device can make the fleet service write `approval.forced` entries by
  reporting updates as forced, one per change id and at most 256 per
  report, without an operator having forced it. The entries name the device
  as their user.
- An `approval.force` entry of a device with many pending changes has a
  long resource: up to 256 ids of up to 300 characters.
- A device with more than 1024 change ids answers 404, not 409, for the
  oldest ones that are over, and a change it still reports as forced may
  then be recorded as `approval.forced` a second time.
- The agent reconciles one app at a time. A change that got its second
  approval is activated when the reconcile reaches its app: while another
  app's image is pulled or its health is awaited, that is later than the
  10 s the package asks for.
- An `approval.forced` entry is noted as written before the audit log has
  it, as the other audit entries of a report are: one whose write fails is
  logged and not written again.
- The changes a device that holds no desired state any more last listed
  stay pending until it reports for a desired state again, or is deleted.
- Not covered by a test: a forced update stored while no nudge leaves, and
  the removal a forced desired state lets go on the device.
