# 16. Apply app revisions with QM's own programs, and report them from the inventory

Status: accepted (2026-12-12, package `11_qm_app_updates`)

## Context

The QM agent now brings each app in QM to the revision its desired state
names: it stages the image and the config files, activates them, checks the
app's health, and returns to the last working revision when the app is not
healthy. The package says what happens; several things of how were decided
while it was built, some of them against the package's text. No QM was at
hand: every call of `podman` and `systemctl` was run against stand-ins.

## Decision

**The reconciler is a library that is told what to run.** The crate
`qm-agent` has a library target that holds the agent's modules, and
`apps::Reconciler` takes the programs it runs as a value (`apps::Programs`)
that defaults to the bare names `podman` and `systemctl`, which the system
finds on `PATH`. Its tests pass the paths of stand-ins and never change the
test process's `PATH`, so they run side by side. Every command line is in
`apps::call`, so a call that turns out wrong on a QM is corrected in one
place.

**No test runs the machine's Podman.** Every test that starts `qm-agent`
gives it a units directory of its own and puts stand-ins for `podman` and
`systemctl` first on its `PATH` (`testkit::Device`, `test/device`). The
stand-ins record each call and answer from a table the test writes.

**A unit that changes is a restart, whatever the activation mode.** The
first config file the fleet gives a platform-bound app adds the drop-in
`10-fleet.conf` to its baked unit, and another set of config paths changes
the unit of any app: a `Volume=` reaches a container only when it is
created. Such a change takes `daemon-reload` and `restart`, and waits in
`AwaitingApproval` in safe mode, also when the app's activation mode is
`reload` or `none`. Only a change of the content of files the unit already
shows follows the activation mode.

**A config file in place is written into, not replaced.** A unit shows a
container each config file by a `Volume=` of its own, and such a mount
holds the file that was there when the container was created, not its
name: a file renamed over it never reaches a running container, so a
`reload` or `none` change would be reported `Updated` while the app reads
the old content. The agent therefore writes the new content into the file
that is in place and then cuts it to its length (`apps::write_shown_file`),
and writes nothing when the content is the same. This gives up the
package's "replaced atomically at its path": an app that reads the file
during the write can read part of each content. With `reload` the signal
comes after every file is written, so what the app reads on SIGHUP is
whole; an app with the mode `none` has to bear a read of a file half
written. The other way, showing the container the file's directory, would
hide what the image holds beside the file. A file that is not yet in place
still appears whole, by a rename, as do the kept revisions' files and the
units. (Issue 25.)

**Whether an image is there is asked with `podman image exists`.** The
package lists no call for it; without one every reconcile would pull.

**`ticker` keeps its health check as it started it.** On SIGHUP the name,
the message and the interval are read again; the health check's address is
kept, as the package says, and so is the name in its answer.

**Health is asked after every activation, and not after the last return.**
A revision activated by a reload, or by nothing, has the same time to be
healthy as one that was restarted. After the return to what the OS image
holds, or the stop of an app that has nothing to return to, health is not
asked again: the state is `Failed` whatever the answer.

**After `Failed` the agent keeps no revision of the app.** None of them is
what runs, so their images are removed and their config with them.

**"No health check" is exit code 125 or a message that says so.** `podman
healthcheck run` is taken to say that a container has no health check with
exit code 125, or with a message holding `no healthcheck`, `no defined
healthcheck` or `no health check`. Podman may use 125 for other failures;
the unit must already be `active` before podman is asked, which bounds what
that can hide.

**What was not asked for is named, not hidden.** A revision whose files or
unit cannot be written is `Failed` with the reason `stage-failed` or
`activation-failed`, which the package does not list. It is not recorded as
failed and is tried again at the next reconcile. A failed activation puts
the running revision's files and unit back.

**The agent touches only units of its own.** A unit it wrote begins with its
header. It never overwrites, stops or deletes another: an app whose unit or
drop-in is taken by one is `Failed`, reason `unit-not-ours`, and an app that
left is removed without touching a unit of its name that is not the
agent's. A release can name an app as a unit of the OS image is named; that
must not replace or delete the unit.

**What the desired state gives is checked before it reaches a unit.** The
catalog holds an app's name and a config file's path to nothing but not
being empty. A line feed in a path would add lines to a quadlet unit, and a
name that begins with `-` would be read as an option. The agent refuses,
with `stage-failed`, a name that is not letters, digits, `.`, `_` and `-`
or begins with `-` or `.`, a path that is not absolute, holds `.` or `..`,
a control character, white space or `:`, and an image with white space or a
leading `-`.

**Every call has a limit.** A question is killed after 10 s, a change after
120 s and a pull after 1800 s, with what it started, and counts as failed
(`apps::Config`; not options of the command line).

**An activation is marked before it begins.** `state.json` names the
revision whose activation began (`activating`) until it settled. A
reconcile that finds the mark finishes the activation with `daemon-reload`
and `restart`, also in safe mode: the activation had been allowed when it
began. Without the mark, an agent that ended between writing a unit and
telling systemd would report `Updated` for a container that never changed.

**A revision that changes nothing is not activated.** When neither the unit
nor a file in place differs, the app is `Updated` with nothing told to
systemd and nothing held in safe mode.

