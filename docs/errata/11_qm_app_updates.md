# 11_qm_app_updates: where the code differs from the package's text

The package's requirements and what the code does differ in these points.
[ADR 16](../adr/16-apply-app-revisions-with-qms-own-programs-and-report-them-from-the-inventory.md)
records the decisions.

**Who does it.** Several criteria name another program than the one that
acts. `ticker` reads its config again on SIGHUP, not the QM agent. The QM
agent builds the inventory's app entries and sends an inventory when one
changes; the fleet service keeps and shows it. `fleetctl` and the MCP tool
`fleet_set` wait, not the fleet service.

**What a QM showed.** The package's calls of `podman` and `systemctl` were
its own assumption, tested with stand-ins. Run on a booted device
([ADR 19](../adr/19-show-the-qm-agent-qms-podman-and-systemd-and-signal-the-container.md)),
three things differ from the package's text. The agent's container needs
Podman's client, `systemctl`, QM's PID namespace and three more mounts to
make any call, which the device image now gives it. A `reload` is `podman
kill --signal=SIGHUP <name>`, not `systemctl kill`: the signal to the unit
ends conmon and restarts the app. And the drop-in of a platform-bound app
whose baked unit mounts a config file's path, as `ticker`'s does, clears
the unit's volumes and names the others again, because Podman refuses two
mounts at one path. Units the agent writes do not outlast a restart of the
device, because QM's `/etc` is not kept: the agent writes them again
([ADR 35](../adr/35-put-back-the-units-qm-loses-when-the-device-restarts.md)).

**A first config restarts.** The package has a config change with the
activation mode `reload` or `none` reach the app without a restart. That
holds for a change of the content of config files the app's unit already
shows. The first config file of a platform-bound app, and any change of the
set of config paths, changes the unit and restarts the app, in safe mode
after `AwaitingApproval`.

**In place is not atomic.** The package has each config file replaced
atomically at its path. A unit shows the container the file itself, and a
running container never sees a file that was renamed over it, so the agent
writes the new content into the file that is there. An app that reads it
during the write can read part of each content; with `reload` the signal
comes after the write.

**`podman image exists`.** The agent asks it before a pull; the package
lists no such call.

**`ticker`'s health check after a reload.** It answers with the name
`ticker` started with, not the new one.

**After the last return.** The package's check has the baked config pass
its health check; the agent does not ask. An app returned to what the OS
image holds, or stopped, is `Failed` at once, and the agent then keeps no
revision of it.

**Reasons the package does not name.** `stage-failed`, for a revision whose
name, config path or image does not fit a unit or whose files could not be
written; `activation-failed`, for one whose unit could not be written; and
`unit-not-ours`, for an app whose unit is one the agent did not write. Such
a revision is tried again at the next reconcile.

**A revision that changes nothing.** It is `Updated` without the health
check: nothing was activated.

**Limits.** Every call of `podman` and `systemctl` is ended after 10 s (a
question), 120 s (a change) or 1800 s (a pull); the package names none.

**Removal.** An image or a volume that cannot be removed when an app leaves
is not tried again. A unit of the app's name that the agent did not write
is left alone. In safe mode a removal that would stop or restart a running
app waits, which the package does not say: the app stays in the inventory in
`AwaitingApproval`, reason `removal`, with no revision in its update
([ADR 17](../adr/17-hold-a-removal-that-stops-or-restarts-an-app-in-safe-mode.md)).
A platform-bound app that left is listed from its baked unit, at revision
`baked`.

**The inventory's entry.** `image_digest` is the digest Podman gives for the
image the app's unit names, which while a revision is on its way can be the
new image beside the old `revision`. `health` is `none` for a unit that is
not `active`. Both, with `image_revision` and `unit_state`, are read when an
inventory is made, not when they change. Every unit of the units directory
that the agent did not write is listed as a platform-bound app.

**The wait.** A device is done when its desired state has reached the
change, as before the package, and it rests as the package says. An app
whose `update` is null counts as resting. `fleetctl device override set` has
no `--wait`: the wait's rule holds for `fleet set --wait` and for
`fleet_set`.

**The tests' places.** The checks the package puts in
`internal/cli/wait_test.go` are in `cmd/fleetctl/fleets_test.go`, which runs
the built `fleetctl`. The inventory's entries are asserted as
`apps::Observer::list` returns them, which the inventory embeds unchanged.
The slow start of an app is 1.8 s in its test where the package says 2 s, so
that the agent's look at 2 s sees it. The path's test gives `ticker` a first
config before the release the path sets, for the reason above.
