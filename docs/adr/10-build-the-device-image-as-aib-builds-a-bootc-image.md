# 10. Build the device image as aib builds a bootc image

Status: accepted (2026-12-11, package `08_device_image`)

## Context

The package `08_device_image` asked for the device image to be built with
one call of the helper copied from autosd-example,
`auto-image-builder.sh -d build --target qemu <manifest> <image.qcow2>`, with
the device type passed to the manifest as the variable `device_type`, from
which the manifest would set the image's label `device.type` and the file
`/usr/lib/fleet/device-type`. It asked for each QEMU device to be given its
seed (the fleet service's URL, its CA certificate and an enrollment token)
through `air --sharedir`. The package marked what `aib` and `air` do there
as not verified.

Read at aib 1.3.10 and at autosd-example 77bc8fd:

- `-d` runs `aib-dev build`, which builds a package-based, mutable disk
  image. A bootc image, which the device has to be so that it can be
  updated, is built by `aib build <manifest> <container image> [<disk>]`,
  and its disk step needs the container that `aib build-builder` makes.
- `--define` sets a variable of aib's own templates. A manifest cannot read
  a variable, and no key of a manifest sets a label of the container image.
- `air --sharedir` starts `/usr/libexec/virtiofsd` with a memory backend
  under `/dev/shm`: it works on Linux and nowhere else. What follows the
  image on `air`'s command line goes to QEMU unchanged.
- `auto-image-builder.sh` reads Podman's storage directory with `jq` unless
  `AIB_LOCAL_CONTAINER_STORAGE` names it.

## Decision

- `devkit image` calls the builder as `build-builder --if-needed` and then
  once as `build --target qemu device/manifests/device.aib.yml
  localhost/fleet-device-<type>:latest images/<type>-<arch>.qcow2`, without
  `-d` and without `--define` (`internal/devkit/image.go`). It gives the
  builder `AIB_LOCAL_CONTAINER_STORAGE` from `podman info`, so that the
  build needs no tool but Podman.
- The device type reaches the image from `--device-type` alone, twice:
  `devkit` writes it to `device/build/device-type`, which the manifest adds
  as `/usr/lib/fleet/device-type`, and puts the label `device.type=<type>`
  on the bootc container image with `podman build --label` after the build.
  The manifest names no device type.
- `device/build/`, ignored by git, holds what the manifest takes from the
  programs' build: the host's two programs and the device type's file. QM's
  two container images are read from Podman's storage.
- Whether a Podman machine is needed is asked of Podman (`podman info`,
  `ServiceIsRemote`), not concluded from the operating system; when one is,
  `podman machine inspect` has to say it runs and is rootful.
- `devkit vm up` gives a device its seed with `air --sharedir` on Linux.
  On any other system it gives QEMU the seed directory as a read-only FAT
  drive with the label `FLEETSEED`. The image's seed unit mounts the
  virtiofs tag `host` when there is one, and the drive with that label
  otherwise; what it copies to `/var/lib/fleet/seed` is the same.
- A device is `air`, started in a session of its own, and the QEMU it
  starts. `.vms/<i>/pid` holds `air`'s process id, which is its group's,
  and `air` holds the file locked while it lives: the device is `Running`
  exactly that long. `devkit vm down` signals the group, and also kills a
  group whose leader is gone while the file still names it, so that a QEMU
  that outlived its `air` does not keep the device's SSH port.
- One build at a time uses `device/build/`, which is one directory for
  every device type: `devkit image` and `devkit device-images` hold an
  exclusive `flock` on `device/build/lock` from their first step to their
  last, and a second build waits for it.
- A run of `devkit vm up` owns `.vms/`. It makes the directory with an
  exclusive `mkdir`, or takes one that holds nothing but the file `lock`,
  and holds an exclusive `flock` on `.vms/lock` until it returns; it takes
  that lock without waiting, and a run that does not get it is refused with
  `devices-exist`. A directory that holds anything else is refused the same
  way and not changed. Only the run that holds the lock deletes the
  directory when it fails. `devkit vm down`, and no other command, waits
  for the lock before it looks for devices, so it sees every device of a
  run that was still starting; `devkit vm list` takes no lock. A `.vms/`
  without a device's directory is not `vm down`'s to delete, unless it
  holds nothing, or the lock file alone.
- `air --ssh-port` forwards the next free port when the one it is given is
  taken, and tells nobody. `devkit vm list` names a device's port by its
  index, so `devkit vm up` binds each port from 2222 to 2221 + N before it
  creates anything, on every address, where QEMU listens, and on the
  loopback address, with `SO_REUSEADDR` as `air` asks, and refuses with
  `port-in-use` when one cannot be bound.
- `devkit` exits 2 for a mistake in how it was called and 1 for a failure.
  Through `make` these codes are not the caller's to read: `make` exits 2
  for any target that failed and prints its own `make: *** ...` line after
  `devkit`'s. A caller that needs the code runs `bin/devkit`.

What the first devices booted from the image showed (2026-12-11, on macOS
on Apple silicon), and what the image does about it:

- QM is started by its own launcher, `qmc`, which reads JSON from
  `/etc/qmc.conf.d/*.conf`; there is no Podman container named `qm` on the
  host. The image's drop-in is JSON with two `mounts`, the seed's with the
  option `ro`, and a command is run in QM with `qmc exec -- <command>`.
- QM's SELinux policy lets a container of QM connect to a socket and read a
  file of the host only when they carry QM's own types (`ipc_var_run_t`,
  programs of the type `ipc_exec_t`), which a manifest cannot give the host
  agent, its socket or the seed. The image is built with
  `image.selinux_mode: permissive`: the policy logs what it would deny and
  denies nothing. An enforcing image needs a policy module for the host
  agent and the seed. (Superseded: the image is enforcing with the fleet's
  policy module since
  [ADR 38](38-make-qm-images-enforcing-with-a-policy-module-of-the-fleet.md).)
- The kernel's last console, which `/dev/console` is, is the display
  (`console=ttyAMA0 console=tty0`). The unit that writes `fleet-device
  did=<machine id>` writes it to every console the kernel lists in
  `/sys/class/tty/console/active`, so that it reaches the serial log.
- A QEMU device has no real-time clock the kernel reads: it starts at the
  time the image was built and trusts no certificate issued after that. The
  image installs `chrony` and enables `chronyd`, which sets the clock from
  the public NTP pool a few seconds after the network is up.
- The builder's osbuild (196, in automotive-image-builder 1.3.10) fails the
  first build after a file of the image changed with
  `ValueError: Unknown pipeline '<id>'`, and builds the image when it is
  asked again with nothing changed; this was seen twice, with the same
  pipeline id, and the build after it passed both times. `devkit` runs the
  builder's `build` once more when it failed and the end of its output holds
  `Unknown pipeline`, and says so in a line of its own. Any other failure,
  and a second one, is reported as `build-failed`.

## Consequences

- The builder is called twice, and a first build also builds the build
  container. The image is a bootc system, and `localhost/fleet-device-<type>`
  in Podman's storage is the container image it was made from.
- A disk image has no label. The label is on the container image, which is
  what a registry and a release see; the device reads its type from the
  file.
- The seed's three file names fit the 8.3 names of a FAT drive; a longer
  name added later has to be checked on macOS.
- The criteria of the package that name `-d`, `--define`, the variable
  `device_type` and the shared directory on macOS are met as this record
  says, not as they are written.
