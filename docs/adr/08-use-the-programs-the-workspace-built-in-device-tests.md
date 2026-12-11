# 08. Use the programs the workspace built in the device tests

Status: accepted (2026-12-11, package `07_device_components`)

## Context

The tests of the device programs start real programs: the host agent's
tests need `device-state`, and the QM agent's tests need `device-state` and
`host-agent`. Cargo gives a test the path of its own crate's programs
(`CARGO_BIN_EXE_<name>`) and of no other crate's; artifact dependencies,
which would, are not stable.

The first version of the shared helper ran `cargo build -p <crate> --bin
<name>` from inside the test process. That build inherits the variables
cargo sets for a test, does not match the build that started the test, and
each rebuilt what the other had built: about 20 s per test file, and a
rebuild of the whole workspace on the next `cargo test --workspace`.

`speca --gate full --clean-env` runs `make check` with an empty `HOME`.
Where Rust is installed with rustup, `cargo` then finds no toolchain,
because rustup keeps it under the user's home directory.

## Decision

- `testkit::program` (`crates/testkit/src/lib.rs`) returns
  `target/debug/<name>` as it is when it exists and is not older than any
  `Cargo.toml` or any file under a crate's `src/`. `cargo test --workspace`,
  which `make check` runs, has built every program before a test starts, so
  nothing is built twice.
- Only a program that is missing or older than a source, as after
  `cargo test -p <one crate>`, is built by the helper, once per test
  process, with the `CARGO*`, `RUSTC*`, `RUSTFLAGS` and `RUSTDOCFLAGS`
  variables removed, `CARGO_HOME` and `CARGO_TARGET_DIR` kept.
- A test asks `testkit::program` for every program but those of its own
  crate when it needs their compile-time path; `testkit::Device` starts
  `device-state`, `host-agent` and `qm-agent` for all of them.
- The clean-environment gate is run with `RUSTUP_HOME` and `CARGO_HOME`
  naming the installation. Nothing in the repository reads the user's home
  directory to find it.

## Consequences

- A program is as fresh as the newest source file's time says. A change
  that leaves no newer file, such as checking out an older commit, can
  leave an older program in place for `cargo test -p <one crate>`;
  `cargo test --workspace` always rebuilds.
- The helper builds the `debug` profile only. Tests run with another
  profile find or build `target/debug/<name>` all the same.
