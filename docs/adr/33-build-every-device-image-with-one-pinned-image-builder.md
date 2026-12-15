# 33. Build every device image with one pinned image builder

Status: accepted (2026-12-15)

## Context

A device is booted from the disk `make image` builds locally, and updated
to the OS image of a release, which `make device-image` has caib build on
the cluster ([ADR 32](32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)).
The two ran different image builders: `make image` the image
`quay.io/centos-sig-automotive/automotive-image-builder:latest`, for aib's
default distro, and caib the builder it names by default, 1.3.8, for
`--distro autosd`.

On 2026-12-15 `latest` was aib 1.3.10, for the default distro
`autosd10-sig`. Its image boots with the Aboot layout on composefs
(`bootc status`: `bootType` `Aboot`, `bootloader` `ukiboot`); caib's 1.3.8
built an ostree image (`ostree.bootable=true`). Every device of the local
walk-through then failed the update to the release's OS image: the pull
succeeded and `bootc switch` refused it with `Cannot switch between aboot
and non-aboot boot layouts`, which the host agent reports as `failed`,
reason `pull-failed`.

## Decision

Both builds use one image builder and one distro, the Makefile variables
`AIB_IMAGE` (`quay.io/centos-sig-automotive/automotive-image-builder:1.3.8`)
and `DISTRO` (`autosd`). `make image` runs the wrapper with `-c
$(AIB_IMAGE)` and gives `build-builder` and `build` `--distro $(DISTRO)`;
`make device-image` gives caib `--aib-image $(AIB_IMAGE)` and `--distro
$(DISTRO)`. 1.3.8 is caib's default and a tagged release; `latest` moves,
and the 1.3.10 it was had no tag of its own.

## Consequences

- A device of `make image` and an OS image of `make device-image` from the
  same variables share their boot layout, so a release's update can be
  staged.
- A device built before this change, with 1.3.10, cannot take an OS image
  of 1.3.8, nor the other way round: its disk is built again with `make
  image`, and it enrolls anew.
- Moving to another builder is a change of `AIB_IMAGE`, for both builds at
  once; devices built with the earlier one are built again unless the two
  versions build the same boot layout.
- The builder container aib makes for the disk step is named after the
  distro (`localhost/aib-build:<distro>`), so one built for the default
  distro of an earlier `latest` is not reused.
