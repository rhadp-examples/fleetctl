# 19_host_metrics_image_option: two manifests in place of devkit's merge

The package has devkit take `HOST_METRICS` (`--host-metrics`) in `make
image` and `make device-images`, and build an image with the option from a
manifest it writes by adding the fragment `host-metrics.aib.yml` to the
repository's manifest (ADR 29). devkit is gone;
[ADR 32](../adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)
records the decision.

What the code does: the repository holds two complete manifests,
`device/manifests/device.aib.yml` and `device-host-metrics.aib.yml`, the
second being the first with the host's Performance Co-Pilot added, as the
merge produced it. `make image` and `make device-image` (which replaces
`make device-images`) build from the second with `HOST_METRICS=on` and from
the first with `off` or without the variable (REQ-1.1, 1.2, 1.4). The
Makefile refuses any other value, an empty one too, before anything runs,
with its own message naming `HOST_METRICS` (REQ-1.3); there is no `devkit:
invalid-host-metrics` and no exit code of devkit's. The fragment and
`device/build/device.aib.yml` no longer exist, and `metrics-keeper` comes,
with the host's other programs, out of `ghcr.io/rhadp/host-programs`.

The checks on a booted device that build an image with the option build
only with `-tags booted`
([the project-wide errata](device_image_without_devkit.md)).

What the image holds with and without the option (REQ-2 to REQ-4) holds as
the package says.