**A failure is forgotten when the desired state moves on.** The record of a
failed revision is dropped as soon as the desired state names another
revision for the app, and a held revision the desired state names no more is
dropped with its image and config.

**A reconcile or a listing that fails is not the end.** A reconcile that
panics is logged and the next desired state is reconciled by a new
reconciler on the same directories. A listing that fails sends the entries
with nothing read of QM, never an empty list: a wait would take that for a
device at rest.

**Removal comes first and is not tried twice.** A reconcile removes the apps
that left the desired state before it reports anything, so an inventory that
names a change never lists an app that change removed. The apps to remove
are the directories of the state directory, so an agent that restarted
removes too. An image or a volume that cannot be removed stays: the state
directory that named it is deleted all the same. A unit that cannot be
deleted keeps the state directory, so the removal is tried again.

**The held check exists once.** The hold of an app that needs a newer OS
image was built with the first task, whose check needs a blocked app; the
task that owns the criterion added its tests and one correction (a field
with a sign is no version).

**The inventory reads what QM says when it is made.** `image_digest`,
`image_revision`, `unit_state` and `health` are not the reconciler's: they
are read by `apps::Observer` each time an inventory is made, while the agent
is connected. The image is the one the app's unit file names. `health` is
`none` for a unit that is not `active`. Every unit of the units directory
that the agent did not write and no desired state names is listed as a
platform-bound app at revision `baked`.

**An inventory names a change only with that change's apps.** The
inventory's `desired_change` is the smaller of the change the device took in
and the change the reconciler's last report was worked out for. A wait reads
"the report names the desired state's change" as "the apps listed are that
desired state's", and this is what makes it true. While the agent holds no
desired state, as after it enrolled anew, the reconciler reports no app for
change 0.

**A wait ends when nothing more will happen.** `fleet set --wait` and the
MCP tool `fleet_set` call a device done when its desired state has reached
the change, as before, and the device rests: it is `Offline` or `Enrolled`,
or its report names its desired state's change and every app's update is
null, `Updated`, `RolledBack`, `Failed`, `Blocked` or `AwaitingApproval`.
The rule is written twice, in `internal/cli/wait.go` and
`internal/mcpserver/wait.go`, as the wait was before
([ADR 06](06-serve-mcp-tools-through-the-rest-handlers.md): `mcpserver`
sends REST requests in process and does not import the CLI). The tests of
`--wait` are in `cmd/fleetctl`
([ADR 14](14-report-and-reconcile-over-the-devices-one-topic-pair.md)).

**`device override set` gets no `--wait`.** The package names it in the
wait's criterion; the command has none and no step of the package adds one.

**The evidence runner finds a test in a crate's library too.** The unit
tests of the agent's modules moved from its binary to its library.
`internal/evidencetests` runs the target `bin` with the library's unit tests
when the crate has a `src/lib.rs`, so the identifiers recorded for package
`10_device_reconcile` (`cargo:qm-agent:bin:…`) still name their tests.

## Consequences

- On a device booted from today's image the agent applies nothing: its
  container is shown neither QM's `podman` and `systemctl` nor
  `/etc/containers/systemd`. A pull then fails three times and the app is
  `Failed`, reason `pull-failed`; no unit is listed. Wiring the image is a
  change of `device/`, which this package does not make. Changed by
  [ADR 19](19-show-the-qm-agent-qms-podman-and-systemd-and-signal-the-container.md):
  the image gives the agent QM's Podman, systemd and units directory.
- A config file in place is written into, so that a container that was
  shown it sees the change; its test stands a second name of the file in
  for the mount. That a running container on a QM sees it, and whether
  Podman takes a drop-in's `Volume=` for a path the baked unit already
  mounts, was not tried on a QM. Tried for
  [ADR 19](19-show-the-qm-agent-qms-podman-and-systemd-and-signal-the-container.md):
  a running container sees it, and Podman refuses the second mount, so the
  drop-in now clears the baked one.
- An app with the activation mode `none` can read a config file while it
  is written, and then reads part of the old content and part of the new.
- A platform-bound app gets its first fleet config with a restart, also
  when its activation mode is `reload`.
- A change of `unit_state` or `health` alone reaches the fleet service with
  the next inventory, up to `--inventory-interval-seconds` later. A `podman`
  or `systemctl` that hangs holds back the inventory, and a reconcile, for
  the call's limit.
- On a device whose units directory holds the agent's own unit, the agent
  lists itself as a platform-bound app.
- A device that restarts names `desired_change` 0 until its first reconcile
  has reported, and a wait does not count it as resting until then. An
  `Online` device whose agent sends no `desired_change` never rests.
- Removing an app that left does not consult the update mode: in safe mode
  an independent app is stopped, and a platform-bound one restarted, without
  approval. The package does not say which it should be. Changed by
  [ADR 17](17-hold-a-removal-that-stops-or-restarts-an-app-in-safe-mode.md):
  such a removal now waits.
- Characters that systemd or quadlet may read specially in a `Volume=`
  (`%`, `$`, quotes, a backslash) are let through in a config path.
  Changed by
  [ADR 18](18-refuse-in-the-catalog-app-names-and-config-paths-a-device-cannot-use.md):
  the catalog refuses a release that holds one.
- A reconcile that panics on the same desired state every time is tried at
  each trigger, and the report may meanwhile show an app on its way, so a
  wait does not rest.
