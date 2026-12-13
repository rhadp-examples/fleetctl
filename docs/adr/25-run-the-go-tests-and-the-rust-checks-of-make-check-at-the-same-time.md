# 25. Run the Go tests and the Rust checks of make check at the same time

Status: accepted (2026-12-13, repair of issue 49, package
`15_certificate_renewal`)

## Context

`make check` ran its six steps one after the other: `gofmt`, `go vet`,
`go test ./... -count=1`, then `cargo fmt`, `cargo clippy` and
`cargo test --workspace`. On the machine the gates run on, the Go tests took
58 s and the Rust tests 64 s, everything else under 2 s, and a full gate
131 s against a budget of 120 s.

Both suites spend most of that time waiting: for the programs they start,
for intervals, back-offs and timeouts that are the behaviour under test.
`go test` runs its packages at the same time and is as long as its slowest
one; `cargo test` runs its test programs one after the other. Neither suite
needs anything the other one writes: the device tests of Go
(`test/device`) and the tests of the Rust programs both use the programs
under `target/debug`, which either `cargo` call builds the same way, one
waiting for the other while it builds
([ADR 08](08-use-the-programs-the-workspace-built-in-device-tests.md)).

## Decision

- `make check` runs `gofmt` and `go vet` first, one after the other, and
  then two jobs at the same time: `go test ./... -count=1` in one, and in
  the other `cargo fmt --all --check`,
  `cargo clippy --workspace --all-targets -- -D warnings` and
  `cargo test --workspace`, one after the other.
- It exits non-zero when either job fails. A job that fails does not stop
  the other one: make waits for it and then fails.
- The targets `test`, `rust-fmt-check`, `rust-clippy` and `rust-test` stay
  as they are and can each be run alone.
- The tests themselves are not made shorter: their waits are what they
  check.

## Consequences

- `make check` takes as long as the longer of the two suites: 67 s where it
  took about 130 s.
- The lines of the Go tests and of the Rust checks come mixed in the
  output. A failure is read from one suite run alone, `make test` or
  `make rust-test`, where the mix hides it.
- The two suites share the machine. A test that holds only on an idle
  machine can fail under `make check` and pass alone; such a test is
  repaired, not the order.
- A first build, with nothing under `target/`, has `test/device` wait for
  `cargo test` to have built the workspace, or the other way round, before
  its tests start.
