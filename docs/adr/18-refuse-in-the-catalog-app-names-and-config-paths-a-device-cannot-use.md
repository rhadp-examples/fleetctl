# 18. Refuse in the catalog app names and config paths a device cannot use

Status: accepted (2026-12-12, repair of issue 29)

## Context

The catalog held an app's name and a config file's path to nothing but not
being empty. The QM agent refuses, with `Failed`, reason `stage-failed`, a
name or a path that does not fit a unit
([ADR 16](16-apply-app-revisions-with-qms-own-programs-and-report-them-from-the-inventory.md)),
so an operator's mistake showed only when devices reported it, after the
release had reached a fleet. ADR 16 also left open what of `%`, `$`, quotes
and a backslash a path may hold: the agent lets them through, and systemd
and quadlet may read each of them specially in a `Volume=`.

## Decision

**The catalog refuses what the agent would refuse.** `POST /api/v1/releases`
answers 400 `invalid-request`, naming the field, for an app whose name is
not letters, digits, `.`, `_` and `-` of ASCII or begins with `.` or `-`,
and for a config file whose path is not absolute, names nothing, has a `.`
or `..` on its way, or holds a control character, white space or `:`
(`catalog.usableAppName`, `catalog.usableConfigPath`). The rule is written
twice, here in Go and in the agent in Rust (`apps::usable_name`,
`apps::usable_path`): the two share no code, and the agent keeps its check,
because it must not trust what it is sent.

**A path holds none of `%`, `$`, `"`, `'` and `\`.** The catalog refuses
all five, anywhere in a path. None is needed for the path of a config file,
and refusing them settles what a unit makes of them without a QM to try it
on. The catalog is here stricter than the agent, which still takes them.

**A name that a unit of the OS image has is the agent's to refuse.** The
catalog does not know a device's units, so a release that names an app as
such a unit is named (`ticker`, `qm-agent`) is created, and the device
reports the app `Failed`, reason `unit-not-ours`.

**Releases that exist are not checked again.** A release cannot be changed,
and one created before this rule keeps what it holds; the agent's own check
answers for it.

## Consequences

- A release with a path that holds one of the five characters, which was
  taken before, is now refused.
- A release created before this rule with such a path still reaches a
  device, where the agent writes the path into a unit as before.
- A change of the agent's rule has to be made in the catalog too, or the
  operator is again told late.
