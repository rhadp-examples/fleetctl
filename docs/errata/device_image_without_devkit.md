# The device image without devkit and without the demo workload

devkit, the demo workload `ticker` in the device image, `device/Containerfile`
and the booted-device checks are gone or unlinked;
[ADR 32](../adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)
records why and what replaces them. The spec packages were written with
them and are not changed. This erratum says, across the packages, what of
their text no longer holds; packages
[07](07_device_image_without_ticker.md),
[08](08_device_image_without_devkit.md),
[09](09_local_devices.md) and
[19](19_host_metrics_manifests.md), whose own subject changed, have errata
of their own.

**Where a package names devkit,** read the Makefile: `make image` builds the
image locally with the image builder, `make device-image` builds and pushes
it on the cluster with caib, and `make vm-run` boots one device in QEMU.
`devkit image`, `devkit device-images`, `devkit devspace-image`, `devkit vm
up|list|down`, their make targets `device-images`, `devspace-image`,
`vm-up`, `vm-list` and `vm-down`, and devkit's typed errors and exit codes
do not exist.

**Where a package builds the device programs from `device/Containerfile`,**
GitHub Actions builds them from `containers/host-programs/` and
`containers/qm-agent/` and pushes them to `ghcr.io/rhadp`; a build of the
device image copies the host's programs out of the first and takes the
second from the registry.

**Where a package has `ticker` in the device image,** the image holds none:
QM runs the QM agent alone, and no image of `ticker` is built or pushed.
The behaviour of the QM agent towards an app of each class is unchanged; an
app a release names, `platform-bound` or not, is the release's own.

**Where a package's checks run on a booted device** (`make e2e-device`,
`FLEETD_E2E_DEVICE_TYPE`, a device image built by devkit and booted in
QEMU), those checks in `test/e2e` build only with `-tags booted` and no
target runs them. This holds for the booted-device checks of packages
`11_qm_app_updates`, `12_os_image_updates`, `13_safe_mode_approval`,
`14_features_on_demand`, `17_qm_metrics_collection` and
`18_metrics_recordings`; the checks of those packages with stand-ins
(`test/device`, the crates' tests, the fleet service's tests) run in `make
check` as before.

**Where a package says `make build` builds `bin/devkit`,** it builds
`bin/fleetd` and `bin/fleetctl` and the Rust workspace, without
`crates/ticker`.
