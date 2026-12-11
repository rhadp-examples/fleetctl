# 11. Build only device types that are image names

Status: accepted (2026-12-11, repair of issue #15, package `08_device_image`)

## Context

A device type is a name of the catalog: 1 to 63 characters of `a-z`, `0-9`,
`.`, `_` and `-`, starting with a letter or a digit. `devkit` puts the
device type, unchanged, into the names of its container images:
`localhost/fleet-device-<type>:latest` for `devkit image`, and
`<registry>/<namespace>/<type>-os:<version>` for `devkit device-images`.

One part of a container image's name is letters and digits separated by one
`.`, one or two `_`, or any number of `-`. Some names of the catalog are no
such part: `a.`, `a_`, `a-`, `a..b`, `a.-b`, `a___b`. For these the builder
or Podman refused the image's name after the programs were built, `devkit`
reported `build-failed`, and `devkit image` deleted the device type's
earlier image, as it does for any build that fails.

The two ways out were to refuse such a device type, or to map a device type
to an image name. A mapping changes the names the package gives the images
of a release, which the fleet's releases name, and two device types could
map to one name.

## Decision

- `devkit` refuses, with `invalid-device-type` and exit code 2 and before
  anything is built, a device type that is a name of the catalog but cannot
  be part of the name of a container image (`CheckDeviceType` in
  `internal/devkit/devkit.go`). Every command that takes a device type
  refuses it: `image`, `device-images` and `vm up`.
- The names of the images do not change, and neither does the catalog's rule
  for a name: the fleet service still accepts such a device type. `devkit`
  builds no image for it.

## Consequences

- No device type that could be built before is refused now: the refused
  ones failed in the build.
- `devkit` is narrower than the package's criterion for a device type, which
  names the catalog's rule alone
  (`docs/errata/08_device_type_image_names.md`).
- `--version`, `--namespace` and `--registry` of `devkit device-images` are
  still passed on unchecked; a value an image name cannot hold fails in the
  build, with `build-failed`.
