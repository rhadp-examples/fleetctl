# 35. Put back the units QM loses when the device restarts

Status: accepted (2026-12-15)

## Context

The QM agent installs an app or a feature by writing its quadlet unit, or
the drop-in of an app the OS image holds, into QM's units directory,
`/etc/containers/systemd`. On an AutoSD device QM's `/etc` is transient: an
overlay whose upper layer lives in `/run`, over the `/etc` of the OS image.
Whatever the agent wrote there is gone after the device restarts, which an
OS update always does; what the OS image put there comes back. The rest of
what the agent keeps is under QM's `/var`, which is kept: each app's state
(the revision running), its config files, its images, and the last desired
state the device took in.

The agent reconciles when it starts, from that kept desired state and
without the fleet service. But it decided an app's update from its state
alone: the revision the desired state names runs, so the app is `updated`,
and nothing looked at its unit. After an OS update an app that a release
installed was reported `inactive`, its update still `updated`, and never
ran again; an app of the OS image ran with its baked config. Seen in the
example scenarios (scenario 3, then scenario 2).

## Decision

**The agent puts back a lost unit at its next reconcile.** An app or a
feature whose revision runs, with no activation under way, and whose unit
or drop-in that revision needs is missing, is staged again instead of
`updated`, and the reconciler's own activation does the rest: it writes
the file, runs `daemon-reload`, and starts the app. Nothing is pulled: the
image is the running revision's. The event `unit-lost` names each file
put back.

**What is put back runs as it ran.** An app, and a feature without a
signal, is restarted and checked for health as after any activation, and
returns to the revision before it when it is not healthy in time. A
feature with a signal is put in place without a start, and its signal
starts it, as for an agent that started again.

**It needs no approval.** In update mode `safe` a restart waits for the
operator and the device. Putting back what ran before the restart of the
device is no change of what the device runs, so it is not held.

**Only a missing file is put back.** A unit that is there with another
content, as one changed by hand, is left as it is, as before.

The other way, keeping the units, was not taken. The OS image could link a
directory of QM's `/etc/containers/systemd` to one under `/var`, which QM's
quadlet follows (tried on a device), so that apps start with systemd
before the agent runs. It needs every device image changed, moves the
directory the agent tells its own units from the baked ones by, and leaves
open whether quadlet finds a baked unit's drop-in there. Making QM's `/etc`
persistent would undo AutoSD's choice of a transient `/etc`.

## Consequences

- After a restart of the device, an app the fleet installed starts once
  the QM agent has run its first reconcile, seconds after QM, not with
  systemd. A device that never took in a desired state has nothing to put
  back until it does.
- An app of the OS image that has a drop-in starts with its baked config
  and is restarted once with the fleet's, which falls in the host agent's
  post-boot check of an OS update; the check waits up to 300 s for it to be
  healthy.
- The units still do not outlast a restart of the device; erratum 11 now
  says that the agent writes them again.
