# 38. Make QM images enforcing with a policy module of the fleet

Status: accepted (2026-12-15)

## Context

The device image was built with SELinux permissive
([ADR 10](10-build-the-device-image-as-aib-builds-a-bootc-image.md)): QM's
policy lets a container of QM reach the host only through programs and
sockets of QM's own types, and the app agent connects to the host agent's
socket and reads the device's seed. On a permissive device the policy
(`automotive`) logged exactly three denials, all for `qm_t`:

- `write` on the `sock_file` `/run/hostlink/hostlink.sock` (`var_run_t`);
- `connectto` on a `unix_stream_socket` of the host agent
  (`unconfined_service_t`);
- `read` and `open` on the seed in `/var/lib/fleet/seed` (`var_lib_t`).

The device's policy has `secure_mode_policyload` on: no module is loaded
once it runs, not even in permissive mode. A manifest of the image builder
can set the mode, the policy and booleans, and no rule or file context.

## Decision

**A policy module of the fleet's own, in a package.** `device/selinux/fleet.cil`
gives `/run/hostlink` and `/var/lib/fleet/seed` types of their own,
`fleet_hostlink_t` and `fleet_seed_t`, and lets `qm_t` search and read
them, write the socket, and connect to the host agent: the three denials,
no more. The host agent still runs unconfined; the connection is narrowed
to it by the socket's type. A domain of the host agent's own is later
work. The package `fleet-selinux` (`device/selinux/fleet-selinux.spec`,
noarch) installs the module into the policy in its `%post` with
`semodule -n`, during the image's build: the policy is built, not loaded.

**Labels from the policy.** systemd labels `/run/hostlink` when it makes it
for `host-agent.service` (`RuntimeDirectory=`), and the socket takes the
directory's type. `copy-seed` runs `restorecon -R` on the seed's
directory after it makes it at every boot, so that a device updated from an
image without the module is relabelled; what it copies in takes the
directory's type.

**The package comes from an RPM repository in an image.**
`containers/fleet-rpms` builds the package and its repodata into an image
`FROM scratch`; GitHub Actions pushes it as `ghcr.io/rhadp/fleet-rpms` on
`main`, for arm64 and amd64 like the other images, with
`.github/workflows/build.yaml`. Podman pulls the image of its own platform
and records that image's digest, not the index's, and the repository in
both is the same. The manifests list `fleet-selinux` and no repository:

- `make device-image` gives caib the image, `--extra-repo
  oci:ghcr.io/rhadp/fleet-rpms:latest@sha256:<digest>`, pinned by the
  digest Podman pulled when the build began. The cluster pulls the image,
  so it is public.
- `make image` copies the repository out to `device/build/rpms` and gives
  aib `--extra-repo file:///host/device/build/rpms`.
- `FLEET_RPMS=build` has `make image` build the image from the working tree
  instead, to try a change of the policy before it is merged.

No RPM repository is hosted: a registry already holds the images, and the
package travels as one more.

**Enforcing by default, permissive on request.** The manifests no longer set
`selinux_mode`. The Makefile passes `--define selinux_mode=$(SELINUX)` to
aib and caib; `SELINUX` is `enforcing` unless set to `permissive`.

## Consequences

- An image of the fleet without the package cannot run the app agent while
  enforcing. Images built before this change stay permissive; an OS update
  to an enforcing image changes `/etc/selinux/config` with it, since no
  device changes that file.
- A change to what QM's apps or the app agent reach of the host needs a rule
  in `fleet.cil`, a new image of the repository, and a new OS image.
- The repository image has to be public before `make image` or `make
  device-image` can pull it.
