# 20. Update the OS image through the host agent's own checks and state

Status: accepted (2026-12-12, package `12_os_image_updates`)

## Context

The host agent now stages, activates and rolls back the bootc OS image at
the QM agent's request, checks a new image after the reboot, and leaves one
that fails. The package says what happens; several things of how were
decided while it was built, some of them against the package's text. `bootc
switch`, `skopeo inspect` and the bootloader's fallback were run on devices
booted from the image of `demo-a` (bootc 1.17.5, ukiboot 0.2.2); `bootc
rollback` and an activation that ends `Updated` were run against stand-ins
only.

## Decision

**The update is a module of its own beside the reading of the OS.**
`crates/host-agent/src/os.rs` reads `bootc status` and QM's state, as
before; `update.rs` holds the update's state machine and `state.rs` the
state file. The QM agent's part is `crates/qm-agent/src/os.rs`.

**A reference is pinned only when nothing in it can be read as an option.**
Beyond `<repository>@sha256:<64 lowercase hex>`, the repository begins with
a letter or a digit and holds only letters, digits and `.`, `_`, `-`, `/`,
`:`. Anything else is `not-pinned`, a payload that names no image included.

**A host without a device type asks no registry.** It fails the stage with
`type-mismatch` without running `skopeo`, so that an unreadable label cannot
turn that outcome into `pull-failed`.

**`busy` is sent as an RPC error.** `up-rust` 0.9.0 has no
`ServiceInvocationError::Aborted`; the refusal is `RpcError` with the status
`ABORTED`, and the host agent's listener passes that status through.

**`ReadyToActivate` is `bootc switch` exiting 0.** bootc's status is not
read again to confirm the staged slot.

**Stage, activate and roll back answer the same thing, the update.** The
activate answer is `{"state":"Activating","digest"}`, not the state alone.

**`rolled_back_digest` is a key of the status, beside `os_update`.**
`os_update` may be about another digest while the record still holds.

**A roll back request does not boot the image the host left.** After a
failed check that image is the rollback slot; the request is refused with
`rolled-back`, as a stage request for it is.

**A read status without a list of apps names no apps.** Only a host agent
that got no request at all since its start fails the check with
`qm-agent-not-connected`; one that was asked without `platform_apps` takes
the QM agent to report no apps.

**More refusals than the package names.** Activate and roll back are
refused `UNAVAILABLE`, `bootc-unavailable`, while bootc does not tell the
booted image; activate `INTERNAL`, `state-not-written`, when the state file
cannot be written; a `bootc rollback` that fails on request ends `Failed`,
reason `rollback-failed`.

**`Updated` is not kept across a restart.** The state file holds what is
pending and what was left. The QM agent therefore compares the desired
digest with the booted one before it asks for anything.

**The answer goes out before the reboot by construction.** The reboot is
started only after the transport has taken the answer; no test observes the
order of the two.

**The bootloader counts the boots, and it counts to 7.** The device image's
bootloader gives a new deployment 7 tries, not the 3 the package assumes.
Nothing in the repository sets that number, and this package does not
change the image's boot set-up. The booted-device check asserts the return
to the first image and the report, not the count.

**An OS image comes from the image builder.** On this image `bootc switch`
refuses an image layered with `podman build` (its UKI's composefs digest no
longer matches). The booted-device check builds its second image with the
builder, from a copy of the manifest in the ignored `device/build/`.

**The QM agent sends one request per round with the host agent.** The round
is the one that reads the status, every `--poll-interval-seconds`. The
round that sends activate still reports `ReadyToActivate`; the next reports
`Activating`. A request that was not answered is reported as `Staging` and
sent again.

**The inventory's `os_update` always has four keys.** `state`, `digest`,
`reason` and `failed_checks`; the digest is null for a reference that names
none. While the host cannot read its OS, the update is `Failed` with the
host's reason and nothing is asked.

**An inventory names a change only with that change's OS update.**
`desired_change` is the smallest of the change taken in, the apps' report
and the OS report, as
[ADR 16](16-apply-app-revisions-with-qms-own-programs-and-report-them-from-the-inventory.md)
has it for the apps: a wait cannot rest before the update is in the report.

**An image the host staged without telling an update is asked for again.**
The package does not say; a host agent that restarted has forgotten the
update, and only a stage request makes it `ReadyToActivate` again.

**A refused inventory holds back the ones after it.** While an inventory the
broker did not take is owed, a change waits for the resend after 5 s.

**The wait's tests are where the earlier ones are.** `cmd/fleetctl` and
`internal/mcpserver`, not `internal/cli`
([ADR 14](14-report-and-reconcile-over-the-devices-one-topic-pair.md)).
`Blocked` is no resting state of the OS update: only an app waits for a
newer OS image.

**The shared test helpers give every host agent stand-ins and a state
directory.** `testkit::Device` and `test/device` pass `--skopeo` and
`--state-dir` inside the test's directory, and keep a second directory of
recording stand-ins for the host's `bootc`, `systemctl` and `skopeo`. Their
release helpers name the booted digest as the OS image, so that a release
asks for nothing but its apps.

## Consequences

- A device falls back after 7 failed boots, about 2 min 20 s on a QEMU
  device, where the package's goal says 3.
- An index digest that differs from the digest bootc names for the booted
  image would read as `boot-failed` on a device that runs the new image. On
  the booted device the staged `imageDigest` was the pushed digest.
- Not run on a booted device: `bootc rollback`, the check after a reboot
  that passes, and the rollback after one that fails.
- Not covered by a test: a `systemctl reboot` that fails, the
  `bootc-unavailable` and `state-not-written` refusals, and a `bootc
  rollback` that fails.
- The host agent's unit passes none of the new options; a device runs with
  `skopeo`, `/var/lib/host-agent`, 5 s and 300 s.
- The booted-device checks of the apps name an OS image no registry holds,
  so their devices report the OS update `Failed`, `pull-failed`; those checks
  leave the target `os` out of what they compare.
