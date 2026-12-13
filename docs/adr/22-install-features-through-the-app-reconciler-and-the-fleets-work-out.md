# 22. Install features through the app reconciler and the fleets work-out

Status: accepted (2026-12-12, package `14_features_on_demand`)

## Context

A release lists features, apps of class `feature-on-demand`, and a device
gets one when an operator adds it to the device or to its fleet, or when the
device holds an entitlement for it. The package says what happens; several
things of how were decided while it was built, some against its text.

## Decision

**The fleets store works features in, and does not know the features
store.** `internal/features` keeps the adds and the entitlements and imports
`internal/fleets`, not the other way round. The fleets store is given a
reader of them when it is made (`fleets.WithFeatures`), because it catches
up before `NewStore` returns and a catch-up without the reader would take
every device's features away at each start. A write of the features store
runs in a fleets transaction (`fleets.Store.WorkIn`), which then works out
every device and gives one new change number to those that come out
different, and none when none does. `WorkOut` still rests on no clock: it is
given the entitlements that are stored. A deleted fleet's adds and a deleted
device's adds and entitlements go in the transaction of the deletion
(`OnFleetDelete`, `OnDeviceDelete`).

**A fleet and a device are shown without a transaction.** The fleets store
is given a second reader (`fleets.AddedReader`, `features.Store.Added`) that
reads the features added to the fleets or the devices it is asked for, and
no others, through the database or through the transaction of a change.
apikit opens SQLite with `_txlock=immediate`, so every `WithTx` takes the
write lock: `Fleet`, `Device`, `ListFleets` and `ListDevices` read through
the database itself, the row and then its features, and wait for no change
that is being written.

**The stored desired state holds `features` and `available_features`.**
`GET /api/v1/devices/<did>` shows the stored desired state, so an entry of
`features` is stored as it is delivered, with `revision`, `config_digest`,
`prestage` and `entitled`. Both lists are `[]` for none, stored and
delivered. A device of a release with features got a new change number at
the first start with this version, since its features left `apps`.

**`signal` is a key of features only.** An app of class `feature-on-demand`
shows `signal`, null for none, wherever it is encoded; an app of another
class has no such key, in a release and in the desired state's `apps`. The
QM agent refuses a desired state with a key it does not know, and a desired
state's `apps` are checked so. `catalog.App` writes itself
(`MarshalJSON`), so a type that embeds it writes itself too.

**The fleet service and the agents are updated together.** The desired
state now always carries `features` and `available_features`, which an
agent of before refuses as unknown keys, as it did `approvals`
([ADR 21](21-hold-disruptive-changes-on-the-devices-word-and-the-operators-stored-decision.md)).

**An entitlement ends by a pass, on an interval that is an option.** The
fleet service looks when it starts and every
`Options.EntitlementPassInterval` (60 s) after for entitlements whose
`until` is past by `Options.Now`, deletes them and works their devices in.
The pass is the one place an entitlement ends. An entitlement that ended and
was not passed over yet is left out of the list and cannot be revoked, but
the work-out counts every entitlement that is stored: its feature leaves the
desired state at the first pass after `until`, which is within the interval,
and the device is nudged then. Were the work-out to leave it out by the
clock, an entitlement that ended while the fleet service was stopped would
end in the catch-up of the start, before anybody is registered to be told.

**An `until` is at most 2261-12-31T23:59:59Z.** An end is kept as
nanoseconds since 1970, which reach into April 2262; a later one would be
kept as a time long past. A grant with a later `until` is 400
`invalid-request` naming `until`, and the store refuses it too
(`features.ErrEndTooLate`, `features.LatestEnd`).

**An entitlement's feature is a name of the catalog; an app's name may be
wider.** `catalog.ValidateName` holds for a grant, as the package says. A
release may name a feature with capitals or a leading `_`; such a feature
can be added and cannot be entitled.

**The tests of the commands are in `cmd/fleetctl`.** The package puts them
in `internal/cli`, which has none
([ADR 14](14-report-and-reconcile-over-the-devices-one-topic-pair.md)).

