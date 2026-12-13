# 28. Keep the metrics recording within its limits in the QM agent, and convert it with PCP's exporter uninterpolated

Status: accepted (2026-12-13, package `18_metrics_recordings`)

## Context

The QM agent's collection of metrics
([ADR 27](27-switch-the-collection-of-metrics-beside-the-apps-and-ask-systemd-whether-the-logger-is-there.md))
had Performance Co-Pilot's logger write archives into QM's
`/var/log/pcp/pmlogger/fleet` without bound. The package has the agent keep
them within 24 h and 50 MB, stop the logger when QM's storage is full, keep
them through reboots and OS updates, and have them converted to
OpenTelemetry metrics. Several things of how were decided while it was
built, two against the package's text, and two were learnt on a booted
device.

## Decision

**The archive look is a timer of its own in `metrics::run`.** It is a part
of the collection's loop, beside the 5 s looks after a start
(`Config::look_interval`, unchanged), with its own interval
(`Config::archive_look`, `--metrics-look-seconds`). The limits are
`metrics::Config` fields (`archive_dir`, `max_bytes`, `max_age`,
`min_free_bytes`) the options set; tests set them directly, and no test
reads the machine's archive directory: `testkit`'s `Device::qm_agent_args`
and `test/device`'s `StartQM` pass `--metrics-dir` of the device's own
directory. A look runs at the agent's start and then while the directory
held an archive or `metrics` is on. "The collection is active" at a look is
the collection's last report being `Active`; a look asks QM's `systemctl`
nothing unless it rolls or stops the logger. The loop's `select!` is
biased to take in what the host agent tells before a desired state: with
the look at the start keeping the loop busy, the booted image's digest and
a desired state could be ready at once, and a switch made before the
digest counted the digest that came after it as another OS image and asked
QM again whether it has the logger.

**A megabyte is 1 000 000 bytes**, for the 5 MB roll, the size limit and
its 10 MB margin, and the floor: under either reading of the package's
"MB" the directory then stays within its limit.

**What an archive is, how big and how old.** The regular files directly in
the directory whose name, after an optional compression suffix, ends in
`.meta`, `.index` or `.<digits>`; no link is followed, no subdirectory
entered, no other file counted or deleted. Its size is the sum of its
files', its age its newest file's modification time (strictly more than
the limit is past it; a time in the future is not), and the one being
written is the one modified last. Each rule that deleted at a look logs
`metrics-pruned`; a file that cannot be deleted logs `metrics-prune-failed`
at every look until it can.

**The size rule passes over an archive it cannot delete whole.** It counts
what is left of it and deletes the next older one in its place, but never
the archive being written while an older one is kept: the logger writes
into it. The package says no archive is deleted while an older one is
kept; in that failure the bound comes before the order, as far as what can
be deleted allows ([errata](../errata/18_metrics_recordings.md)). The
archive being written is deleted, as the last, only when it alone takes
more than the mark: with a limit below 15 MB, or when the logger did not
take up a roll. An archive counts as deleted only once none of its files
is left.

**The roll is SIGUSR2 to the logger, through QM's systemd.** The agent asks
`systemctl kill --kill-whom=main --signal=SIGUSR2 pmlogger.service`, once
per archive, while the collection is `Active`. PCP 7.2.3's `pmlogger`
closes its archive on SIGUSR2 and re-executes itself into a new one, the
same process; `pmlogger.service` is `Type=notify` with the primary logger's
PID file, so the logger is the unit's main process
([ADR 19](19-show-the-qm-agent-qms-podman-and-systemd-and-signal-the-container.md):
without `--kill-whom=main` every process of the unit is signalled). Read
in PCP's source and seen on a booted device: the unit stayed active, its
main PID the same. A roll is logged as `metrics-rolled`, one that exits
non-zero as `metrics-roll-failed`, asked again at the next look.

**Storage full stops the logger alone.** Free space is `statvfs`'s
`f_bavail × f_frsize` of the directory, or of its nearest existing
ancestor; a read that fails counts as enough and is logged as
`metrics-look-failed`. It is read at a look while the collection is
`Active` and before a start of a logger that is not active, not before a
restart for another interval, whose next look stops it. A start or restart
whose logger fails, or is not active at the start limit, while too little
is free is `storage-full` too. A stop for it that exits non-zero is still
`storage-full`. Since a failed collection is
switched again at every desired state, no other path starts it again.

**The archive directory is QM's, made by tmpfiles.d and mounted into the
agent's container.** A quadlet `Volume=` whose source is missing fails the
container's start, so QM's content holds
`/usr/lib/tmpfiles.d/pcp-fleet-archives.conf`.

**PCP's housekeeping leaves the archives alone.** `pmlogger.service` binds
`pmlogger_check` and the daily timers to itself, so they run whenever the
logger does although they are disabled. On a booted device they
xz-compressed every archive but the one being written whenever the logger
stopped, at a disable, a reboot or an OS update, and merged and renamed
archives: the files of before were not there with their names and sizes.
The control file sets `$PCP_COMPRESSAFTER=never` and
`$PCP_CULLAFTER=never`, and `/etc/sysconfig/pmlogger_timers` gives
`pmlogger_daily` `-E -M`. Only the QM agent deletes archives.

**The conversion is `fleet-pcp2opentelemetry`, PCP's exporter without
interpolation.** `pcp2opentelemetry` 7.2.3 always replays an archive on a
grid of its own from the archive's start, with values interpolated, and
has no option or configuration key to turn it off; the logger's records
come 0.983 to 0.999 s apart, so no grid keeps a sample's time to the
millisecond, as the package asks. The wrapper
(`device/units/fleet-pcp2opentelemetry`, `/usr/bin` in QM) runs the
exporter's own class with interpolation off: one object per record, times
and raw values as recorded. The exporter imports `requests`, which its
package does not require, so QM's content adds `python3-requests`. The
partition is a context label, `/etc/pcp/labels/partition.json`, which the
exporter gives as a resource attribute; the control group is a data
point's `instname`.

## Consequences

- An archive the logger begins before the device's clock is set (under
  QEMU about 16 days behind at boot) is named, and its first samples are
  timed, by that clock. Its age is its files' modification time, which the
  logger's next write after the clock is set makes right; only an archive
  whose last write came before that would be deleted as older than it is.
- The roll is shown in a check only against stand-ins; on a booted device
  it was tried once, by hand.
- The conversion depends on the exporter's class and attributes
  (`PCP2OPENTELEMETRY`, `interpol`) as PCP 7.2.3 has them; another version
  of PCP may need the wrapper changed.
