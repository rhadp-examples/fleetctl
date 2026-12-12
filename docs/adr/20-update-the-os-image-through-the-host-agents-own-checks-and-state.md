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
only when the package was built. For issue 33, `bootc switch`, `bootc
rollback` and a power cut were run by hand on two such devices, one of them
rebooted into a second image; the host agent's and the QM agent's own
handling of what they showed was run against stand-ins. For issue 32, a
booted-device check runs an update that ends `Updated`, a roll back on
request and the rollback after a failed check.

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

**A roll back request never runs `bootc rollback` while the rollback image
is queued.** `bootc rollback` toggles: run twice, it queues the booted image
again, and the activation that follows boots the same image and reads as
`boot-failed`. The update a host agent holds does not survive its restart,
so it also reads `status.rollbackQueued` of `bootc status --json` and
answers `ReadyToActivate` without running anything when that is true. The
flag is the host agent's own business and no part of the status on the
link; a status without the key reads as false.

**A reboot that could not be confirmed leaves the pending record.** When
`systemctl reboot` fails or hits its limit, the update is `ReadyToActivate`
again in memory, so that activate can be asked again, and the state file
keeps `pending`: the host may reboot all the same, and an image that boots
without the record would run with no check and no rollback. `pending` goes
only once a host agent that started has seen what is booted, or the update
has ended.

**The boot id tells an image that failed to boot from one that was never
booted.** With `pending` on disk and the image from before booted, both
look alike in bootc's status: bootc still lists an image the bootloader
gave up on as staged. Activate therefore writes the host's boot id
(`--boot-id-file`, default `/proc/sys/kernel/random/boot_id`) into
`pending`. A host agent that starts in that same boot clears `pending` and
tells the image `ReadyToActivate` when bootc still boots it next, and no
update when it does not; in another boot, or with a boot id that is not
known then or now, the image is `RolledBack`, `boot-failed`, as before. The
test helpers pass a boot-id file of their own, and their reboot changes it.

**A pending image is not left when the host booted a third one.** After a
reboot that could not be confirmed, another image can be staged in the
pending one's place, and a reboot nobody asked the host agent for boots
that one. An image that fails to boot leaves the host on the image from
before, so a host agent that starts in another boot on an image that is
neither the pending one nor the one booted then clears `pending` and tells
no update: the pending image was never booted, is not `RolledBack`, and can
be asked for again. With either digest unknown, the image is `boot-failed`
as before.

**A refused activate is asked again; a refused stage or roll back is not.**
The QM agent reports a refused activate as `Failed` with the refusal's
message for that round, and keeps nothing of it: while the host agent still
tells the digest `ReadyToActivate` and the mode is `automatic`, a later
round sends activate again. `bootc-unavailable` from one slow `bootc
status`, or `state-not-written`, would else hold a staged image back until
a desired state is taken in again, 900 s by default. A refused stage or
roll back says something of the image itself and stays until then.

**One check of a pinned reference, used by both agents.** `hostlink::pinned`
is the one function; each agent still calls it for itself.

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

**A device that is `Offline` with its OS update `Activating` does not
rest.** `fleetctl fleet set --wait` and the MCP `wait_seconds` took every
`Offline` device as resting. A device is `Offline` 180 s after its last
report, and a reboot into an image that does not boot, or whose check runs
its 300 s, keeps a device away longer than that: the wait ended as done
with the OS update about to end `RolledBack`. Such a device now keeps the
wait going, whatever change its last report names, until it reports again
or the wait's seconds run out. No time is given to the reboot: the fleet
service does not know a device's check time, and a device that never comes
back is shown, wait after wait, as not done with its OS update
`Activating`, until it reports or is removed. An `Offline` device in any
other state still rests.

**A sixth operation on the host link drops what is queued for the next
boot.** A desired state that returns to the booted image, or names none,
left the image staged for the one before it queued: any reboot booted it.
The QM agent now sends `drop`, resource 6, in that round, and for a rollback
image that is queued as well. Package `07_device_components` gave the link
five operations, and this package's PRD says "no sixth"; a stage request for the booted image could not stand in, as a
desired state without an image names nothing to send.

**`bootc rollback` is what drops.** bootc 1.17.5 has no command that drops a
staged image. On a booted device `bootc switch` to the booted image was
refused ("Target image has the same fs-verity digest as the existing Booted
deployment") and left the staged image; a reference that cannot be pulled
failed alike; removing `/run/composefs/staged-deployment` did not keep the
host from booting the image. `bootc rollback` discarded the staged image
and queued the rollback image, a second one undid that ("Reverting queued
rollback state", `bootOrder: default`), and the host booted its own image
at the next reboot. So a queued rollback image is taken back with one run
and a staged image with two. Without a rollback image `bootc rollback`
fails ("No rollback available") and the staged image stays: the drop is
refused with `no-rollback-image`.

**The state file names what is queued, and a boot into it is checked.**
Because a staged image cannot always be dropped, and a host can reboot at
any time, the host agent writes the image a stage or a roll back request
queued to its state file as `staged`. Started on that image without having
asked for the reboot, it checks it as after an activation and leaves it the
same way. Started on another image, it tells the queued one
`ReadyToActivate` while bootc still boots it next, also after a reboot, and
never `boot-failed`: after a power cut the device listed its staged image as
staged in the next boot, exactly as it lists one the bootloader gave up on,
so nothing tells the two apart for a reboot the host agent did not ask for.
A host agent that restarts therefore knows its staged image again, and the
QM agent no longer stages it a second time.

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
- Not covered by a test: the `bootc-unavailable` and `state-not-written`
  refusals of the host agent itself, a state file that cannot be written,
  and a `bootc rollback` that fails.
- On a device that never updated, a staged image the desired state no
  longer names stays staged, since bootc has no way to drop it there. A
  reboot nobody asked for boots it, and the host agent checks it. An image
  that passes then runs until the QM agent has the host roll back to the
  desired one, which is the rollback image by then: two reboots nobody
  wanted. One the bootloader gives up on leaves no record: the host is back
  on its image, and the image is `ReadyToActivate` again.
- Between the two `bootc rollback` of a drop the rollback image is queued.
  A host that loses power just then boots it; the state file names the
  staged image at that moment, not the rollback image, so that boot is not
  checked.
- After a power cut bootc still lists a staged image as staged. A host
  agent that had asked for the reboot, and was cut off before it, therefore
  still tells the image `RolledBack`, `boot-failed`, in the next boot,
  though the host never tried it.
- The host agent and the QM agent with the drop operation were not run on a
  booted device.
- Not observed on a booted device: `rollbackQueued` after a `bootc
  rollback`. The booted-device check sees the one `bootc rollback` of a roll
  back request take the host to its rollback image, and the boot id change
  with every reboot, but no host agent restarts there between the two.
- The host agent's unit passes none of the new options; a device runs with
  `skopeo`, `/var/lib/host-agent`, `/proc/sys/kernel/random/boot_id`, 5 s
  and 300 s.
- The booted-device checks of the apps name an OS image no registry holds,
  so their devices report the OS update `Failed`, `pull-failed`; those checks
  leave the target `os` out of what they compare.