**A remove that removed nothing is recorded as the request it was, not as
`feature.remove`.** `DELETE /api/v1/fleets/<name>/features/<feature>` and the
same under `/devices/<did>` answer 200 with `{"feature"}` whether the feature
was added there or not. Only a remove that deleted an add is named
`feature.remove` on `fleets/<name>/features/<feature>` or
`devices/<did>/features/<feature>`. The other is not left out of the audit
log: the audit middleware records every request under `/api/v1` that may
change state and is answered 2xx, and a handler cannot take its request out
of that. Its entry carries the request's method with its route as the action
and its path as the resource, as every request does that no handler named.

**An add is checked against the release of the stored desired state.** The
release in force for a fleet is the fleet's own `release`; for a device it is
the release of its desired state as it is stored, which is what the device is
given. A device whose desired state could not be worked out again (a config
file that does not render, a fleet conflict) keeps the release it had, and an
add is checked against that one. The check and the add are two transactions:
a release that changes between them gives the device the condition
`UnknownFeature`, as any add does whose release no longer lists its feature.

**A tool over two endpoints names both paths, and so does its command.** An
`mcpserver.Action` has `OrPath` beside `Path`. Each of the two paths has
exactly one segment the other lacks, an optional string argument, and a call
carries exactly one of the two, which chooses the endpoint; neither or both
is 400 `invalid-request` naming both, and nothing is sent. The registry
refuses an action whose two paths do not differ so. The command's
annotations carry `or_path` beside `path`, and the parity test compares both.

**A feature is kept as an app is, with a class of its own, and the app
reconciler installs it.** What the QM agent keeps of a feature is in
`<state-dir>/apps/<name>/`, its unit is `<units-dir>/<name>.container`, and
`state.json` names the class `feature-on-demand`. `crate::features` decides
for each feature of the desired state whether it is installed and started (no
signal), installed without a start (a signal, and pre-staged, entitled or
installed already) or left alone, and `apps::Reconciler` brings it to its
revision after the apps, with the staging, the activation, the health check
and the return an independent app has. A directory kept as a feature's is
never "an app that left": the desired state's `apps` do not name features, and
only the removal of features, which looks at the desired state's `features`,
deletes one.

**The unit of a feature with a signal has no `[Install]` section.** It is
otherwise the unit of an independent app (`Restart=always`). systemd reads it
(`daemon-reload`) when it is written and does not start it, at boot or
otherwise: only a `systemctl start` does. A feature without a signal has the
unit of an independent app, `WantedBy=default.target` included, and is started
with `systemctl restart` as one is. Which of the two units a revision has is
kept with the revision (`by_signal`), because a signal is no part of a
revision's name: a desired state that gives a feature a signal, or takes it,
brings the feature to the other unit.

**"Installed, not started" is kept, not read.** `state.json` holds `stopped`
for a feature whose revision is in place and was not started. `Active` and
`Staged` in the inventory say what the agent did; `unit_state` beside them
says what systemd answers when the inventory is made.

**Only what runs is held for an approval.** The first revision of a feature,
and every revision that is put in place without a start, is activated in
either update mode without one. A later revision of a feature that runs
restarts it, and is held in the update mode `safe` as an app's restart is,
under the id `app-<name>-<revision>` and the kind `app`: for the approvals it
is the restart of a container, whatever class it has.

**An entry of the inventory's `features` has five keys, and three more while
the feature is installed.** `name`, `state`, `reason`, `signal` (as the
desired state names it, null for none) and `revision` are always there;
`update`, `unit_state` and `health`, as an app's entry has them, are there
only for a feature of which a revision is in place, and are left out, not
null, for any other. `revision` is the one in place, and for a feature without
one the revision the desired state names, which for `Failed` is the one that
failed. A feature that is not installed is `Pending` with the reason
`installing` while the agent installs it and with `os-too-old` or
`os-version-unknown` while the booted OS image keeps it from that, and
`Failed` with the reason an app's update has (`health-check-failed`,
`pull-failed`, `stage-failed`, `activation-failed`, `unit-not-ours`). An
installed feature whose later revision failed or waits stays `Active` or
`Staged`, and its `update` says so.

