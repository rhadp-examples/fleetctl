# 07_device_components: the demo workload is no longer built

The package puts the demo workload `ticker` into the Rust workspace under
the one quality command (REQ-1, REQ-2, task 1) and into the device image.
[ADR 32](../adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)
records the decision that changes this.

What the code does: `ticker` is not in the Cargo workspace, so `cargo
build`, `cargo clippy` and `cargo test`, and with them `make build` and
`make check`, neither build nor check it. The device image holds no
`ticker`. Since
[ADR 34](../adr/34-keep-the-example-scenarios-and-their-workloads-in-examples.md)
its code is `examples/crates/ticker`, in the examples' own Cargo workspace,
whose `make -C examples check` checks REQ-2's criteria again, and its unit
is `examples/os/units/ticker.container`, which the examples' OS image
carries in QM; `crates/ticker` and `device/units/ticker*` are gone.

The package's checks that start devices with `make image` and `make vm-up`
and stop them with `make vm-down` are unlinked with the other
booted-device checks ([the project-wide errata](device_image_without_devkit.md)).

Everything else the package says holds: the workspace, the device-state
service, the host agent and its boundary, and the QM agent.
