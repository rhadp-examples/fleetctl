# 13_safe_mode_approval: where the code differs from the package's text

The package's requirements and what the code does differ in these points.
[ADR 21](../adr/21-hold-disruptive-changes-on-the-devices-word-and-the-operators-stored-decision.md)
records the decisions.

**Who does it.** The criterion on a desired state that carries `force`
names the fleet service; its contract, and the code, name the QM agent,
which activates the changes and marks them.

**A removal.** The package lists two kinds of pending change, an app's
restart and a reboot. A removal that would stop or restart a running app,
which a device in safe mode holds since
[ADR 17](../adr/17-hold-a-removal-that-stops-or-restarts-an-app-in-safe-mode.md),
is a third: `app-<name>-removal`, kind `app`, summary `remove <name>`.

**A denied change's reason.** The package orders three reasons for a change
that waits. A change in `Denied` has `device-state-unavailable` or
`device-not-safe` by the same order, and `operator-denied` when the device
approves.

**What a report may list.** The fleet service takes an entry of `changes`
as a pending change only with an id of 1 to 300 characters of `A-Z a-z 0-9
. _ -` and the state `AwaitingApproval` or `Denied`, at most 256 per
report, each text cut to 256 characters.

**When a change is over.** A report ends the changes it no longer lists
only when it is for a desired state: one with `desired_change` 0, which an
agent sends when it starts, ends none.

**Within 10 s.** The QM agent reconciles one app at a time. A restart or a
removal that got its second approval, or a force, is activated when the
reconcile reaches it, which is later than 10 s while another app's image is
pulled or its health check is awaited.

**An id that is over.** The package keeps the ids a device listed until the
device is deleted, so that a decision on one is 409 `wrong-state`. Past 1024
ids per device the ones that are over are forgotten, and answer 404
`unknown-change`.

**The list's answer.** `{"approvals": [...]}` has `next_cursor` beside it
when there is a further page, as the other lists have, and takes `limit`
and `cursor`.

**A decision's body.** None, or `{}`; anything else is 400
`invalid-request`. A decision that cannot be stored is 503 `unavailable`.

**The audit entries.** The device and the change are in the entry's
resource: `approvals/<did>/<change>`, and for `approval.force`
`approvals/<did>/<id>,<id>,…`. `approval.force` names the changes in
`AwaitingApproval`, not the denied ones, which force leaves alone.
`approval.forced` has the user `device`.

**`force` in the body.** The JSON literals `true` and `false`; `false` is
taken as no force. Without `approvals:force` a forced update of a device or
a fleet that does not exist is 403 too: the permission is checked before
the name.

**`forced`.** The key is there only when true. A change both had approved
is not marked under a forced desired state, and a forced removal leaves no
entry that could carry the mark.

**`approvals` and `force` in the desired state.** `approvals` is always
there, `[]` for none; `force` only when true.

**The tests' places.** The checks the package puts in
`internal/cli/approval_test.go` and `internal/cli/wait_test.go` are in
`cmd/fleetctl/approval_test.go` and `cmd/fleetctl/fleets_test.go`, which run
the built `fleetctl`. The QM agent's test of the force check gives the
forced desired state a change number of its own, so that the second app is
staged after the first was activated.
