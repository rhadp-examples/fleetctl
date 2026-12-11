# 08_device_image: device types that are no image names

The package's requirements say `devkit` refuses a `DEVICE_TYPE` that is not
given or is not a name of the catalog (1 to 63 characters of a-z, 0-9, `.`,
`_` and `-`, starting with a letter or a digit). The code refuses more.

What the code does: `devkit` also refuses, with `invalid-device-type` and
exit code 2, a name of the catalog that cannot be part of the name of a
container image: one that ends with `.`, `_` or `-`, or that separates
letters and digits by anything but one `.`, one or two `_`, or `-` (`a..b`,
`a.-b`, `a___b`).

Why: the device type is part of the names the package gives the container
images, `localhost/fleet-device-<type>:latest` and
`<registry>/<ns>/<type>-os:<v>`, and such a device type made the build fail
after the programs were built
(`docs/adr/11-build-only-device-types-that-are-image-names.md`).

Everything else the package says of a device type holds: the catalog's rule
for a name and the names of the images are unchanged.
