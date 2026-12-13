# 27. Switch the collection of metrics beside the apps, and ask systemd whether the logger is there

Status: accepted (2026-12-13, package `17_qm_metrics_collection`)

## Context

The QM agent now starts, re-times and stops Performance Co-Pilot in QM as
the desired state's `metrics` says, and reports where it stands as the
inventory's `metrics.qm`. The package says what happens; several things of
how were decided while it was built, two of them against the package's
text, and one was learnt on a booted device.

## Decision

**The collection is a job of its own beside the apps' reconciler.**
`metrics::run` is joined in `lib.rs::run` beside the link to the host agent
and the device's way into the fleet, on its own receiver of the
desired-state watch, and is woken by every desired state sent on it (one
per reconcile, the same one again included), by the kept desired state at
the agent's start, before the host agent or the fleet service has answered,
and, on an image whose QM was found without the logger, by the host agent
naming another booted OS image. It is never part of
`apps::Reconciler`: it adds no pending change, so update mode `safe` holds
nothing of it, and a `systemctl` that hangs for it delays no app and no OS
update. Its calls go through the same `apps::call`, `ask` and `execute` as
the apps', each with a limit of 30 s.

**The limits are a `metrics::Config`, not flags.** The call limit (30 s),
the look interval (5 s) and the start limit (60 s) are fields the tests
shorten, as `apps::Config` holds the apps' limits
([ADR 16](16-apply-app-revisions-with-qms-own-programs-and-report-them-from-the-inventory.md)).
Where the package's checks speak of `--reconcile-interval-seconds`, the
tests send the desired state again on the watch, which is what a reconcile
does.

**Whether QM has the logger is asked with `systemctl show
--property=LoadState --value pmlogger.service`, not `systemctl cat`.** The
package names `systemctl cat`. `systemctl cat` reads a unit's files from the
caller's own filesystem, and the agent runs in a container that has none of
QM's units: on a booted device it reported `metrics-unavailable` for a QM
that has PCP. The load state is asked of QM's systemd itself. Anything but
`loaded` is remembered with the booted digest; a call that exits non-zero
says nothing of the unit and counts as `metrics-start-failed`, which is not
remembered. While the host agent names no digest, the image counts as the
one asked on; a digest named after none, as when the logger was found
missing while the host agent gave no answer, counts as another image, and
the collection is switched again.

**A restart counts only once systemd runs the logger anew.** The restart
for another interval is asked with `--no-block`, and until systemd has
taken the job up, `systemctl is-active pmlogger.service` still says
`active` of the run from before it, while the configuration on disk is
already the new one. Before the restart the agent asks `systemctl show
--property=InvocationID --value pmlogger.service`, and a look after it
counts the logger as recording only when that names another run. A
systemd that names no run (an empty answer) cannot be told from one that
restarted, and the logger then counts as `is-active` says. The stand-ins'
default table has no row for the call, so it prints nothing; the stand-ins
that keep the units' states give each start and restart a new id.

**A start or restart that fails takes its configuration back.** The
configuration has to be on disk before the logger is asked to start, since
the logger reads it then. When the start or the restart exits non-zero (or
the file cannot be given its modes), the configuration that was there
before is written back whole, renamed into place like any other, or the new
one is removed when there was none. Otherwise the next switch would find
the logger from before still active with the new interval on disk, and
report it `Active` at an interval it does not record at, without asking for
the restart again. A configuration that cannot be put back is named in the
output of `metrics-failed`.

**A desired state with the same setting is no new start.** While a start is
open, the next desired state with the same setting (on, at the same
interval) has the logger looked at at once, for its change, and the start
keeps its limit; one with another setting ends the looks and is switched
to. A new start for every reconcile would set the limit anew each time,
and with reconciles that come more often than the limit a logger that
never runs would never be `Failed` and would hold `desired_change` for
good.

**A switch or a look that panics fails in its direction.** It is logged as
`metrics-not-switched`, and the entry is `Failed` for the desired state's
change: `metrics-start-failed` while `metrics` is on, `metrics-stop-failed`
while it is off. No input the agent is given is known to make one panic,
so no test provokes it.

**A re-timing is logged as `metrics-started`.** The restart of
`pmlogger.service` for another interval logs `metrics-started` with the new
`interval_seconds`; the package names only `metrics-started` and
`metrics-stopped`.

**The state directory is 0711.** `pmlogger` runs as PCP's own user and has
to read `/var/lib/qm-agent/metrics/pmlogger.config`. The directory can be
passed through by anyone and listed by nobody else; the agent's key,
certificate and desired state stay 0600 by their own mode. The
configuration is 0644 in a directory of 0755, set on both before every
start and restart, whatever the umask or a directory that was already
there left them with.

**An inventory names a change only once the collection tells of it.**
`desired_change` is the smaller of the apps', the OS update's and the
collection's change. While a start is open the collection's report stays as
it was, so an inventory never names a change with an entry that does not
yet tell of that change's setting.

## Consequences

- An inventory lists the apps by reading QM, as it always did, so the
  stand-ins' record holds reads naming an app (`podman image inspect`,
  `systemctl is-active <app>.service`, `podman healthcheck run <app>`) after
  every change of `metrics.qm`. The package's path "no call that names
  ticker-extra after the first command began" holds for every call that
  stops, starts or restarts it, not for these reads.
- A start that never becomes active holds `desired_change` back until the
  entry is `Failed`: for the calls of the switch that asked for it, each
  with its limit of 30 s (at most four before a start: is-active, the load
  state, the two starts; three before a restart: is-active, the
  invocation, the restart), then for the start limit of 60 s, which
  desired states with the same setting do not renew, and then until the
  first look after the limit has ended: up to 5 s more and that look's
  calls (is-active, and after a restart the invocation). With calls that
  answer at once that is 60 to 65 s.
- The default table of the stand-ins (`crates/testkit/src/standin-defaults.tsv`)
  answers `systemctl is-active` of `pmcd.service` and `pmlogger.service`
  with `inactive` and the load-state call with `loaded`, so tests without
  metrics see no stop.
- PCP is installed into QM from AutoSD's compose repository, not CentOS
  Stream's AppStream as the PRD assumed.
