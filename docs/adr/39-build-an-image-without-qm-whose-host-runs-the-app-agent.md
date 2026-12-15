# 39. Build an image without QM whose host runs the app agent

Status: accepted (2026-12-15)

## Context

Some devices have no QM partition. The fleet is to manage them as a
supported variant, confined by SELinux like the images with QM
([ADR 38](38-make-qm-images-enforcing-with-a-policy-module-of-the-fleet.md)).
The host agent already reports such a device's QM as `absent` and leaves QM
out of its post-boot check when the image's `/usr/lib/fleet/qm` says `off`
([ADR 37](37-tell-qm-absent-on-an-image-the-qm-file-says-has-none.md)).

On the images with QM, the app agent is a container of QM's Podman, and it
brings QM's apps to their revisions through QM's Podman, QM's systemd and
QM's quadlet directory. QM's Performance Co-Pilot is its recording of
metrics. What tried on a device showed:

- The image builder turns a bootc image's host quadlets into units while it
  builds (`pregenerate_quadlets`, on for bootc) and masks Podman's
  generator in `/etc/systemd/system-generators`. A quadlet written on the
  running host never became a service: the app agent's first install
  failed with `Unit tocker.service not found`.
- A container of the host's Podman runs as `container_t`, which may reach
  none of the host's sockets and files the app agent needs.
- The policy has no file context for `/run/podman`: the socket systemd makes
  for `podman.socket` is `var_run_t`.
- The image has no audit daemon: the kernel's denials are in the journal,
  not in `ausearch`. systemd's own checks of a caller (`service`, `system`)
  are not logged at all, and the base policy's `dontaudit` rules hide some
  denials even in permissive mode: a device that is permissive does not
  show everything an enforcing one denies.
- bootc, which the host agent runs for every status, first tries giving a
  file a label the policy does not know (`invalid_bootcinstall_testlabel_t`)
  and goes on when it may not. On an enforcing image that is a denial of
  `mac_admin` to `unconfined_service_t` at every call, some 2000 a day.

## Decision

**A manifest of its own, chosen by `QM=off`.** `device/manifests/device-noqm.aib.yml`
is the host of `device.aib.yml` with what that one gives QM: the app agent's
image and unit, and Performance Co-Pilot with the app agent's logger
configuration. Its metrics are labelled `partition` `host`. It ships
`/usr/lib/fleet/qm` with `off`; the QM manifests ship it with `on`. The
Makefile's `QM=on|off` (default `on`) picks the manifest for `make image`
and `make device-image`, and refuses `HOST_METRICS=on` with `QM=off`: the
image has one Performance Co-Pilot, the app agent's. No program changes:
the app agent does on the host what it does in QM, and reports its
recording as `metrics.qm`.

**The generator runs at boot.** With `QM=off` the Makefile passes
`--define pregenerate_quadlets=false`, so that Podman's generator makes the
host's units at every boot and every `daemon-reload`, as QM's does.

**A container domain of the fleet's own.** The app agent's unit
(`app-agent-host.container`) runs it as `fleet_app_agent_t` at level `s0`;
with categories of its own, which Podman picks anew at every start, it
could not read what it wrote before. `fleet.cil` gives the domain
`container_t`'s attributes and the rules `container_t` has on itself, and
lets it reach: the host agent's socket and the seed, as QM may; its state in
`/var/lib/app-agent`, a type of its own, `fleet_app_agent_var_t`, which every
container may read, since the apps' config files are there; Podman's
socket, whose directory the module gives the type `container_var_run_t`;
systemd's private socket, to reload and to start, stop and ask about units;
`/etc/containers/systemd` (`etc_t`), and the units systemd makes of
packages and of quadlets (`systemd_unit_file_t`,
`systemd_generator_unit_file_t`); and the recording's directory
(`var_log_t`). The rules were found on devices run through enrollment, an
OS update, an app, a feature by an operator and by a signal, metrics on and
off, and restarts: first permissive, which logged two denials, then
enforcing, where the app agent's errors (`Access denied` from systemctl,
`Permission denied` on the recording) named the two that nothing logged.
An enforcing image passed all of it.

**One package per partition.** `qm_t` comes with the package `qm`, which an
image without QM does not have, so the rules for it move to a module of
their own, `fleet-qm.cil`, in the package `fleet-selinux-qm`, which requires
`qm` and `fleet-selinux`. The QM manifests list `fleet-selinux-qm`; the
no-QM manifest lists `fleet-selinux`. `fleet.cil` also stops auditing
bootc's `mac_admin` probe (`dontaudit`), on every image.

## Consequences

- A device type is built with QM or without it, not both: the OS image of
  one cannot replace the other's.
- The app agent on the host is a container that may start any container
  through Podman's socket, as in QM; the domain narrows what the agent
  itself may touch, not what it may have Podman do.
- A new kind of access the app agent needs on the host is a rule in
  `fleet.cil`, found on a permissive device in the journal
  (`journalctl | grep 'avc:  denied'`).
