# Fleets, membership and desired state

The fleet service works out, for every device, one answer to "what should
this device run": its **desired state**. It rests on the device's type,
labels and override, the fleets, the releases and each device type's default
release, and on nothing else. The rules are in `internal/fleets`:
`Membership` (`membership.go`), `DesiredRelease`, `DesiredUpdateMode`,
`RenderApps` and `WorkOut` (`desired.go`) are functions of their inputs
alone, with no clock and no database, and `reconcile.go` is the one place
that calls them and stores what they give.

## Membership

A fleet has one device type and a selector, a set of `key=value` pairs.

- A device **matches** a selector when it has every pair of it. An empty
  selector matches every device.
- A device belongs to the one fleet **of its own device type** whose
  selector it matches, and to no fleet when none does.
- When the selectors of two or more fleets of its type match, it belongs to
  **none** of them, keeps the desired state it had, and shows a condition
  `fleet-conflict`:
  `the device's labels match the selectors of the fleets "f1" and "f2"; it belongs to neither and keeps its last desired state`.
  The condition goes as soon as only one fleet matches.
- A fleet of **another** device type whose selector has at least one pair
  and matches gives the device a condition `type-mismatch`, one per such
  fleet:
  `the device's labels match the selector of fleet "f1", which is of device type "demo-a", not "demo-b"; it is not a member`.
  An empty selector of another type's fleet says nothing about labels and
  gives no condition. The device's own fleet and desired state are what its
  own type's fleets give it.

## The desired state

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

- **release**: the device's override's release where it names one, else its
  fleet's release where the fleet names one, else its device type's default
  release, else `null`.
- **update_mode**: the override's where it names one, else its fleet's, else
  `automatic`.
- **apps**: the apps of the desired release that are not of class
  `feature-on-demand`, every field as the release has it, with each config
  file filled in. With no release, `[]`.
