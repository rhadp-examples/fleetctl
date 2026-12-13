# 29. Build the host-metrics image from a manifest devkit writes

Status: accepted (2026-12-13, package `19_host_metrics_image_option`)

## Context

The package lets whoever builds a device image decide whether the host
records resource metrics: `make image` and `make device-images` take
`HOST_METRICS=on|off`, and an image built with `on` carries Performance
Co-Pilot on the host, recording from boot, while one built with `off`, or
without the variable, carries none of it. The package assumed that the image
builder lets one manifest add packages, files and enabled services depending
on a variable of the build, and fell back, where it does not, to building the
manifest the builder is given from the one in the repository.

It does not. automotive-image-builder 1.3.10, which
`device/bin/auto-image-builder.sh` runs, sets with `--define` only the
builder's own template variables, and a bootc manifest reads no variable at
all ([ADR 10](10-build-the-device-image-as-aib-builds-a-bootc-image.md),
open issue #9). The device type already reaches the image as a file the
build writes for the same reason.

## Decision

**The repository keeps one manifest and a fragment beside it.**
`device/manifests/device.aib.yml` gives the host nothing of Performance
Co-Pilot. `device/manifests/host-metrics.aib.yml` holds the host's
Performance Co-Pilot content in the shape of a manifest's `content`
(`rpms`, `add_files`, `chmod_files`, `systemd.enabled_services`,
`systemd.disabled_services`).

**`off` builds exactly as before.** Without `--host-metrics`, or with
`--host-metrics off`, devkit gives the builder
`device/manifests/device.aib.yml`, in the same calls as before the option
existed, and deletes a `device/build/device.aib.yml` an earlier build left.

**`on` builds from a manifest devkit writes.** devkit reads the repository's
manifest and the fragment as YAML nodes, appends each list of the fragment to
the list of the same key in the host's `content`, adds each key the content
does not have, and refuses a key both set to something other than a list or
a mapping (`devkit.ManifestWithHostMetrics`). It writes the result, with the
comments of both, to `device/build/device.aib.yml` and gives the builder that
path in place of the repository's. `device/build` and `device/manifests` are
siblings, so the sources' relative paths (`../build/x`, `../units/x`) name
the same files from either. QM's content, the image's settings and its login
are the repository's, unchanged.

**The value is checked with the device type, before anything else.** Any
value of `--host-metrics` but exactly `on` or `off` (an empty one, `ON`,
`yes`, `"on "`) is `devkit: invalid-host-metrics: …`, naming `HOST_METRICS`,
with exit code 2, before Podman, the builder or the build's lock is touched.
The Makefile passes `--host-metrics "$(HOST_METRICS)"` only when the variable
was given (its `origin` is not `undefined`), so an empty `HOST_METRICS=`
reaches devkit and is refused. `make e2e-device` gives the checks
`FLEETD_E2E_HOST_METRICS` the same way.

**Both images say which they are.** devkit writes `on` or `off`, one line,
to `device/build/host-metrics` beside `device-type`, and the repository's
manifest adds it as `/usr/lib/fleet/host-metrics` whatever the value, so the
`off` image says `off` rather than nothing.

**What `on` gives the host.** The packages `pcp` and
`pcp-export-pcp2opentelemetry`; `pmcd.service`, `pmlogger.service` and
`metrics-keeper.service` enabled, and the package's other units and timers
disabled, as QM's content has them; a primary logger
(`/etc/pcp/pmlogger/control.d/local`) writing to
`/var/log/pcp/pmlogger/fleet` with the image's configuration
`/etc/pcp/pmlogger/fleet.config`, every metric at 10 s: `kernel.all.cpu`,
`mem.util`, `disk.all`, `network.interface.in.bytes`,
`network.interface.out.bytes`, `cgroup.cpu.stat.usage` and
`cgroup.memory.current`; the label `/etc/pcp/labels/partition.json`
(`{"partition":"host"}`); and `/usr/bin/metrics-keeper`, which devkit copies
out of the `host-programs` image beside the host's other programs, with its
unit. Following [ADR 28](28-keep-the-metrics-recording-within-its-limits-in-the-qm-agent-and-convert-it-uninterpolated.md)
for QM, it also needs what the package's text does not list:
`python3-requests`, which the exporter imports; the wrapper
`fleet-pcp2opentelemetry` in `/usr/bin`, QM's own file, since the exporter
alone interpolates; a tmpfiles.d entry that makes
`/var/log/pcp/pmlogger/fleet`; `$PCP_COMPRESSAFTER=never` and
`$PCP_CULLAFTER=never` in the control file; and
`/etc/sysconfig/pmlogger_timers` with `PMLOGGER_DAILY_PARAMS="-E -M"`.
Without the last three, PCP's housekeeping compresses, merges and renames
archives when the logger stops, and the archives of before a reboot are not
there with their sizes. The host's files have their own copies under
`device/units/` (`host-pcp-*`, `metrics-keeper.service`), whose comments
speak of the host.

## Consequences

- An image built with `on` replaces one built without it at the same path:
  there is no second image per device type.
- The manifest the builder builds an `on` image from is not in the
  repository; `device/build/device.aib.yml` shows it after a build.
- Every build copies `metrics-keeper` out of the `host-programs` image, `off`
  too, so the programs' build must hold it.
- Whether the host's content works on a booted device (the metric names, the
  control groups as instances, the keeper's unit) is not shown by the checks
  against stand-ins; the package's booted check is where it is.

## Amendment: what the booted device showed (2026-12-13)

A `demo-a` device booted in QEMU from `make image DEVICE_TYPE=demo-a
HOST_METRICS=on`, on macOS arm64, showed the host's content working as the
fragment gives it; the device showed nothing that had to change, and the
keeper's unit changed for the step's own words (the last point).

- The host's build takes `pcp`, `pcp-export-pcp2opentelemetry` (both
  7.2.3-1.el10) and `python3-requests` from the repositories it already
  uses for the host. `pmcd`, `pmlogger` and `metrics-keeper` are active
  about 12 s into the boot, before the device has the time of day.
