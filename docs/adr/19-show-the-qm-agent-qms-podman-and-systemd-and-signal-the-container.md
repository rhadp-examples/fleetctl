# 19. Show the QM agent QM's Podman and systemd, and signal the container

Status: accepted (2026-12-12, issue 24)

## Context

[ADR 16](16-apply-app-revisions-with-qms-own-programs-and-report-them-from-the-inventory.md)
has the QM agent act on QM with `podman` and `systemctl`, and every call was
tried against stand-ins only. The device image showed the agent's container
neither program nor the units directory, so a booted device updated no app.

The calls were now run on a device booted from the image, AutoSD 10 with
Podman 6.2.0 and systemd 257 in QM. Most do what the agent takes them to
do: `podman image exists`, `pull`, `rmi`, `image inspect --format` (an image
without the revision label prints nothing after the digest),
`podman healthcheck run` (exit 0 healthy, 1 unhealthy, 125 with `has no
defined healthcheck`), `systemctl daemon-reload`, `restart`, `stop` and
`is-active`, a quadlet unit with `Pull=never` for an image the agent pulled,
and a drop-in of a baked unit. Three things did not hold:

- The agent's container cannot run QM's programs. QM's Podman is reached
  from a container over its API socket, which is off until asked for, and
  QM's systemd over `/run/systemd/private`, which answers only a caller in
  its own PID namespace (`Failed to connect to system scope bus via local
  transport: No data available` from any other).
- Podman refuses a container with two mounts at one path (`duplicate mount
  destination`). The baked unit of `ticker` mounts
  `/etc/ticker/config.toml`, and the agent's drop-in added a second
  `Volume=` for the fleet's file at that path: `ticker` never started again.
- `systemctl kill --signal=SIGHUP <name>.service` signals every process of
  the unit, conmon among them, which ends on SIGHUP. systemd then starts
  the unit again: a `reload` was a restart, with the 5 s of `RestartSec`
  between.

## Decision

**The agent stays a container of QM, and its image holds the two programs.**
The image `fleet-qm-agent` installs `podman-remote`, under the name `podman`
as well, and `systemd` for `systemctl`. Its unit, `qm-agent.container`:

- needs `podman.socket` and starts after it, sets
  `CONTAINER_HOST=unix:///run/podman/podman.sock`, and mounts `/run/podman`;
- mounts `/run/systemd` and runs in QM's PID namespace
  (`PodmanArgs=--pid=host`, for which quadlet has no key);
- mounts `/etc/containers/systemd`, the units directory, at its own path.

The image is one layer. Installing the two packages replaces a library of
the base image, and the layer then marks the files that went as removed.
The image builder copies QM's images into the device image file by file
and fails on such a mark (`cp: cannot stat ... .build-id/...`), so the
files are installed in a stage of their own and copied into an empty image.
The image has none of the base image's labels any more.

The directories are mounted, not the sockets in them: a socket that is made
again would leave the container the old one. The state directory was
already at the same path inside and outside, so a `Volume=` the agent writes
into a unit names a file QM's Podman finds.

Running the agent as a service of QM itself, with QM's own programs, was
the other way. It would undo what `08_device_image` holds, the agent as one
of QM's container images, and was not taken.

**A drop-in takes over the mounts of the baked unit that are in its way.**
When the baked unit `<units-dir>/<name>.container` mounts something at a
path the fleet gives a config file for, the drop-in begins with an empty
`Volume=`, which clears the unit's list, names the baked unit's other
volumes again, and then its own. Without such a path it is as before. Only
the unit file is read: a mount of another drop-in, or of a unit quadlet
finds elsewhere, is not seen.

**`reload` signals the container.** The agent runs `podman kill
--signal=SIGHUP <name>`, which reaches the container's first process and
nothing else. The container's name is the app's, as for the health check.

**A booted-device check holds it.** `make e2e-device` runs a registry of
its own as a container of the machine's Podman, pushes two images built
from `ticker`'s to it, one whose health check fails, and has two booted
devices take a release with the new app and a config change for `ticker`,
then one with the unhealthy image
(`test/e2e/apps_test.go`). The registry speaks no TLS; the test tells QM's
Podman so with a file in `/etc/containers/registries.conf.d` of each device.

## Consequences

- The agent can do in QM whatever QM's Podman and systemd can, and sees
  QM's processes. It could reach nothing of QM before. The host is as far
  away as it was: of the host QM still sees `/run/hostlink` and the seed.
- The image's Podman client is UBI 10's, the service is AutoSD's: 6.1.4
  against 6.2.0 when this was written. A client that the service does not
  answer would fail every call.
- The agent's image grew from about 126 MB to about 222 MB.
- QM's `/etc` is an overlay that is lost when QM stops. A unit or a drop-in
  the agent wrote is gone after the device restarts, while the agent's
  state directory still says the revision runs. Nothing here keeps them;
  no check restarts a device.
- QM's containers share QM's network (`netns="host"` in its
  `containers.conf`): two apps cannot listen on one port. A second
  `ticker` needs a `health_listen` of its own.
- A container that ignores SIGHUP, or whose first process does not pass it
  on, is not reloaded by `reload`, and nothing tells.
- `--kill-whom` of `systemctl kill` offers no way to leave conmon out: the
  unit's main process is conmon.