**A feature's signal is compared in one place, and a reconcile does what it
says.** `features::Signals::holds` splits the signal at its first `=` and
answers whether the pairs the device-state service holds have that name with
exactly that value; a signal without a `=` or without a name is never on.
`apps::run` reconciles when the signals the host agent tells switch a feature
of the desired state another way than the last reconcile was told, and the
reconcile starts and stops what is in place before anything is pulled, with
`systemctl start` and `systemctl stop`, in either update mode and without an
approval. Signals that are unknown, because the host agent or the device-state
service does not answer, switch nothing: a feature that runs keeps running and
one that is staged stays staged. `Reconciler::reconcile` is the reconcile on
unknown signals; `reconcile_with` takes the signals and the fleet service's
answers as a `features::Demand`.

**A start by signal is not health-checked.** The feature is `Active` once
`systemctl start` exited 0, and the inventory's `unit_state` and `health`
beside it say what systemd and Podman answer when the inventory is made. A
start, or a stop, that fails leaves the feature as it was kept, `Staged` or
`Active`, is logged, and is tried again: `apps::run` reconciles again 5 s
after a reconcile in which one failed (`apps::SWITCH_RETRY`,
`Config::switch_retry`), until it is done or the signal asks for it no more.
A feature that is put in place without a start whose unit systemd could not
read (`daemon-reload` failed) is not in place: its revision is `Failed` for
`activation-failed`, what was there before is put back, and the next
reconcile tries again. A feature that
is installed because its signal turned on is put in place without a start, as
a pre-staged one is, and then started the same way: nothing but
`systemctl start` starts a unit without `[Install]`.

**An agent that started starts the features whose signals are on again.** The
first reconcile of a reconciler that knows the signals issues `systemctl start`
for every feature that is in place with its signal on, also for one kept as
started: QM may have started again with the agent, and a start of a unit that
runs does nothing.

**The device asks for a feature once, and keeps the answer in memory.** A
feature is called for while its signal is on and nothing of it is installed:
one of `features` that is neither pre-staged nor entitled, or one of
`available_features`. `apps::run` asks for each after a reconcile, through
`features::Fleet`, and tells the next reconcile what came of it. A grant holds
while the signal stays on, across the desired states that name the feature
among their `features`, until the feature is installed, and is what lets the
reconciler install a feature of `features` that is neither pre-staged nor
entitled; a feature that was only available is installed once a desired state
names it. A desired state of another change number that does not name the
feature among its `features` ends the grant, as after an operator took the add
back before the feature was installed, and the feature is asked for again. A
refusal holds while the signal stays on and the desired state keeps its change
number. Neither is kept in the
state directory: an agent that starts asks again. While the first request for
a feature is under way it has no entry.

**`Pending` with the reason `offline` also covers a request that was not
answered.** Without a connection the feature waits for the next one. A request
that fails or is not answered within 5 s on a connection that is up is sent
again after 5 s (`features::ASK_AGAIN`), and the feature is listed the same
way meanwhile. A `NotEntitled` entry has no reason, and the entry of a feature
the desired state does not name among its `features` has the revision null:
the device knows only its name and its signal.

**The feature request travels through the listener of the desired state.** The
agent has one listener per connection, read in `desired::run`, so that is
where the request to `//fleet/1/1/2` is sent and its response matched by the
request's id. What a wake-up of it does is one round
(`desired::Reconciler::round`) over `desired::Way`, the three things it needs
of the connection, which `broker::Uplink` is and a test stands in for; `features` reaches it through `desired::Asker`, which is the
agent's `features::Fleet`. After a grant the agent asks for its desired state
at once (`why`: `feature-granted`). The agent takes the status
PERMISSION_DENIED for the refusal whatever the payload says, and any other
failed status, or a response without `{"state": "granted"}`, for no answer.

**The fleet service refuses with a status and a payload.** A response may
carry a JSON payload beside its status (`uplink.Message.Refuse`); the device's
transport reads the two independently. The refusal is status 7 with
`{"message": "not-entitled"}`, also for a feature no release lists; a request
whose payload is not exactly `{"feature": <name>}` is answered with status 3,
INVALID_ARGUMENT, and logged as dropped for `no-feature`; a DID no device has
is answered with 5, as for the desired state. The answer is read from the
stored desired state alone (`fleets.Store.DesiredFeature`), not from the
device's last report.