- The logger takes the control file and writes to
  `/var/log/pcp/pmlogger/fleet` every 10 s. `kernel.all.cpu`, `mem.util`,
  `disk.all` and `network.interface.{in,out}.bytes` all exist on the host;
  the network's instances include QM's `qm-veth`, since QM has a network
  of its own, so QM's collector and the host's do not meet on a port.
- The control groups are instances under the name systemd gives them:
  `/system.slice/host-agent.service`, and `/qm.service` (QM's unit is not
  in `system.slice`), with QM's own groups below it (`/qm.service/payload/…`).
  The booted check asks `systemctl show -p ControlGroup` for the name.
- The label file gives every converted metric the resource attribute
  `partition` `host`, and `fleet-pcp2opentelemetry -a <archive> -r cgroup
  network` exits 0 on the host as it does in QM.
- The logger begins its first archive with the clock the image was built
  with (a QEMU device has no clock that keeps the time, ADR 10), named by
  that date; when chrony sets the clock, the logger's daily timer begins a
  new archive named by the right time. After a reboot the first archive
  of the new boot takes the same early name with `-00` appended, and the
  files of before are there with their sizes, the one being written at the
  reboot at least as large. An archive's age, to the keeper, is that of
  its newest file, so the early `.meta` file does not make it old.
- `/etc` on the device is a transient overlay: a drop-in written there is
  gone after a reboot. A logger that fails to start was therefore shown by
  replacing `/var/log/pcp/pmlogger/fleet` with a plain file and rebooting:
  `pmlogger.service` failed with `exit-code`, and the boot reached
  `multi-user.target` with `systemctl is-system-running` `running`;
  `pmcd`, `device-state`, `host-agent`, `qm`, `sshd`, and in QM `qm-agent`
  and `ticker` were active; `metrics-keeper` ran on and logged
  `metrics-look-failed` (`not a directory`) at every look; and
  `fleetctl device show` gave `metrics.host` `{"state": "Inactive"}`
  within 30 s of the boot. Nothing requires the logger: of the host's
  units only `multi-user.target` wants `pmlogger.service`, `pmcd.service`
  and `metrics-keeper.service`, and `pmcd.service` is also wanted by
  `pmlogger.service`.
- `metrics-keeper.service` had `Restart=on-failure`, which leaves a keeper
  that ended with exit code 0 (on a SIGTERM that is not systemd's stop)
  stopped; it now has `Restart=always`, so the keeper starts again whenever
  it ends, as the host's limits need. systemd's own stop still stops it.
