# 09_device_link: the checks on local devices

The package's checks of a device that enrolls and connects run on devices
started with `make vm-up`, listed with `make vm-list` and run by `make
e2e-device`. Those targets are gone, and the checks build only with
`-tags booted`
([ADR 32](../adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md),
[the project-wide errata](device_image_without_devkit.md)).

A device for such a check by hand is booted with `make vm-run
DEVICE_TYPE=<type>`, which gives it the seed of the local fleet service as
`make vm-up` did; its DID is in `fleetctl enrollment list`.

Everything the package says of the broker, the fleet service, the host
agent and the QM agent holds.