**Two checks of the package are asserted elsewhere or over a shorter time.**
The QM agent's tests have no broker, so "an inventory is sent" after a start
with the connection up is asserted there as the reconciler's report, the
inventory's source, turning `Active`, and as a sent inventory by the device
test (`test/device/features_test.go`), which reads it at the fleet service.
"One request over 10 s" and "no request is sent" are asserted over 400 ms on
an agent whose pause before a repeated request is 50 ms instead of 5 s:
eight of its pauses, where 10 s hold two of a device's.

**A feature that left the desired state is removed as an app that left is,
and only the stop of one that runs is held.** `apps::Reconciler` removes what
it keeps as a feature and the desired state's `features` name no more, first
in a reconcile, with the removal of an independent app: `systemctl stop`, the
unit, the config files, `podman rmi` of every kept image, `podman volume rm
<name>-data` and the state directory, under that removal's rules. The stop is
issued for every feature with a unit of the agent's, also for one that was not
started: what is kept says what the agent did, not what runs. In the update
mode `safe` a feature that is in place and was started is not touched until
the operator and the device approve the change `feature-<name>-stop` (kind
`feature`, target the feature's name, summary `stop <name>`) or the desired
state is forced; its change is listed with the removals of apps, before the
restarts of features. The fleet service keeps a change's kind as free text,
so nothing there changed but the words that said "app or os".

**A feature whose stop is held keeps an entry, after those of the desired
state.** It is `Active` at the revision in place, with an `update` in
`AwaitingApproval` or `Denied` for the reason `removal` and no revision, as
the entry of an app whose removal is held has. The agent does not keep a
feature's signal: the entry's `signal` is the one the desired state still
tells for the feature among `available_features`, and null when the release
lists the feature no more. While the desired state tells that signal, the
signal turning off stops the feature as it stops any, without an approval,
and what does not run is then removed in the same reconcile; a held feature
the desired state names nowhere runs until its stop is approved or forced.
The device does not ask the fleet service for a feature while it is still
installed.

**A feature that was removed while its signal is on is called for like any
other the device does not have.** After a revoke the release still lists the
feature, so the desired state names it among `available_features`; with its
signal on the device asks for it once, is refused, and lists it as
`NotEntitled` with nothing installed. The package's path ends with "device
show shows no feature" while the signal `accessory=connected` is still set:
the path's test (`test/device/features_test.go`) asserts that end as "no
installed feature", which is no entry or a `NotEntitled` entry without a
revision and a unit state, beside the stand-ins' record of the stop, the
`podman rmi` and the `podman volume rm`, and the unit file being gone.

**A feature the device gets that cannot be rendered holds the desired
state, as an app does.** The package does not say what becomes of a feature
whose config file cannot be rendered for a device that gets it. The owner
decided (issue 42) that it is no different from an app: the device keeps the
desired state it had and shows a `render-error` naming the release, the
feature, the file and the reference, whether the feature was added or the
device is only entitled to it. Leaving the feature out and naming it in a
condition, as an added feature the release does not list is, was the other
reading; it was not taken, so a device never runs a release with a part
missing that it was given. A feature the device does not get is not
rendered and is no fault.

## Consequences

- A grant, which needs `entitlements:write` alone and is not checked against
  a release, can keep a device from getting any later change of its apps or
  its release: for a feature whose config file cannot be rendered for that
  device, until the entitlement is revoked or ends, or the template can be
  rendered. The device's `render-error` names the feature.
- The audit log holds an entry for a remove of a feature that was not added.
  It is told from a remove that removed one by its action.
- `feature_add` and `feature_remove` name their target `fleet` or `device`,
  where the other tools of a fleet or a device say `name` or `did`.
- A QM that starts again does not start a feature that has a signal: whoever
  starts features by their signals has to do it after every start of QM.
- A feature with a signal that was installed stays installed, and is kept at
  the revision the desired state names, also once it is neither pre-staged
  nor entitled, for as long as the desired state names it.
- A start or a stop by signal happens in a reconcile, and reconciles run one
  after the other: a feature is switched within the 10 s the package names
  only while no image is being pulled for another app or feature.
- A feature that was granted and never installed, because its signal turned
  off first, is asked for again when the signal turns on anew.
- A device whose entitlement ended while the feature's signal is on shows the
  feature as `NotEntitled` after it was removed, until the signal turns off.
- The held stop of a feature that the release lists no more shows no signal,
  and no signal stops it: only the approvals or a forced desired state do.