- **features**, **available_features**: the features of the desired release
  the device gets, and the names and signals of the others
  ([Features](#features)). `[]` for none.
- **metrics**: whether resource metrics are recorded in QM and at which
  sampling interval ([Metrics](#metrics)); always there.
- **change**: the number of the change this desired state was worked out by
  (see [Change numbers](#change-numbers)); `0` for a device whose desired
  state was never worked out.

A device's override is set with `PUT /api/v1/devices/<did>/override` and
replaces its fleet's release, update mode or both for that device alone.

### Config files

Each config file is a Go template (`text/template`) over two maps:
`.labels`, the device's labels, and `.values`, its fleet's config values
(none for a device in no fleet). For example
`region={{ .labels.region }} interval={{ .values.interval }}` on a device
labelled `region=eu` in a fleet with `interval=5` gives
`region=eu interval=5`. A file with no reference is copied unchanged.

A reference to a key the device or its fleet does not have fails; it never
renders as an empty string. So does a file that is not a valid template.
Either way the device keeps the desired state it had, release, update mode,
apps and change number, and shows one condition `render-error` per file that
fails, naming the release, the app, the file and the reference:

```
release "r2": app "ticker", file "/etc/ticker.conf": cannot render .labels.zone: map has no entry for key "zone"; the previous desired state stays in force
```

A file that does not parse is named `…: not a valid template: <reason>`. The
condition goes when a later working-out succeeds.

## Features

A feature is an app of class `feature-on-demand` of the desired release. It
is in a device's `features` when an operator added it to the device or to
the fleet the device is a member of, or when the device holds an entitlement
for it that is in force ([api.md](api.md#features-and-entitlements)), and in
no other case:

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

An entry of `features` is the app as the release holds it, its config files
filled in as an app's are, with its `signal` (null for none), its `revision`
and `config_digest` ([below](#delivering-it-to-the-device)), `prestage`,
true when any add that gives the device the feature asked for it, and
`entitled`, true while an entitlement holds. `available_features` names
every other feature of the release with its signal: the device has to know
which signal belongs to a feature it does not have, to ask for it. Both
lists are in the order of the names. A feature is never among `apps`.

A feature that was added and that the device's desired release does not
list, or added while the device has no release, is left out and named in a
condition of the type `UnknownFeature`. An entitlement for a feature the
release does not list is no fault: it takes effect once a release lists it.
A config file of a feature the device does not get is not filled in, so it
cannot hold the device's desired state back. One of a feature the device
gets is filled in as an app's is: when it cannot be rendered, the device
keeps the desired state it had, with a `render-error`
([Config files](#config-files)), until the template can be rendered or the
add is removed or the entitlement revoked. That holds for an entitlement
too, which is granted without a look at any release.

## Metrics

A device's `metrics` is its own metrics setting (`metrics_override`) where
it has one, else its fleet's setting (`metrics`), else `{"enabled": false,
"interval_seconds": 10}`: a device in no fleet and without a setting of its
own records nothing. A fleet's setting is off at 10 s until an operator sets
it. Both are set through `/api/v1/fleets/<name>/metrics` and
`/api/v1/devices/<did>/metrics` ([api.md](api.md#metrics)). The device's
`override` of release and update mode is apart from its metrics setting:
clearing one leaves the other.

A device in `fleet-conflict`, or with a `render-error`, keeps the desired
state it had, its `metrics` included, as it keeps the rest: a change of its
fleet's or its own metrics setting does not reach it until that is
resolved, and a wait for it runs out ([Conditions](#conditions)).

A desired state stored before there were metrics settings reads as off at
10 s, so the fleet service's first start of this version gives no device a
new change number for it.

## Conditions

`conditions` on the device object is a list of `{type, message}`, `[]` when
there is none:

| `type` | When | Desired state |
|---|---|---|
| `fleet-conflict` | two or more fleets of the device's type match it | kept as it was |
| `type-mismatch` | a fleet of another type with a non-empty selector matches it | worked out as usual |
| `render-error` | a config file of an app of the desired release, or of a feature of it that the device gets, cannot be rendered, or the release no longer exists | kept as it was |
| `UnknownFeature` | a feature was added to the device or to its fleet that the desired release does not list, or there is no release | worked out as usual, without that feature |

## When it is worked out

Every change a desired state can rest on works out the devices it can
affect, under the change's number, **before** the change is answered, in the
same database transaction as the change:

| Change | Devices worked out again |
|---|---|
| a fleet created, changed (release, update mode, selector, config values) or deleted | every device that was its member, and every device whose labels match its selector before or after the change: of its own device type, and of any type when the selector has a pair (for `type-mismatch`) |
| a device's labels changed | that device |
| a device's override set or cleared | that device |
| a fleet's metrics setting set | as for a fleet changed: every member, and every device whose labels match its selector, of any type when the selector has a pair |
| a device's metrics setting set or cleared | that device |
| a device added | that device |
| a device type's default release set or cleared | every device of that type |
| a feature added to or removed from a fleet or a device, an entitlement granted, revoked or ended | every device, of which those whose desired state comes out different get the change's number |

A device type's default release is changed by the catalog, which calls the
fleets inside its own transaction (`catalog.Store.OnDefaultReleaseChange`);
the fleets work out the type's devices under a new change number in that
transaction. When they cannot, the change is refused with 503 `unavailable`
and the default release stays as it was.

When the fleet service starts, it works out every device once more under the
change number it shows. A device that comes out different, because what it
rests on changed without being worked in (a database changed by hand, or a
fleet service of an earlier version), is worked out again under one new
change number; when none does, no number is taken.

A change of the features and the entitlements
([api.md](api.md#features-and-entitlements)) takes a change number only
when a device comes out different: an add that changes nothing, as one of a
feature the device already gets, leaves every number as it is. The fleet
service looks once a minute for entitlements that have ended and works
their devices out the same way.

Working out a desired state is not an operator's change and makes no audit
entry.

## Delivering it to the device

A device learns its desired state by asking: the QM agent sends a uProtocol
request to the fleet service's method `//fleet/1/1/1` over the broker
([device.md](device.md#the-desired-state)), and the fleet service answers
the desired state of the DID the request came from, which the broker
vouches for. A device cannot ask for another's.

```json
{"change": 7,
 "release": "r1",
 "update_mode": "automatic",
 "os_image": "ghcr.io/ns/demo-a-os@sha256:22…",
 "apps": [{"name": "radio", "class": "independent", "image": "ghcr.io/ns/radio@sha256:…",
           "config_files": [{"path": "/etc/radio.conf", "content": "…"}],
           "activation": "…", "min_os_version": null,
           "revision": "sha256:…", "config_digest": "sha256:…"}],
 "approvals": [{"id": "app-radio-5c0f1e2d3a4b", "decision": "approved"}]}
```

It carries `features` and `available_features` as the stored desired state
holds them, each `[]` for none ([Features](#features)), and `metrics`,
`{"enabled": <true or false>, "interval_seconds": <1 to 10>}`, as the
stored desired state holds it ([Metrics](#metrics)), always.

It is the stored desired state, worked out for the answer and stored
nowhere, with four additions. `approvals` holds the operator's decision,
`approved` or `denied`, for each change of the device that has one, in the
order of the ids, and is `[]` for none ([api.md](api.md#approvals)).
`"force": true` is there, and only then, while an operator's forced update
applies to this change number ([api.md](api.md#forcing)). Neither is part
of the stored desired state, and neither changes the change number: a
decision and a forced update reach the device with a nudge of their own. `os_image` is the OS image of the release as
one reference, `<the device type's OS image repository>@<digest>`, and null
without a release. Each app carries `revision` and `config_digest`, each
`sha256:` and the SHA-256, in lowercase hexadecimal, of these bytes:

| Digest | Bytes |
|---|---|
| `config_digest` | `[{"path":"<path>","content":"<content>"},...]` |
| `revision` | `{"image":"<image>","config_files":<the same array>}` |

with the files in the byte order of their paths, `[]` for none, and
`"image":null` for an app without an image. The bytes are JSON without white
space, as Go's `encoding/json` writes it when it does not escape for HTML:
in a string, `"` and `\` have a backslash before them; a line feed, a
carriage return and a tab are `\n`, `\r` and `\t`; a backspace and a form
feed are `\b` and `\f`; the other characters below U+0020 are `\u00XX` in
lowercase hexadecimal; U+2028 and U+2029 are `\u2028` and `\u2029`;
everything else, `<`, `>` and `&` included, is its UTF-8. A change of an app's image or of one of its config files is a new
revision, and nothing else of an app is.

A request from a DID no device has is answered with the status `NOT_FOUND`,
and one the database cannot answer with `INTERNAL`; neither carries a
desired state.

**Nudges.** Whenever a change gives a device's desired state another change
number, the fleet service sends that device a nudge once the change is
committed: a request to the device's method `//<did>/2/1/1` that lives
300 s, to which the device responds and then asks for its desired state. A
device that keeps its desired state through a change (one in
`fleet-conflict`, or with a `render-error`) gets none, and neither does a
device that was just added. A nudge is not waited for by the change: the
change is answered as before, and a device that is not connected asks when
it connects, and every 900 s by itself. `fleetctl device update --now` and
`fleet update --now` send the same nudge on demand and say what became of it
([api.md](api.md#updating-on-demand)). A decision on a change a device
holds back sends the device one too ([api.md](api.md#approvals)).

**Update modes.** In update mode `automatic` a device activates a change as
soon as it is staged. In `safe` it holds back whatever restarts an app,
removes a running app or reboots the device until the operator has approved
the change and the device's signal `safe-to-update` is `true`, in either
order; a change that disturbs nothing, and a return the device makes by
itself after a failed check, are not held
([device.md](device.md#approvals)).

What a device reports back, with the change number of the desired state it
took in as `desired_change`, is its inventory, shown as the device's
`actual` ([api.md](api.md#devices)).

## Change numbers

Every change that can alter a desired state takes a number from one counter
of the fleet service (table `fleet_changes`), which only grows and survives
a restart: the creation, change and delete of a fleet, the addition of a
device, each change of its labels, each override set or cleared, each
metrics setting of a fleet set and of a device set or cleared (also one
that changes nothing), and each default release set or cleared. A refused
change takes none.

- A fleet and a device carry `change`, the number of their own last change,
  and the answer of a change carries it.
- A device's `desired.change` is the number of the change last worked into
  its desired state. It reaches a change's number once that change has been
  worked in, unless the device is in `fleet-conflict` or has a
  `render-error`, which keep their number.

`fleetctl fleet set <name> --release <r> --wait <seconds>` waits on this: it
reads `change` from the answer and lists the fleet's devices until each shows
`desired.change` at or above it and rests: it never reported, or it is `Offline` and was not
activating an OS image when it last reported, or its report names that desired state's change
(`actual.desired_change`) and neither its OS image nor any of its apps is
still on its way
([cli.md](cli.md#fleets-and-devices)).
