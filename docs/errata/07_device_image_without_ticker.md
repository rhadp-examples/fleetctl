# 07_device_components: the demo workload is no longer built

The package puts the demo workload `ticker` into the Rust workspace under
the one quality command (REQ-1, REQ-2, task 1) and into the device image.
[ADR 32](../adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)
records the decision that changes this.

What the code does: `crates/ticker` is excluded from the Cargo workspace
(`exclude` in `Cargo.toml`), so `cargo build`, `cargo clippy` and `cargo
test`, and with them `make build` and `make check`, neither build nor check
it, and REQ-2's criteria are no longer checked by anything that runs. The
device image holds no `ticker`, and no image of it is built. Its code and
its units under `device/units/` stay in the tree, unchanged, until they move
to a repository of examples.

The package's checks that start devices with `make image` and `make vm-up`
and stop them with `make vm-down` are unlinked with the other
booted-device checks ([the project-wide errata](device_image_without_devkit.md)).

Everything else the package says holds: the workspace, the device-state
service, the host agent and its boundary, and the QM agent.
