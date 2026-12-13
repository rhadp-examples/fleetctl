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
and by a change of the booted OS image's digest. It is never part of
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
remembered. An unknown digest counts as the same image.

**A re-timing is logged as `metrics-started`.** The restart of
`pmlogger.service` for another interval logs `metrics-started` with the new
`interval_seconds`; the package names only `metrics-started` and
`metrics-stopped`.

**The state directory is 0711.** `pmlogger` runs as PCP's own user and has
to read `/var/lib/qm-agent/metrics/pmlogger.config`. The directory can be
passed through by anyone and listed by nobody else; the agent's key,
certificate and desired state stay 0600 by their own mode.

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
- A start that never becomes active holds `desired_change` back for up to
  60 s, until the entry is `Failed`.
- The default table of the stand-ins (`crates/testkit/src/standin-defaults.tsv`)
  answers `systemctl is-active` of `pmcd.service` and `pmlogger.service`
  with `inactive` and the load-state call with `loaded`, so tests without
  metrics see no stop.
- PCP is installed into QM from AutoSD's compose repository, not CentOS
  Stream's AppStream as the PRD assumed.
