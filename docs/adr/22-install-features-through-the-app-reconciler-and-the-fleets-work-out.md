# 22. Install features through the app reconciler and the fleets work-out

Status: accepted (2026-12-12, package `14_features_on_demand`)

## Context

A release lists features, apps of class `feature-on-demand`, and a device
gets one when an operator adds it to the device or to its fleet, or when the
device holds an entitlement for it. The package says what happens; several
things of how were decided while it was built, some against its text.

## Decision

**A remove that removed nothing is recorded as the request it was, not as
`feature.remove`.** `DELETE /api/v1/fleets/<name>/features/<feature>` and the
same under `/devices/<did>` answer 200 with `{"feature"}` whether the feature
was added there or not. Only a remove that deleted an add is named
`feature.remove` on `fleets/<name>/features/<feature>` or
`devices/<did>/features/<feature>`. The other is not left out of the audit
log: the audit middleware records every request under `/api/v1` that may
change state and is answered 2xx, and a handler cannot take its request out
of that. Its entry carries the request's method with its route as the action
and its path as the resource, as every request does that no handler named.

**An add is checked against the release of the stored desired state.** The
release in force for a fleet is the fleet's own `release`; for a device it is
the release of its desired state as it is stored, which is what the device is
given. A device whose desired state could not be worked out again (a config
file that does not render, a fleet conflict) keeps the release it had, and an
add is checked against that one. The check and the add are two transactions:
a release that changes between them gives the device the condition
`UnknownFeature`, as any add does whose release no longer lists its feature.

**A tool over two endpoints names both paths, and so does its command.** An
`mcpserver.Action` has `OrPath` beside `Path`. Each of the two paths has
exactly one segment the other lacks, an optional string argument, and a call
carries exactly one of the two, which chooses the endpoint; neither or both
is 400 `invalid-request` naming both, and nothing is sent. The registry
refuses an action whose two paths do not differ so. The command's
annotations carry `or_path` beside `path`, and the parity test compares both.

## Consequences

- The audit log holds an entry for a remove of a feature that was not added.
  It is told from a remove that removed one by its action.
- `feature_add` and `feature_remove` name their target `fleet` or `device`,
  where the other tools of a fleet or a device say `name` or `did`.
