# 17. Hold a removal that stops or restarts an app in safe mode

Status: accepted (2026-12-12, repair of issue 28)

## Context

When an app left the desired state, the QM agent removed it at once in
either update mode: an independent app was stopped and deleted, and a
platform-bound app that had a config of the fleet's was restarted
([ADR 16](16-apply-app-revisions-with-qms-own-programs-and-report-them-from-the-inventory.md),
Consequences). Package `11_qm_app_updates` says of a removal only that the
app is stopped and deleted, and of safe mode only that a staged revision
that needs a restart is held. The PRD both come from
(`.specs/prd/02-device-ota.md`) says more: in safe mode no app restart
happens until it is approved, and of a feature, "stopping a running feature
is disruptive, so in safe mode its removal waits for both approvals; a
feature that is only staged is removed at once". An app that left has no
entry in the inventory, so a held removal had nowhere to be shown.

## Decision

**A removal that stops or restarts what runs is a disruptive change.** In
update mode `safe` the agent does not remove an app that the desired state
names no more when the app has a revision running and a unit of the agent's
(an independent app, which would be stopped) or a drop-in of the agent's (a
platform-bound app, which would be restarted). Nothing of it is touched:
unit, config files, images, volume and state directory stay.

**What disturbs nothing is removed at once.** An independent app without a
unit of the agent's, as one whose first revision never ran, and a
platform-bound app without a drop-in lose what the agent keeps of them in
either mode. So does an app the agent keeps no running revision of: a
removal that began and could not delete the unit has stopped the app
already, and is finished.

**A held removal is an entry of the inventory.** The app keeps an entry in
`apps`, after the entries of the desired state and in the order of the
names, with its class, the revision that runs and that revision's config
digest, and the update `AwaitingApproval`, reason `removal`, revision null:
the update is for no revision. A wait counts the device as resting, as for
any `AwaitingApproval`.

**The hold ends as a held revision's does.** Nothing approves in this
version: the removal is done by the first reconcile in update mode
`automatic`. A desired state that names the app again drops it, and the app
is brought to that revision as any other.

## Consequences

- Whether the app runs is not asked of systemd: an app with a unit of the
  agent's whose service has ended is held too.
- `safe_mode_approval` names a pending change of an app
  `app-<name>-<12 hex of the revision>`. A held removal has no revision, so
  that package has to give it a name of its own when it lists pending
  changes, as `features_on_demand` does for a feature's stop
  (`feature-<name>-stop`).
- An independent app whose removal is held keeps its images and its volume
  for as long as the device stays in safe mode.
- This reads the PRD's rule for features as the rule for every app. The
  package's owner has not confirmed that reading.
