# 12_os_image_updates: where the code differs from the package's text

The package's requirements and what the code does differ in these points.
[ADR 20](../adr/20-update-the-os-image-through-the-host-agents-own-checks-and-state.md)
records the decisions.

**Three failed boots.** The package has the device image boot the previous
image after the new one failed to boot 3 times. The image's bootloader
gives a new image 7 tries. The device returns by itself and reports
`RolledBack`, reason `boot-failed`, as the package says.

**A reference that is pinned.** Beyond the package's form, the repository
may hold only letters, digits and `.`, `_`, `-`, `/`, `:` and begins with a
letter or a digit.

**The activate answer.** It is the update, `{"state":"Activating","digest"}`,
where the package says `{"state":"Activating"}`.

**`rolled_back_digest`.** It is a key of the status and null without a
record, not a part of `os_update`.

**`busy`.** A stage request for another digest is refused while the first is
`Activating` too, and a roll back request while one is `Staging` or
`Activating`.

**Refusals the package does not name.** `bootc-unavailable` (`UNAVAILABLE`)
for activate and roll back, `state-not-written` (`INTERNAL`) for activate,
`rolled-back` for a roll back request whose rollback image is the one the
host left, and the reason `rollback-failed` of a `Failed` update.

**A host without a device type.** `skopeo` is not run; the update is
`Failed`, `type-mismatch`, and the log names both types as null.

**The inventory's `os_update`.** It always has the keys `state`, `digest`,
`reason` and `failed_checks`. A host whose OS cannot be read shows as
`Failed` with the host's reason.

**A desired state without an OS image, or with the booted digest.** The
package says it asks for nothing. While the host still has an image queued
for the next boot, the QM agent asks the host agent to drop it, with a
sixth operation of the host link, where the package's PRD says the host
agent takes five and no sixth; on a host without a rollback image, where
bootc cannot drop a staged image, the request is refused and the image
stays staged.

**A boot nobody asked for.** The package checks an image after the reboot an
activate request asked for. The host agent also checks one the host booted
without such a request, when it had queued that image itself.

**A wait and a device that is away.** The package counts an `Offline` device
as resting. One whose last report names its OS update `Activating` does not
rest: it is away for the reboot.

**The tests' places.** The wait's checks are in `cmd/fleetctl/fleets_test.go`
and `internal/mcpserver/wait_test.go`; the booted-device check is
`test/e2e/os_test.go`. The QM agent's checks of what it asks record the
requests on the socket, in the host agent's place.
