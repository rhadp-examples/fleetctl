# 08_device_image: the device image without devkit

The package has devkit build the device image, the images a release names,
and start, list and stop devices in QEMU. devkit is gone;
[ADR 32](../adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)
records the decision. Where the requirements say "THE devkit SHALL", read
the Makefile's targets below.

**REQ-1, building the image.** `make image DEVICE_TYPE=<type>` runs
`device/bin/auto-image-builder.sh build --target qemu <manifest>
localhost/fleet-device-<type>:latest images/<type>-<arch>.qcow2` (a bootc
build, as ADR 10 has it, not `-d build`), labels the container image
`device.type=<type>` and prints the disk's path. The programs it adds to
the host are copied out of `ghcr.io/rhadp/host-programs`, which GitHub
Actions builds, not built from `device/Containerfile`, which is gone. It
refuses a missing or unusable `DEVICE_TYPE` (REQ-1.5, with ADR 11's rule),
a missing Podman and a rootless one; the image builder's script refuses to
run inside a container. A failed build deletes the disk (REQ-1.4).

**REQ-2.2, what QM holds.** QM holds the QM agent's image alone, taken from
`ghcr.io/rhadp/qm-agent:latest`, and its quadlet unit. There is no
`ticker`. The rest of REQ-2 holds.

**REQ-3, the images a release names.** `make device-images` is replaced by
`make device-image DEVICE_TYPE=<type> NAMESPACE=<ns> TAG=<tag>`, which has
the cluster's build service build the OS image with caib and push it as
`<registry>/<ns>/<type>-os:<tag>`, with its disk as `<type>-os-disk:<tag>`;
the Makefile labels the OS image `device.type=<type>` and `version=<tag>`
and pushes it again. `TAG` takes the place of `VERSION` and has a default,
the short commit id. No image of `ticker` is built or pushed, and the JSON
printed is `device_type`, `os_image` (repository, digest) and `disk`. A
refused push is reported by Podman's own message (REQ-3.4).

**REQ-4 and REQ-5, devices in QEMU.** `make vm-up`, `make vm-list` and
`make vm-down` are replaced by `make vm-run DEVICE_TYPE=<type> [VM=<name>]
[SSH_PORT=<port>]`, which boots one device in the foreground from its own
copy of the disk under `.vms/<VM>/`, with a seed of the local fleet
service's URL as the device reaches it, its CA certificate and one token
`fleetctl` creates (REQ-4.1 for one device, REQ-4.5). Several devices are
several runs with different `VM` and `SSH_PORT` (REQ-4.2). It refuses a
missing `qemu-system-<arch>` or image (REQ-4.4 in part); it does not ask
the fleet service's `/readyz`, refuse an earlier run's devices or a count
(REQ-4.3), or stop a device whose `air` ends early (REQ-4.6). There is no
list of devices (REQ-5.1, REQ-5.2); a device ends with its terminal, and
`make clean` deletes `.vms/` (REQ-5.3 in part).

**REQ-6.3, the booted checks.** `make e2e-device` is gone; the checks that
build an image and boot devices build only with `-tags booted`, and nothing
runs them.

REQ-2 (but 2.2) and REQ-6.1 and 6.2 hold as the package says.
