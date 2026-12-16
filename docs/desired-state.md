# Fleets, membership and desired state

You do not tell a device what to run. You describe what a group of devices
should run, and the fleet service works out, for every device, one answer to
"what should this device run now?": its **desired state**. The device fetches
that answer over MQTT, brings itself in line with it, and reports what it
actually runs. This document explains how that answer is worked out, when it
changes, how it reaches the device, and how you tell that a device has taken
a change in. It is for operators who roll out releases and for anyone who
integrates with the fleet service. For the overall picture of the components,
see [architecture.md](architecture.md).

## Contents

- [How it fits together](#how-it-fits-together): device types, releases,
  fleets and devices, and how one change flows to a device.
- [Rolling out a change](#rolling-out-a-change): the commands you use.
- [Membership](#membership): which fleet a device belongs to.
- [The desired state](#the-desired-state): what a device is told, and where
  each part comes from.
- [Features](#features): optional apps a device gets on demand.
- [Metrics](#metrics): whether a device records resource metrics.
- [Conditions](#conditions): why a device's desired state is not what you
  expected.
- [When it is worked out](#when-it-is-worked-out): which changes recompute
  which devices.
- [Delivering it to the device](#delivering-it-to-the-device): nudges, the
  request a device sends, and what it gets back.
- [Change numbers](#change-numbers): how you tell that a device has taken a
  change in.

## How it fits together

Five things decide what a device runs:

| Thing | What it holds | Set with |
|---|---|---|
| **Device type** | the kind of hardware, its OS image repository, and a default release | `fleetctl device-type …` |
| **Release** | an OS image digest and a list of apps (container images and config files), for one device type; never changed after creation | `fleetctl release create` |
| **Fleet** | one device type, a label selector, a release, an update mode, config values, features and a metrics setting | `fleetctl fleet …` |
| **Device** | its device type (from enrollment), its labels, and optionally an override and its own metrics setting | `fleetctl device …` |
| **Features and entitlements** | which optional apps a fleet or a device gets | [api.md](api.md#features-and-entitlements) |

A fleet does not list its devices. It selects them: every device of the
fleet's type whose labels match the fleet's selector is a member. Change a
device's labels and it may move to another fleet; change a fleet's selector
and it may gain or lose members. From the device's fleet, its own override and
its type's default release, the fleet service works out the device's desired
state. Nothing else goes into it, so the same inputs always give the same
answer.

The fleet service works out the desired state **inside the change** that
alters it, before it answers you. Every such change gets a number from one
counter. After the change is committed, the fleet service nudges each
affected device over the MQTT broker; the device asks for its desired state,
applies it, and reports back the change number it took in. That number is how
you, or `fleetctl fleet set --wait`, tell that a device has caught up.

```mermaid
sequenceDiagram
    actor Op as Operator
    participant F as fleetd
    participant Q as app-agent (device)

    Op->>F: fleetctl fleet set f1 --release r2
    Note over F: one transaction: take change 42,<br/>work out every affected device,<br/>store desired.change = 42
    F-->>Op: fleet, "change": 42
    Note over F,Q: fleetd and the device talk only through the MQTT broker
    F->>Q: nudge
    Q-->>F: response to the nudge
    Q->>F: request for the desired state
    F-->>Q: desired state, "change": 42
    Note over Q: stage and activate apps,<br/>OS image, features, metrics
    Q->>F: inventory, "desired_change": 42
    Op->>F: device list (fleetctl --wait polls over REST)
    F-->>Op: desired.change = 42,<br/>actual.desired_change = 42
```

The device's side of this (how it applies apps, OS updates, features and
metrics) is in [device.md](device.md#the-desired-state).

## Rolling out a change

A typical rollout creates a release, points a fleet at it and waits for the
members to take it in:

```
fleetctl release create r2.json
fleetctl fleet create f1.json          # {"name": "f1", "device_type": "demo-a", "selector": {"region": "eu"}, "config_values": {"interval": "5"}}
fleetctl fleet set f1 --release r2 --wait 600
```

`--wait` returns when every member has taken the change in and come to rest,
or exits 1 when the time runs out; the change stays accepted either way (see
[Change numbers](#change-numbers)). Other tasks:

| You want to | Run |
|---|---|
| move a device into a fleet | `fleetctl device label <did> region=eu` |
| run another release on one device | `fleetctl device override set <did> --release r3` |
| hold one device's changes for approval | `fleetctl device override set <did> --update-mode safe` |
| put a device back under its fleet | `fleetctl device override clear <did>` |
| set what devices without a fleet run | `fleetctl device-type set demo-a --default-release r1` |
| see what a device should run and what it runs | `fleetctl device show <did>` (`desired`, `actual`, `conditions`) |
| make devices fetch now instead of at their next check | `fleetctl fleet update f1 --now` or `fleetctl device update <did> --now` |

All commands are in [cli.md](cli.md#fleets-and-devices).

## Membership

A fleet has one device type and a selector, a set of `key=value` pairs.

- A device **matches** a selector when it has every pair of it. An empty
  selector matches every device.
- A device belongs to the one fleet **of its own device type** whose selector
  it matches, and to no fleet when none does.
- When two or more fleets of its type match, the device belongs to **none** of
  them and keeps the desired state it had. It shows the condition
  `fleet-conflict` until only one fleet matches:
  `the device's labels match the selectors of the fleets "f1" and "f2"; it belongs to neither and keeps its last desired state`.
- A fleet of **another** device type whose selector has at least one pair and
  matches gives the device the condition `type-mismatch`, once per such fleet:
  `the device's labels match the selector of fleet "f1", which is of device type "demo-a", not "demo-b"; it is not a member`.
  It is a warning only: the device's own fleet and desired state are not
  affected. An empty selector of another type's fleet gives no condition.

Fleets never share devices, so a release meant for one device type can never
reach another.

## The desired state

`desired` on a device (`fleetctl device show <did>`) looks like this:

```json
{
  "release": "r1",
  "update_mode": "automatic",
  "apps": [
    {
      "name": "ticker",
      "class": "independent",
      "image": "ghcr.io/example/ticker@sha256:<64 hexadecimal characters>",
      "config_files": [{"path": "/etc/ticker.conf", "content": "region=eu interval=5"}],
      "activation": "restart",
      "min_os_version": null
    }
  ],
  "features": [],
  "available_features": [],
  "metrics": {"enabled": false, "interval_seconds": 10},
  "change": 42
}
```

Each part has a fixed order of precedence:

| Field | Taken from, first that applies |
|---|---|
| `release` | the device's override, its fleet, its device type's default release; else `null` |
| `update_mode` | the device's override, its fleet; else `automatic` |
| `apps` | the release's apps that are not of class `feature-on-demand`, with their config files filled in; `[]` without a release |
| `features`, `available_features` | the release's feature apps the device gets, and the others it could ask for ([Features](#features)) |
| `metrics` | the device's own metrics setting, its fleet's; else off at 10 s ([Metrics](#metrics)) |
| `change` | the number of the change this desired state was worked out under ([Change numbers](#change-numbers)); `0` if it was never worked out |

An override (`PUT /api/v1/devices/<did>/override`, or
`fleetctl device override set`) replaces the fleet's release, update mode or
both for that device alone. It is separate from the device's metrics setting:
clearing one leaves the other.

### Config files

A release's config files are templates, so one release can serve many
devices. Each file is a Go template over two maps: `.labels`, the device's
labels, and `.values`, its fleet's config values (empty for a device in no
fleet). For example `region={{ .labels.region }} interval={{ .values.interval }}`
on a device labelled `region=eu` in a fleet with `interval=5` gives
`region=eu interval=5`. A file with no reference is copied unchanged.

A reference to a key the device or its fleet does not have is an error; it
never renders as an empty string. So is a file that is not a valid template.
Either way the device keeps the whole desired state it had (release, update
mode, apps and change number) and shows one `render-error` condition per
failing file, naming the release, the app, the file and the reference:

```
release "r2": app "ticker", file "/etc/ticker.conf": cannot render .labels.zone: map has no entry for key "zone"; the previous desired state stays in force
```

A file that does not parse says `…: not a valid template: <reason>`. Fix the
labels, the fleet's values or the release, and the condition goes at the
next working-out.

## Features

A feature is an app of class `feature-on-demand` in the desired release: an
optional app that only some devices get. A device gets a feature when an
operator added it to the device or to the device's fleet, or when the device
holds an entitlement for it that is in force
([api.md](api.md#features-and-entitlements)). In no other case does it get
one.

```json
"features": [
  {"name": "ticker-ondemand", "class": "feature-on-demand",
   "image": "ghcr.io/example/ticker@sha256:<64 hexadecimal characters>",
   "config_files": [], "activation": "restart", "min_os_version": null,
   "signal": "accessory=connected",
   "revision": "sha256:…", "config_digest": "sha256:…",
   "prestage": false, "entitled": true}
],
"available_features": [{"name": "trailer-view", "signal": "trailer=attached"}]
```

- An entry of `features` is the app as the release holds it, config files
  filled in, plus its `signal` (null for none), `revision` and
  `config_digest` ([below](#delivering-it-to-the-device)), `prestage` (true
  when any add asked for it) and `entitled` (true while an entitlement holds).
- `available_features` names every other feature of the release with its
  signal. The device needs it to ask for a feature when that signal turns on
  ([device.md](device.md#features)).
- Both lists are sorted by name. A feature is never in `apps`.

A feature that was added but that the desired release does not list (or added
while the device has no release) is left out and named in an `UnknownFeature`
condition. An entitlement for a feature the release does not list is no
fault: it takes effect once a release lists it.

Only the config files of features the device gets are rendered. When one of
them cannot be rendered, the device keeps its previous desired state with a
`render-error` ([Config files](#config-files)) until the template renders,
the add is removed or the entitlement is revoked.

## Metrics

`metrics` says whether the device records resource metrics in QM and at which
sampling interval. It is the device's own setting where it has one, else its
fleet's, else `{"enabled": false, "interval_seconds": 10}`. A fleet's setting
is off at 10 s until you set it. So a device in no fleet and without its own
setting records nothing.

```
fleetctl fleet metrics enable f1 --interval 5 --wait 60
fleetctl device metrics disable <did>
fleetctl device metrics clear <did>     # follow the fleet again
```

The endpoints are `/api/v1/fleets/<name>/metrics` and
`/api/v1/devices/<did>/metrics` ([api.md](api.md#metrics)). A device in
`fleet-conflict` or with a `render-error` keeps its previous `metrics` too,
so a metrics change does not reach it until that is resolved.

## Conditions

`conditions` on a device lists, as `{type, message}`, why its desired state
is not, or not only, what its fleet says. It is `[]` when all is well.

| `type` | When | Desired state |
|---|---|---|
| `fleet-conflict` | two or more fleets of the device's type match it | kept as it was |
| `type-mismatch` | a fleet of another type with a non-empty selector matches it | worked out as usual |
| `render-error` | a config file of an app, or of a feature the device gets, cannot be rendered, or the desired release no longer exists | kept as it was |
| `upstream-port` | given by an earlier version, which held back a change naming an image of a registry with a port behind a registry front; no longer given, and dropped when the device's desired state is next worked out ([registry.md](registry.md#how-devices-use-it)) | kept as it was until then |
| `UnknownFeature` | a feature was added to the device or its fleet that the desired release does not list, or there is no release | worked out as usual, without that feature |

"Kept as it was" means the device keeps its old change number too: it gets no
nudge, and a `--wait` for it runs out. Fix the cause (labels, selectors,
config values, the release) and the condition goes.

## When it is worked out

Every change that a desired state rests on works out the affected devices
**in the same database transaction**, before the change is answered. When the
API answers, the new desired states are already stored.

| Change | Devices worked out again |
|---|---|
| a fleet created, changed (release, update mode, selector, config values) or deleted | its members, and every device whose labels match its selector before or after the change: of its own type, and of any type when the selector has a pair (for `type-mismatch`) |
| a fleet's metrics setting set | as for a fleet changed |
| a device's labels changed, override set or cleared, metrics setting set or cleared | that device |
| a device added (its enrollment approved) | that device |
| a device type's default release set or cleared | every device of that type |
| a feature added to or removed from a fleet or a device, an entitlement granted, revoked or ended | every device; only those whose desired state comes out different get a new change number |

If the devices cannot be worked out, the change is refused (for a default
release, with 503 `unavailable`) and nothing changes.

A few more triggers:

- **Start-up.** When the fleet service starts, it works out every device
  again. Devices that come out different (because the database was changed by
  hand, or an earlier version stored them) get one new change number. If none
  does, no number is taken.
- **Entitlements that end.** Once a minute the fleet service looks for
  entitlements that have ended and works out their devices the same way.
- **Features and entitlements** take a change number only when some device
  comes out different. Adding a feature a device already gets changes
  nothing.

Working out a desired state is not an operator's change and makes no audit
entry.

## Delivering it to the device

The device pulls its desired state; the fleet service only tells it when to
pull. Both go over the MQTT broker, on the device's one pair of topics
([broker.md](broker.md#topics)).

**Nudges.** Whenever a change gives a device a new change number, the fleet
service sends that device a nudge once the change is committed: a request to
the device's method `//<did>/2/1/1` that lives 300 s. The device responds,
then asks for its desired state. A change does not wait for its nudges. A
device that is not connected asks when it connects, and every device also
asks every 900 s on its own. No nudge goes to a device that keeps its desired
state (`fleet-conflict`, `render-error`) or that was just added (it asks when
it first connects). `fleetctl device update <did> --now` and
`fleetctl fleet update <name> --now` send the same nudge on demand and report
what became of it ([api.md](api.md#updating-on-demand)). An operator's
decision on a held-back change sends one too ([api.md](api.md#approvals)).

**The request.** The device sends a uProtocol request to the fleet service's
method `//fleet/1/1/1`. The fleet service answers the desired state of the DID
the request came from, which the broker vouches for: a device cannot ask for
another device's state. A DID no device has gets the status `NOT_FOUND`, and a
database failure `INTERNAL`; neither carries a desired state.

**The answer** is the stored desired state with a few additions:

```json
{"change": 7,
 "release": "r1",
 "update_mode": "automatic",
 "os_image": "ghcr.io/ns/demo-a-os@sha256:22…",
 "apps": [{"name": "radio", "class": "independent", "image": "ghcr.io/ns/radio@sha256:…",
           "config_files": [{"path": "/etc/radio.conf", "content": "…"}],
           "activation": "restart", "min_os_version": null,
           "revision": "sha256:…", "config_digest": "sha256:…"}],
 "features": [],
 "available_features": [],
 "metrics": {"enabled": false, "interval_seconds": 10},
 "approvals": [{"id": "app-radio-5c0f1e2d3a4b", "decision": "approved"}]}
```

| Addition | Meaning |
|---|---|
| `os_image` | the release's OS image as one reference, `<device type's OS image repository>@<digest>`; null without a release |
| `registry_host`, `registry_credential_url` | only from a fleet service that names a registry front: the front's host, which then stands before `os_image` and every `image`, and where the device asks for its pull credential ([registry.md](registry.md#how-devices-use-it)); absent otherwise |
| `revision`, `config_digest` on each app and feature | fingerprints that let the device tell whether an app changed (below) |
| `approvals` | the operator's decision, `approved` or `denied`, for each held-back change of the device that has one, sorted by id; `[]` for none ([api.md](api.md#approvals)) |
| `force` | `true` while an operator's forced update applies to this change number, and absent otherwise ([api.md](api.md#forcing)) |

Decisions and forced updates do not change the change number; they reach the
device with a nudge of their own.

An app's **revision** changes when its image or one of its config files
changes, and nothing else about an app does. It is worked out from the
image as the release names it, so a registry front before the reference
does not change it. Both values are `sha256:` and
the lowercase hex SHA-256 of compact JSON, files sorted by the byte order of
their paths (`[]` for none), `"image":null` for an app without an image:

| Digest | Bytes |
|---|---|
| `config_digest` | `[{"path":"<path>","content":"<content>"},...]` |
| `revision` | `{"image":"<image>","config_files":<the same array>}` |

The JSON has no white space and is escaped as Go's `encoding/json` does with
HTML escaping off: `"` and `\` get a backslash; line feed, carriage return,
tab, backspace and form feed are `\n`, `\r`, `\t`, `\b`, `\f`; other
characters below U+0020 are `\u00XX` (lowercase hex); U+2028 and U+2029 are
escaped; everything else, `<`, `>` and `&` included, is plain UTF-8.

**Update modes.** In `automatic` a device activates a change as soon as it is
staged. In `safe` it holds back whatever restarts an app, removes a running
app or reboots the device until you have approved the change and the device's
signal `safe-to-update` is `true`, in either order. A change that disturbs
nothing, and a rollback the device makes by itself after a failed check, are
not held ([device.md](device.md#approvals), [api.md](api.md#approvals)).

**What comes back.** The device reports its inventory, which names the change
number of the desired state it took in as `desired_change`. The fleet service
shows the last inventory as the device's `actual`
([api.md](api.md#devices), [device.md](device.md#the-inventory)).

## Change numbers

Every change that can alter a desired state takes a number from one counter
of the fleet service. The counter only grows and survives a restart. Fleet
create, change and delete, a device added, each label change, each override
set or cleared, each metrics setting set or cleared (even one that changes
nothing) and each default release set or cleared takes one; feature and
entitlement changes take one only when a device comes out different. A
refused change takes none.

Three numbers let you follow a change:

| Where | Meaning |
|---|---|
| `change` in the answer, and on the fleet or device | the number of that object's own last change |
| `desired.change` on a device | the last change worked into its desired state; it reaches a change's number as soon as that change is answered, unless the device is in `fleet-conflict` or has a `render-error` |
| `actual.desired_change` on a device | the change number of the desired state the device last took in, from its inventory |

So a device has **taken a change in** when `desired.change` is at or above the
change's number and `actual.desired_change` equals it.

`fleetctl fleet set <name> --release <r> --wait <seconds>` does this for you.
It reads `change` from the answer and lists the fleet's devices once a second
until each shows `desired.change` at or above it and **rests**: it never
reported, or it is `offline` and was not activating an OS image when it last
reported, or its report names that desired state's change and neither its OS
image nor any of its apps is still on its way. A finished wait means nothing
more will happen by itself, not that every update succeeded: read the update
states it prints ([cli.md](cli.md#fleets-and-devices)).
