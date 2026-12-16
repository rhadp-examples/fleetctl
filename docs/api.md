# The fleet service's REST API

The fleet service, `fleetd`, is where you tell your fleet of devices what to
run. You describe kinds of devices and the software they may run, group
devices into fleets, and the fleet service works out what each device
should have and tells it. Everything an operator can do goes through this
REST API: `fleetctl` ([cli.md](cli.md)) and the MCP server ([mcp.md](mcp.md))
are clients of it. Read this document when you want to script the fleet
service with `curl` or your own code, or understand what `fleetctl` sends.
For the big picture, see [architecture.md](architecture.md).

This document explains how to use the API. The request and response schemas
of every endpoint, with every field's rules and limits, are in
[api/openapi.yaml](../api/openapi.yaml) (OpenAPI 3.1).

## Contents

- [How the API fits together](#how-the-api-fits-together): the objects and
  what happens when you change one.
- [Calling the API](#calling-the-api): the address, a `curl` setup, the
  probes.
- [Credentials](#credentials): who may do what.
- [Errors](#errors): the error envelope and what `error_type` means.
- [Lists](#lists): paging.
- [Endpoints at a glance](#endpoints-at-a-glance): every endpoint and its
  permission.
- [Device types and releases](#device-types-and-releases): your hardware and
  the software it runs.
- [Fleets and devices](#fleets-and-devices): grouping devices and giving
  them a release.
- [Rolling out a release](#rolling-out-a-release): from a new release to
  devices that run it.
- [Updating on demand](#updating-on-demand): telling devices to look now.
- [Approvals](#approvals): letting held changes through, and
  [forcing](#forcing) them.
- [Features and entitlements](#features-and-entitlements): optional apps
  per fleet or device.
- [Metrics](#metrics): switching resource metrics on and off.
- [Enrollment](#enrollment): admitting new devices.
- [Status](#status), [`GET /api/v1/ca`](#get-apiv1ca) and
  [The audit log](#the-audit-log): reading the service's own state.

## How the API fits together

| Object | What it is |
|---|---|
| device type | a kind of device: an architecture and the repository of its OS image |
| release | what devices of one device type run: an OS image and apps, all pinned by digest; never changed once created |
| fleet | the devices of one device type whose labels match its selector, with a release, an update mode and config values |
| device | one enrolled device, identified by its DID (32 lowercase hexadecimal characters) |

A device's release comes from its own override, else its fleet, else its
device type's default release. From these the fleet service works out each
device's **desired state**: the OS image, apps, features and metrics setting
it should have ([desired-state.md](desired-state.md)).

Every change that can alter a desired state, before it is answered, takes a
new **change number** (returned as `change`;
[desired-state.md](desired-state.md#change-numbers)) and works out the
desired state of every device it affects. Once committed, the fleet service
**nudges** each device whose desired state changed: a short message over the
MQTT broker that tells it to fetch its desired state now. The device applies
it and reports what it runs, which you read as the device's `actual`. So a
change never waits for devices: you change the desired state, then watch the
devices catch up.

## Calling the API

`fleetd serve` listens on plain HTTP on `127.0.0.1:8080` unless told
otherwise; TLS ends in front of it. Locally, `make cloud-up` puts a TLS
proxy on `https://localhost:8443` and keeps the admin token in
`.fleetd/admin-token` and the CA certificate in `.fleetd/ca.crt`
([cli.md](cli.md)). The endpoints live under `/api/v1`, except the probes,
the device's enrollment endpoints (`/enroll/...`) and the MCP server
(`/mcp`), which share the port.

The examples below use this setup:

```sh
FLEETD=https://localhost:8443
TOKEN=$(cat .fleetd/admin-token)
api() { curl -sS --cacert .fleetd/ca.crt -H "Authorization: Bearer $TOKEN" \
             -H 'Content-Type: application/json' "$@"; }

api "$FLEETD/api/v1/status"
```

A request body is one JSON object, and a field the endpoint does not know is
refused with 400, so a typo does not go unnoticed.

### Probes

The probes need no credential.

| Route | Answer |
|---|---|
| `GET /healthz` | 200 `{"status":"ok"}` |
| `GET /readyz` | 200 `{"status":"ready"}` while the database can be read **and written**, else 503 `{"status":"not ready"}`; it does not depend on the broker |
| `GET /version` | 200 `{"go_version","build_time","commit","mount_point"}`; `go_version` holds the build's version |

## Credentials

Every route under `/api/v1` except apikit's OAuth login needs
`Authorization: Bearer <credential>`:

| Credential | Where it comes from | What it may do |
|---|---|---|
| admin token | the fleet service's first start | everything |
| API key | a user's login | everything |
| personal access token (PAT) | created for a user, with permissions | only what its permissions allow |

Give scripts, CI jobs and agents a PAT with only the permissions they need.
The fleet service adds these to apikit's own: `device_types`, `releases`,
`fleets`, `devices`, `enrollments`, `entitlements` and `approvals`, each with
`:read` (lists and shows) and `:write` (every change), plus `audit:read` and
`approvals:force`. A PAT asked for with any other permission is refused with
400 `invalid-request` (`unknown permission: <p>`).

An admin makes a PAT for a script by creating a local user (one with no
identity provider, `POST /api/v1/users` without `provider`) and a token for
it (`POST /api/v1/users/<id>/tokens`); with `fleetctl`, `admin users create`
and `admin tokens create <user> --name <n> --permissions <list>`. A token for
a user who logged in through an identity provider is refused with 409.

No credential, an unknown one, or an expired PAT is 401 `unauthenticated`.
A PAT without the permission, or a credential that is not admin creating a
user or another user's token, is 403 `forbidden`, and nothing changes. The
permission is checked before anything else, so a missing permission is 403
even for a name that does not exist.

## Errors

Every error answer under `/api/v1` has the same envelope:

```json
{"error": {"code": 404, "message": "unknown fleet \"f9\"", "error_type": "unknown-fleet"}}
```

`code` is the HTTP status. `message` is for people: it names what was wrong,
such as a field of the body. `error_type` is for programs: branch on it, not
on the message. Where the status says enough, `error_type` follows from it,
and the fleet service adds it to every error answer that has none, apikit's
included:

| Status | `error_type` |
|---|---|
| 400 | `invalid-request` |
| 401 | `unauthenticated` |
| 403 | `forbidden` |
| 404 | `not-found` |
| 409 | `conflict` |
| 413 | `too-large` |
| 429 | `rate-limited` |
| 503 | `unavailable` |
| any other 5xx | `internal` |
| any other 4xx | `invalid-request` |

Where the status does not say enough, the handler names the `error_type`:

| `error_type` | Status | Meaning |
|---|---|---|
| `unknown-device-type`, `unknown-release`, `unknown-fleet`, `unknown-device` | 404 | no such object (a path segment that is not a DID is `unknown-device`) |
| `unknown-feature` | 404 | the release in force lists no such feature |
| `unknown-entitlement` | 404 | the device holds no such entitlement in force |
| `unknown-change` | 404 | the device never listed a held change with that id |
| `unknown-enrollment-token`, `unknown-enrollment` | 404 | no such enrollment token or request |
| `already-exists` | 409 | the name is taken |
| `not-pinned` | 409 | an image is named by a tag, not by a digest |
| `type-mismatch` | 409 | a release of another device type |
| `in-use` | 409 | something still refers to what you want to delete |
| `wrong-state` | 409 | the object's state does not allow the action |
| `did-in-use` | 409 | a device with the DID exists already |
| `invalid-enrollment-token`, `too-many-pending` | 401, 429 | the device's enrollment endpoints ([enrollment.md](enrollment.md)) |

A change the database does not take is 503 `unavailable` (try again later);
a read that fails is 500 `internal`. Locally, when `fleetd serve` does not
answer, the TLS proxy answers 502 with the envelope and `error_type`
`unavailable`.

## Lists

Every list answers one page:

```json
{"items": [ … ], "next_cursor": "djE6ZGV2aWNlLXR5cGVzOmRlbW8tYQ"}
```

Pass `limit` (1 to 1000, default 100) and the previous page's `next_cursor`
as `cursor`. Follow `next_cursor` until it is missing: you get every item
once, even when items are created between your calls. A cursor is opaque and
belongs to the list that issued it. Device types, releases and fleets come in
name order, devices in DID order; the audit log, enrollment tokens and
enrollment requests come newest first. The approvals and entitlements lists
page the same way but name their items `approvals` and `entitlements`.

## Endpoints at a glance

Paths are under `/api/v1` unless they start with another prefix.

| Method and path | What it is for | Permission |
|---|---|---|
| `GET /healthz`, `/readyz`, `/version` | [probes](#probes) | none |
| `GET /ca` | the CA certificates the fleet service trusts | any valid credential |
| `GET /status` | broker connection and device counts | `devices:read` |
| `GET /audit` | the audit log | `audit:read` |
| `GET /device-types`, `GET /device-types/<name>` | list and show device types | `device_types:read` |
| `POST /device-types` | create a device type | `device_types:write` |
| `PATCH /device-types/<name>` | set or clear its default release | `device_types:write` |
| `DELETE /device-types/<name>` | delete a device type | `device_types:write` |
| `GET /releases[?type=]`, `GET /releases/<name>` | list and show releases | `releases:read` |
| `POST /releases` | create a release | `releases:write` |
| `DELETE /releases/<name>` | delete a release | `releases:write` |
| `GET /fleets`, `GET /fleets/<name>` | list and show fleets | `fleets:read` |
| `POST /fleets` | create a fleet | `fleets:write` |
| `PATCH /fleets/<name>` | change release, selector, update mode or config values | `fleets:write` |
| `DELETE /fleets/<name>` | delete a fleet | `fleets:write` |
| `POST /fleets/<name>/update` | nudge every member now | `fleets:write` (+ `approvals:force` to force) |
| `PUT /fleets/<name>/metrics` | set the fleet's metrics setting | `fleets:write` |
| `PUT`, `DELETE /fleets/<name>/features/<feature>` | add or remove a feature for the fleet | `fleets:write` |
| `GET /devices[?fleet=&type=&label=&state=]`, `GET /devices/<did>` | list and show devices | `devices:read` |
| `PATCH /devices/<did>/labels` | set or remove labels | `devices:write` |
| `PUT`, `DELETE /devices/<did>/override` | set or clear the device's own release or update mode | `devices:write` |
| `PUT`, `DELETE /devices/<did>/metrics` | set or clear the device's own metrics setting | `devices:write` |
| `PUT`, `DELETE /devices/<did>/features/<feature>` | add or remove a feature for the device | `devices:write` |
| `POST /devices/<did>/update` | nudge the device now | `devices:write` (+ `approvals:force` to force) |
| `DELETE /devices/<did>` | delete a device | `devices:write` |
| `GET /entitlements` | list entitlements in force | `entitlements:read` |
| `PUT`, `DELETE /devices/<did>/entitlements/<feature>` | grant or revoke an entitlement | `entitlements:write` |
| `GET /approvals` | list changes devices hold back | `approvals:read` |
| `POST /approvals/<did>/<change>/approve`, `.../deny` | decide on a held change | `approvals:write` |
| `GET /enrollment-tokens` | list enrollment tokens | `enrollments:read` |
| `POST /enrollment-tokens` | create enrollment tokens | `enrollments:write` |
| `DELETE /enrollment-tokens/<id>` | revoke an unused token | `enrollments:write` |
| `GET /enrollments[?state=]` | list enrollment requests | `enrollments:read` |
| `POST /enrollments/<did>/approve`, `/deny`, `/reopen` | decide on an enrollment request | `enrollments:write` |
| `POST /enroll/requests`, `GET /enroll/requests/<did>` | the device's own enrollment endpoints | none; signed by the device ([enrollment.md](enrollment.md)) |
| `POST /mcp` | the MCP server ([mcp.md](mcp.md)) | the same credentials; each tool needs its action's permission |

apikit's own endpoints (users, keys, tokens, organizations, OAuth login) are
served under `/api/v1` too and are described by apikit.

## Device types and releases

A **device type** describes a kind of hardware. A **release** says what its
devices run: the OS image by digest, and a list of apps, each pinned by
digest. A release never changes once created; to ship something new you
create a new release and point devices at it. Every rollout and every
rollback is then a switch between two known states, and a tag that moves
cannot change what a device runs behind your back: an image named by a tag
is refused with 409 `not-pinned`.

```sh
api -X POST "$FLEETD/api/v1/device-types" -d '{
  "name": "demo-a", "os_image_repository": "ghcr.io/example/demo-os",
  "architecture": "aarch64"}'

api -X POST "$FLEETD/api/v1/releases" -d '{
  "name": "r1", "device_type": "demo-a",
  "os_image_digest": "sha256:<64 hex digits>",
  "apps": [{"name": "ticker", "class": "independent",
            "image": "ghcr.io/example/ticker@sha256:<64 hex digits>",
            "config_files": [{"path": "/etc/ticker.conf", "content": "interval=5\n"}],
            "activation": "restart"}]}'
```

An app's `class` says where it comes from: `platform-bound` apps ship inside
the OS image, `independent` apps are containers of their own, and
`feature-on-demand` apps run only where they are wanted
([Features and entitlements](#features-and-entitlements)). `activation`
says what the device does when the app's config changes: `restart`,
`reload` or `none`. The fleet service refuses app names and config paths a
device could not use, so they fail here with 400 naming the field instead of
on the device. The full rules are in the `Release` schema of
[api/openapi.yaml](../api/openapi.yaml).

To give every device of a type a release when neither a fleet nor an
override gives it one, set the type's default:

```sh
api -X PATCH "$FLEETD/api/v1/device-types/demo-a" -d '{"default_release": "r1"}'
```

`null` clears it. A release of another device type is 409 `type-mismatch`.

A delete is refused with 409 `in-use` while anything refers to the object: a
device type while a release, fleet or device is of it; a release while a
device type, fleet, override or desired state names it. The message names up
to 10 of the references and their count, so you know what to clean up
first.

## Fleets and devices

A **fleet** gives a release, an update mode and config values to the devices
of one device type whose labels match its selector. You label devices (say
`region=eu`) and let selectors pick them, instead of assigning devices one
by one. A device can also be **overridden** on its own, to try a release on
one device or to hold one back.

The **update mode** says how carefully changes are applied. In `automatic`
a device activates each change as soon as it is staged. In `safe` it holds
back every change that would disturb it until an operator and the device
both approve ([Approvals](#approvals)).

A device whose labels match two or more fleets of its type is in no fleet
and shows the condition `fleet-conflict`, keeping its desired state until
only one matches; a match with a fleet of another type shows
`type-mismatch` ([desired-state.md](desired-state.md#conditions)). With a
[registry front](registry.md), a change that would give a device an image of
a registry with a port is not applied to it, and the device shows
`upstream-port`.

### Fleets

```sh
api -X POST "$FLEETD/api/v1/fleets" -d '{
  "name": "f1", "device_type": "demo-a", "selector": {"region": "eu"},
  "release": "r1", "update_mode": "safe", "config_values": {"interval": "5"}}'

api -X PATCH "$FLEETD/api/v1/fleets/f1" -d '{"release": "r2"}'
```

Only `name` and `device_type` are required; a fleet without a release leaves
its members on their type's default. A `PATCH` sends only what changes; a
`selector` or `config_values` replaces the whole map, and `null` clears the
release. The answer carries the change's number in `change`. Deleting a
fleet leaves its members in no fleet, on their override or their type's
default.

### Devices

A device is added only by approving its enrollment
([Enrollment](#enrollment)). After that you label it, override it, read it
and, when it is retired, delete it. Deleting a device also removes its
enrollment request, so it can enroll again with a new token.

```sh
# A string sets a label, null removes it; other labels stay.
api -X PATCH "$FLEETD/api/v1/devices/$DID/labels" -d '{"region": "eu", "test": null}'

# Pin one device to a release, whatever its fleet says.
api -X PUT "$FLEETD/api/v1/devices/$DID/override" -d '{"release": "r2"}'

# The online members of a fleet. Filters combine with AND; label repeats.
api "$FLEETD/api/v1/devices?fleet=f1&state=online"
```

The fields you will read most:

| Field | Meaning |
|---|---|
| `state` | `enrolled` (never reported), `online` (reported less than 180 s ago) or `offline` |
| `fleet`, `override` | where its release and update mode come from |
| `desired` | its desired state, with the `change` it was worked out under ([desired-state.md](desired-state.md)). Images are as the release names them: the registry front, when there is one, is put before them only in what the device is sent |
| `actual`, `last_seen` | its last inventory, kept whole as the device sent it ([device.md](device.md#the-inventory)), and when it arrived |
| `certificate` | expiry and CA (hex SHA-256 of the CA's certificate) of the certificate last issued to it |

A device's report is not a change: it takes no change number and makes no
audit entry.

## Rolling out a release

This is the typical path of new software to a fleet.

```mermaid
sequenceDiagram
    actor Op as Operator
    participant F as fleetd
    participant D as Device (app agent)
    Note over F,D: fleetd and the device talk over the MQTT broker
    Op->>F: POST /api/v1/releases (r2)
    F-->>Op: 201 release r2
    Op->>F: PATCH /api/v1/fleets/f1 {"release": "r2"}
    F->>F: work out the members' desired states under change 8
    F-->>Op: 200 fleet, "change": 8
    F->>D: nudge
    D-->>F: acknowledge
    D->>F: ask for its desired state
    F-->>D: desired state, change 8
    D->>D: stage, then activate (or hold, in safe mode)
    D->>F: inventory, "desired_change": 8
    Op->>F: GET /api/v1/devices?fleet=f1
    F-->>Op: devices with desired and actual
```

1. Create the release ([Device types and releases](#device-types-and-releases)).
2. Point the fleet at it with `PATCH /api/v1/fleets/f1`. To try it on one
   device first, set that device's override instead.
3. Watch `GET /api/v1/devices?fleet=f1`. A device has taken in the change
   when its `actual.desired_change` equals its `desired.change`. Progress is
   in `actual.apps[].update.state` and `actual.os_update.state` (`updated`,
   `failed`, `rolled-back`, …; [device.md](device.md#the-inventory)).
4. In update mode `safe`, disruptive changes stop in `awaiting-approval`;
   approve them ([Approvals](#approvals)).
5. To roll back, point the fleet at the previous release.

A device that misses the nudge asks for its desired state when it connects,
and every 900 s by itself.

## Updating on demand

The fleet service nudges devices by itself after every change. An update on
demand nudges them anyway and tells you which ones respond, or
[forces](#forcing) held changes through. It changes neither a desired state
nor a stored report.

```sh
api -X POST "$FLEETD/api/v1/fleets/f1/update" -d '{"wait_seconds": 30}'
```

```json
{"nudges": [{"did": "0123456789abcdef0123456789abcdef", "state": "acknowledged"}]}
```

`POST /api/v1/devices/<did>/update` does the same for one device. The body
is optional; each field is too:

| Field | Default | Meaning |
|---|---|---|
| `ttl_seconds` | 300 | how long each nudge lives (1 to 86400) |
| `wait_seconds` | 10 | how long the answer waits at most (1 to 300) |
| `force` | `false` | activate held changes without approval ([Forcing](#forcing)) |

| `state` | Meaning |
|---|---|
| `acknowledged` | the device responded within the time-to-live |
| `expired` | the time-to-live ended without a response, or the nudge could not be sent (no broker connection) |
| `sent` | `wait_seconds` ended first |

The answer comes as soon as every nudge is settled. A refused update sends
no nudge and is not in the audit log.

## Approvals

In update mode `safe`, a device holds back every change that would disturb
it: an app's restart, the removal of a running app, the stop of a running
feature, and the reboot into a new OS image. Each needs two approvals, in
either order: **the operator's**, given here, and **the device's**, its
signal `safe-to-update` being exactly `true`
([device.md](device.md#approvals)). The operator decides whether the change
is wanted; the device decides whether now is a good time.

```mermaid
stateDiagram-v2
    state "awaiting-approval" as awaiting
    state "denied" as denied
    state "activated (leaves the list)" as activated
    [*] --> awaiting: a device in safe mode stages a disruptive change
    awaiting --> denied: operator denies
    denied --> awaiting: operator approves
    awaiting --> activated: operator approved and safe-to-update is true
    awaiting --> activated: forced update
    awaiting --> [*]: the desired state no longer asks for it
    denied --> [*]: the desired state no longer asks for it
    activated --> [*]
```

An approved change stays `awaiting-approval`, reason `device-not-safe`,
until the device's signal turns `true`.

```sh
api "$FLEETD/api/v1/approvals"
api -X POST "$FLEETD/api/v1/approvals/$DID/app-ticker-extra-5c0f1e2d3a4b/approve"
```

```json
{"approvals": [{"did": "0123456789abcdef0123456789abcdef",
                "id": "app-ticker-extra-5c0f1e2d3a4b", "kind": "app", "target": "ticker-extra",
                "summary": "restart ticker-extra for revision 5c0f1e2d3a4b",
                "state": "awaiting-approval", "reason": "device-not-safe",
                "decision": "approved", "decided_by": "3f2c…", "decided_at": "2026-12-12T09:30:00Z"}]}
```

The list holds what each device's last report lists (an `offline` device
too), filtered by `?did=`. The id names the change, such as
`app-<name>-<12 hex digits of the revision>` or `os-<12 hex digits of the
digest>`; a new revision or image is a new change, without a decision.
`/deny` works like `/approve`.

A decision replaces the one before it, is recorded in the audit log, and
nudges the device, which gets every decision in its desired state. It is
stored even while the broker is unreachable; the device finds it when it
connects. A decision holds until the device's report no longer lists the
change, because it was activated or is no longer wanted. Deciding on a
change the device never listed is 404 `unknown-change`; on one that is over,
409 `wrong-state`.

### Forcing

When you cannot wait for the device to say it is safe, for example for an
urgent fix, update with `"force": true`. Each device activates every change
it holds under its current desired state, and every one it stages later
under that desired state, without either approval. A change you denied
stays denied.

```sh
api -X POST "$FLEETD/api/v1/devices/$DID/update" -d '{"force": true}'
```

Forcing needs `approvals:force` beside `devices:write` or `fleets:write`;
without it the whole update is refused with 403 and nothing is sent. The
force belongs to the device's current change number
([desired-state.md](desired-state.md#change-numbers)): the next change of
its desired state comes without it. What force activated is marked
`"forced": true` in the device's report, and the audit log records
`approval.force` per device and `approval.forced` per change the device
reports as forced.

## Features and entitlements

A **feature** is an app of class `feature-on-demand` in a release: software
that ships with the release but runs only on the devices that should have
it. A device gets a feature of its release in two ways:

- **an add**, to the device or to its fleet: for features you roll out;
- **an entitlement**, the device's right to a feature, optionally until a
  date: for features a customer bought, for example.

A feature may name a `signal` (`<name>=<value>`): the device runs it only
while that signal has that value. An add with `prestage` installs the
feature ahead of the signal, so it starts at once when the signal turns on
([desired-state.md](desired-state.md#features)).

```sh
# Add a feature to a fleet, installed ahead of its signal.
api -X PUT "$FLEETD/api/v1/fleets/f1/features/ticker-ondemand" -d '{"prestage": true}'

# Entitle one device until the end of 31 January 2030 (UTC).
api -X PUT "$FLEETD/api/v1/devices/$DID/entitlements/ticker-ondemand" -d '{"until": "2030-01-31"}'

# Entitlements in force.
api "$FLEETD/api/v1/entitlements?did=$DID"
```

An add must name a feature of the release in force (the fleet's `release`,
or the release of the device's desired state), else it is 404
`unknown-feature`. An entitlement need not: it takes effect for whichever
release of the device lists the feature. A grant or add replaces an earlier
one of the same feature; a remove answers 200 whether or not there was an
add. An entitlement without `until` never ends; one with it ends at that
time, and the fleet service removes ended entitlements when it starts and
once a minute.

Every add, remove, grant, revoke and end works out the devices' desired
states before it answers, and nudges the devices that changed. A deleted
fleet or device takes its adds and entitlements with it.

## Metrics

A device can record resource metrics in QM with Performance Co-Pilot. The
API only switches that recording on or off and sets its sampling interval;
the values stay on the device and the fleet service never receives them.
How to read a recording off a device and convert it to OpenTelemetry is in
[device.md](device.md#metrics).

```sh
api -X PUT "$FLEETD/api/v1/fleets/f1/metrics" -d '{"enabled": true, "interval_seconds": 5}'
```

A setting is `{"enabled", "interval_seconds"}` (1 to 10, default 10). A
fleet has one (`metrics`); a device may have its own (`metrics_override`,
set with `PUT` and cleared with `DELETE /api/v1/devices/<did>/metrics`). A
device uses its own, else its fleet's, else off
([desired-state.md](desired-state.md#metrics)). A `PUT` replaces the whole
setting. An unknown fleet or DID is 404 `not-found` here, not
`unknown-fleet` or `unknown-device`.

Each device reports where its recording stands in `actual.metrics`;
`fleetctl`'s `--wait` ([cli.md](cli.md#fleets-and-devices)) and the MCP
tools' `wait_seconds` ([mcp.md](mcp.md#waiting-for-metrics)) wait for it.

## Enrollment

A new device joins in three steps: you give it a one-time enrollment token,
it sends an enrollment request signed with its own key, and you approve the
request, which issues its certificate and adds the device. The device's
side and the signer are in [enrollment.md](enrollment.md).

```sh
# One token, valid for 48 hours (default 24h, at most 7d).
api -X POST "$FLEETD/api/v1/enrollment-tokens" -d '{"count": 1, "ttl": "48h"}'

# Requests that wait for you.
api "$FLEETD/api/v1/enrollments?state=pending"

# Approve one, labelling the new device; or deny it with a reason.
api -X POST "$FLEETD/api/v1/enrollments/$DID/approve" -d '{"labels": {"region": "eu"}}'
api -X POST "$FLEETD/api/v1/enrollments/$DID/deny" -d '{"reason": "not one of ours"}'
```

A token's plaintext is in the creation's answer only; the fleet service
keeps its SHA-256, and no other answer, audit entry or log line holds it.
Only an unused token can be revoked.

A request is `pending`, `approved` or `rejected`. Approve and deny need a
`pending` request; `/reopen` makes a `rejected` one `pending` again, without
a new token. Anything else is 409 `wrong-state`. An approval that fails
leaves the request `pending`, with no device and no certificate: 404
`unknown-device-type` when the request's device type does not exist yet
(create it, then approve again), 503 `unavailable` when the signer is not
configured, refuses, or does not answer within 30 s
([enrollment.md](enrollment.md#the-cert-manager-signer)), 409 `did-in-use`
when a device has the DID by then.

Approving a request and deleting a device change who the MQTT broker admits:
with `FLEETD_BROKER_URL` set, the fleet service publishes its devices' DIDs
to the broker within 5 s ([broker.md](broker.md#the-fleet-services-side)).

## Status

`GET /api/v1/status` (`devices:read`) tells you whether the fleet service
reaches its broker and how many devices are in each state:

```json
{"broker": "connected", "devices": {"online": 2, "offline": 1, "enrolled": 0}}
```

`broker` is `connected` or `unreachable`; it is `unreachable` when no broker is configured.

## `GET /api/v1/ca`

Any valid credential may read the CA certificates the fleet service trusts,
to give them to a client or to follow the replacement of a CA:

```json
{"certificates": [{"pem": "-----BEGIN CERTIFICATE-----\n…", "not_after": "2036-12-11T09:00:00Z"}],
 "replacing": false, "overlap": null}
```

The certificates are read from the file `FLEETD_CA_CERT_FILE` names on every
request. While a CA is being replaced
([enrollment.md](enrollment.md#replacing-the-ca)), the old CA's certificate
is listed too, `replacing` is true, and `overlap` gives `started_at`,
`ends_at`, the two CAs, and `devices_under_old_ca`: the devices whose last
certificate is still under the old CA. When that reaches 0, every device has
moved. Without a readable CA certificate the answer is 503 `unavailable`,
naming `FLEETD_CA_CERT_FILE`.

## The audit log

The audit log answers "who changed what, and when". The fleet service
records every request under `/api/v1` that changes something (not GET, HEAD
or OPTIONS), carries an operator credential, and succeeds. That includes
apikit's own changes and changes made through MCP tools. Reads, refusals,
and the device's enrollment requests are never recorded.

```json
{"id": 42, "time": "2026-12-11T09:30:00.123456789Z",
 "user": "admin-token", "credential": {"kind": "admin_token", "id": ""},
 "action": "fleet.set", "resource": "fleets/f1", "request_id": "6b1d…"}
```

`user` is the user's id, `admin-token`, or `device` for entries a device
causes; `credential.kind` is `admin_token`, `api_key`, `pat` or `device`;
`request_id` is the answer's `X-Request-ID`. A change without a name of its
own is recorded under its method and route.

| `action` | `resource` |
|---|---|
| `device-type.create`, `.set`, `.delete` | `device-types/<name>` |
| `release.create`, `.delete` | `releases/<name>` |
| `fleet.create`, `.set`, `.delete`, `.metrics-set`, `.update` | `fleets/<name>` |
| `device.label`, `.override-set`, `.override-clear`, `.metrics-set`, `.metrics-clear`, `.delete`, `.update` | `devices/<did>` |
| `feature.add`, `feature.remove` | `fleets/<name>/features/<feature>`, `devices/<did>/features/<feature>` |
| `entitlement.grant`, `entitlement.revoke` | `devices/<did>/entitlements/<feature>` |
| `approval.approve`, `approval.deny`, `approval.forced` | `approvals/<did>/<change>` |
| `approval.force` | `approvals/<did>/<id>,<id>,…` (the changes that waited) |
| `enrollment-token.create`, `enrollment-token.revoke` | `enrollment-tokens/<id>` (`enrollment-tokens` for several created at once) |
| `enrollment.approve`, `.deny`, `.reopen` | `enrollments/<did>` |
| `device.certificate.renew` | `devices/<did>`, by the user `device` ([enrollment.md](enrollment.md#renewing-a-certificate)) |

Entries are kept 90 days. Read them newest first with `GET /api/v1/audit`
(`audit:read`), filtered by `since` (RFC 3339), `user` and `resource` (the
resource or anything below it), and paged as [lists](#lists) are:

```sh
api "$FLEETD/api/v1/audit?resource=fleets/f1&since=2026-12-01T00:00:00Z"
```
