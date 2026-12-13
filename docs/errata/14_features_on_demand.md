# 14_features_on_demand: where the code differs from the package's text

The package's requirements and what the code does differ in these points.
[ADR 22](../adr/22-install-features-through-the-app-reconciler-and-the-fleets-work-out.md)
records the decisions.

**The path's end.** The path ends with `fleetctl device show` showing no
feature after the revoke, while the signal `accessory=connected` is still
set. The release still lists the feature, so the device asks for it, is
refused, and lists it as `NotEntitled`, with nothing installed, until the
signal turns off. The path's test asserts "no installed feature": no entry,
or a `NotEntitled` entry without a revision and a unit state.

**A remove of a feature that was not added.** It answers 200 as the package
says, and is recorded in the audit log as the request it was, not as
`feature.remove`: the audit middleware records every change request that is
answered 2xx.

**The release in force for a device.** An add to a device is checked against
the release of its stored desired state, which is the previous one while a
condition keeps the desired state from being worked out.

**A feature whose config file cannot be rendered.** The package does not
say what becomes of it. A feature the device gets is rendered as an app is:
the device keeps the desired state it had, with a `render-error`, also when
it gets the feature by an entitlement alone.

**The condition's type.** `UnknownFeature`, as the package spells it; the
other condition types are kebab-case.

**The refusal's message.** The response to a refused feature request has the
status PERMISSION_DENIED and the JSON payload `{"message": "not-entitled"}`.
The agent decides by the status alone. A request whose payload is not
`{"feature": <name>}` is answered INVALID_ARGUMENT, and one for a DID no
device has NOT_FOUND.

**`feature_add` and `feature_remove`.** One tool each, over the fleet's and
the device's endpoint: a call names exactly one of `fleet` and `device`.

**An update of a running feature.** A later revision of a feature that runs
restarts it and is held in update mode `safe` as an app's restart is, under
`app-<name>-<revision>`, kind `app`. The package names only the stop of a
feature that left as a pending change.

**A start by signal.** It is not health-checked: the feature is `Active`
once `systemctl start` succeeded. A feature installed because its signal
turned on is put in place without a start and then started the same way.

**Unknown signals.** While the host agent or the device-state service does
not answer, no feature is started or stopped.

**`Pending`.** Beside `offline` it has the reasons `installing`,
`os-too-old` and `os-version-unknown`. `offline` also covers a request the
fleet service did not answer within 5 s.

**The inventory's entry.** `update`, `unit_state` and `health` are left out,
not null, for a feature of which nothing is installed.

**The stop of a staged feature.** A removal issues `systemctl stop` for
every feature with a unit of the agent's, also for one that was never
started.

**Within 10 s.** A start or a stop by signal happens in a reconcile, and
reconciles run one after the other: it is later than 10 s while an image is
pulled for another app or feature.

**The tests' places.** The checks the package puts in
`internal/cli/feature_test.go` are in `cmd/fleetctl/features_test.go`, which
runs the built `fleetctl`. The QM agent's tests have no broker: they stand in
for the fleet side through `features::Fleet`, and "an inventory is sent" is
asserted by `test/device/features_test.go`. "One request over 10 s" and "no
request is sent" are asserted over 400 ms on an agent whose pause before a
repeated request is 50 ms.
