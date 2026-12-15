# The fleet service's REST API

`fleetd serve` serves apikit's REST API (users, keys, personal access
tokens, organizations, OAuth login) under `/api/v1`, apikit's probes at the
root, and the fleet service's own endpoints below. It speaks plain HTTP on a
loopback address unless told otherwise; TLS ends in front of it (locally at
`fleetd proxy`). [api/openapi.yaml](../api/openapi.yaml) describes the fleet
service's own endpoints, the device's enrollment endpoints and the probes in
OpenAPI 3.1. The same port serves the MCP server at `/mcp`, with one tool for
every action below and the same credentials ([mcp.md](mcp.md)).

## Probes

| Route | Answer |
|---|---|
| `GET /healthz` | 200 `{"status":"ok"}` |
| `GET /readyz` | 200 `{"status":"ready"}` while the database can be read **and written**; otherwise 503 `{"status":"not ready"}`. It depends on nothing else. |
| `GET /version` | 200 `{"go_version","build_time","commit","mount_point"}` (apikit's fields; `go_version` holds the build's version) |

## Credentials

Every route under `/api/v1` except apikit's OAuth login needs
`Authorization: Bearer <credential>`: the admin token, an API key from a
login, or a personal access token (PAT). The admin token and API keys may do
everything; a PAT only what its permissions say.

The fleet service registers these permissions for PATs:
`device_types:read`, `device_types:write`, `fleets:read`, `fleets:write`,
`releases:read`, `releases:write`, `devices:read`, `devices:write`,
`enrollments:read`, `enrollments:write`, `audit:read`, `approvals:read`,
`approvals:write`, `approvals:force`, `entitlements:read`,
`entitlements:write`. A PAT requested with
any other permission is refused with 400 `invalid-request`
(`unknown permission: <p>`) and no token is made.

An admin creates a local user, one with no identity provider, with
`POST /api/v1/users` and no `provider`, and a PAT for it with
`POST /api/v1/users/:id/tokens`. A token for a user who logged in through an
identity provider is refused with 409 `tokens can be created only for local
users`.

## Errors

Every error answer is apikit's envelope with an `error_type`:

```json
{"error": {"code": 403, "message": "insufficient permissions", "error_type": "forbidden"}}
```

`code` is the HTTP status. Locally, when `fleetd serve` does not answer, the
TLS proxy answers 502 with the envelope and `error_type` `unavailable`. The
fleet service's own handlers name their `error_type` where the status alone
does not say enough (`unknown-device-type`, `unknown-release`,
`unknown-fleet`, `unknown-device`, `already-exists`, `not-pinned`,
`type-mismatch`, `in-use`, `unknown-enrollment-token`, `unknown-enrollment`,
`wrong-state`, `invalid-enrollment-token`, `did-in-use`, `too-many-pending`;
see [Device types and releases](#device-types-and-releases), [Fleets and
devices](#fleets-and-devices) and [Enrollment](#enrollment)). apikit's own handlers answer
without an `error_type`; the fleet service adds one from the status, keeping
`code` and `message`, and keeps an `error_type` a handler set:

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

No credential, an unknown one, or a PAT past its expiry: 401
`unauthenticated`. A PAT without the permission an action needs, or a
credential that is not admin asking to create a user or a token for another
user: 403 `forbidden`, and nothing changes.

## `GET /api/v1/ca`

Any valid credential. Answers every CA certificate the fleet service
trusts: the certificates of the file `FLEETD_CA_CERT_FILE` names, read on
each request, and, while a CA is being replaced, the old CA's:

```json
{"certificates": [{"pem": "-----BEGIN CERTIFICATE-----\n…", "not_after": "2036-12-11T09:00:00Z"}], "replacing": false, "overlap": null}
```

While an overlap runs ([enrollment.md](enrollment.md#replacing-the-ca)),
`replacing` is true and `overlap` says how far it is:

```json
{"certificates": [{"pem": "…", "not_after": "…"}, {"pem": "…", "not_after": "…"}], "replacing": true,
 "overlap": {"started_at": "2026-12-11T09:00:00Z", "ends_at": "2027-01-10T09:00:00Z",
             "old_ca": "<hex SHA-256 of the old CA's certificate>", "new_ca": "<hex SHA-256 of the new CA's certificate>",
             "devices_under_old_ca": 2}}
```

`started_at` and `ends_at` are RFC 3339 in whole seconds. `old_ca` and
`new_ca` name a CA as a device's `certificate.ca` does.
`devices_under_old_ca` counts the devices whose last issued certificate is
under the old CA, online or not.

When `FLEETD_CA_CERT_FILE` is unset, the file does not exist or cannot be
read, or it holds no PEM certificate, the answer is 503 `unavailable` with a
message naming `FLEETD_CA_CERT_FILE` (for example `no CA certificate is
configured: FLEETD_CA_CERT_FILE is not set`).

## The audit log

The fleet service records one entry for every request under `/api/v1` whose
method is not GET, HEAD or OPTIONS, that carries an operator credential, and
that is answered with a 2xx status: the changes apikit's own handlers make
(users, keys, tokens) included, and the changes an MCP tool makes, whose REST
request goes through the same handlers with the caller's credential and a
request id of its own. Reads, refusals and requests without a credential are
not recorded, nor are the requests to `/mcp` themselves. An entry:

```json
{
  "id": 42,
  "time": "2026-12-11T09:30:00.123456789Z",
  "user": "admin-token",
  "credential": {"kind": "admin_token", "id": ""},
  "action": "POST /api/v1/users/:id/tokens",
  "resource": "users/3f2c…/tokens",
  "request_id": "6b1d…"
}
```

- `user`: the user's id, or `admin-token` for the admin token.
- `credential.kind`: `admin_token`, `api_key` or `pat`; `credential.id`: the
  key's or the token's id (empty for the admin token).
- `action` and `resource`: what the handler named with `audit.Name(c,
  action, resource)` (package `internal/audit`), such as `device-type.create`
  and `device-types/demo-a`; otherwise the method and the route, and the
  request's path below `/api/v1`.
- `request_id`: the answer's `X-Request-ID` header.

Three kinds of entry are written beside these. A certificate issued to a
device that asked for a new one over the broker writes one
`device.certificate.renew` on `devices/<did>`, with the user `device`, the
credential `{"kind": "device", "id": "<did>"}` and no request id
([enrollment.md](enrollment.md#renewing-a-certificate)). A forced update on demand
writes one `approval.force` for each device it tells, with the request's
user, credential and request id, and a device's report that shows a change
as forced writes one `approval.forced`, with the user `device`, the
credential `{"kind": "device", "id": "<did>"}` and no request id
([Approvals](#approvals)).

A failed write of an entry is logged and counted and never changes the
answer. Entries are kept in the table `audit_entries` of the fleet service's
database; an entry 90 days old is never returned, and such entries are
removed when the fleet service starts and every 24 hours after.

### `GET /api/v1/audit`

Needs `audit:read` (the admin token and API keys have it). Answers entries
newest first:

```json
{"items": [ … ], "next_cursor": "djE6MTU2"}
```

| Parameter | Meaning |
|---|---|
| `since` | RFC 3339 time; only entries made at or after it |
| `user` | only entries of this user id, or `admin-token` |
| `resource` | only entries whose resource equals it or begins with it followed by `/` |
| `limit` | 1 to 1000; 100 when left out |
| `cursor` | the `next_cursor` of the previous page |

`next_cursor` is left out on the last page; following it gives every entry
once. A parameter the fleet service cannot use is refused with 400
`invalid-request` naming it: `invalid since: "<v>" is not an RFC 3339 time,
such as 2026-12-01T00:00:00Z`, `invalid limit: "<v>" is not an integer from
1 to 1000`, `invalid cursor: not a cursor this service issued`.

## Lists

Every list of the fleet service's own resources (device types, releases,
fleets and devices; the audit log, the enrollment tokens and the enrollment
requests page newest first) answers one page in the order of the items'
names, devices in the order of their DIDs:

```json
{"items": [ … ], "next_cursor": "djE6ZGV2aWNlLXR5cGVzOmRlbW8tYQ"}
```

| Parameter | Meaning |
|---|---|
| `limit` | 1 to 1000; 100 when left out |
| `cursor` | the `next_cursor` of the previous page of the same list |

`items` is `[]` when nothing matches. `next_cursor` is left out on the last
page; following the cursors gives every item once, also when items are
created between the calls with names before the cursor. A cursor is opaque
and belongs to the list that issued it. A `limit` that is not an integer from
1 to 1000, or a cursor the list did not issue, is refused with 400
`invalid-request` naming the parameter: `invalid limit: "<v>" is not an
integer from 1 to 1000`, `invalid cursor: not a cursor the fleet service
issued for this list`.

## Device types and releases

A device type is a kind of device; a release is what devices of one device
type run, pinned by digest, and is never changed once it is created. Both
need `device_types:<read|write>` or `releases:<read|write>`: `read` for a list
and a show, `write` for everything else. A PAT without it is refused with 403
`forbidden` before anything else is looked at.

Names of device types and releases are 1 to 63 characters of `a-z`, `0-9`,
`.`, `_` and `-`, starting with a letter or a digit. A body is one JSON
object; a field the endpoint does not know is refused. Every invalid body is
refused with 400 `invalid-request` and a message naming the field
(`body` when it is not one JSON object), for example `invalid architecture:
"arm" is not aarch64 or x86_64`, `missing apps[0].class: …` or `invalid
body: unknown field "default_release"`.

A change that the database does not take is refused with 503 `unavailable`
(`the change could not be written to the database; try again later`); a
read that fails is 500 `internal`.

Every change is in the audit log with its own action and resource:

| Request | `action` | `resource` |
|---|---|---|
| `POST /api/v1/device-types` | `device-type.create` | `device-types/<name>` |
| `PATCH /api/v1/device-types/<name>` | `device-type.set` | `device-types/<name>` |
| `DELETE /api/v1/device-types/<name>` | `device-type.delete` | `device-types/<name>` |
| `POST /api/v1/releases` | `release.create` | `releases/<name>` |
| `DELETE /api/v1/releases/<name>` | `release.delete` | `releases/<name>` |

### Device types

```json
{
  "name": "demo-a",
  "os_image_repository": "ghcr.io/example/demo-os",
  "architecture": "aarch64",
  "default_release": null,
  "created_at": "2026-12-11T09:30:00Z"
}
```

| Request | Answer |
|---|---|
| `POST /api/v1/device-types` with `name`, `os_image_repository` (not empty) and `architecture` (`aarch64` or `x86_64`) | 201 with the device type, `default_release` null; 409 `already-exists` when the name is taken |
| `GET /api/v1/device-types` | 200, a page of device types (see [Lists](#lists)) |
| `GET /api/v1/device-types/<name>` | 200 with the device type |
| `PATCH /api/v1/device-types/<name>` with exactly `{"default_release": "<release>"}` or `{"default_release": null}` | 200 with the device type, its default release set, or cleared by null; 404 `unknown-release` for a name no release has; 409 `type-mismatch` for a release of another device type; 400 `invalid-request` for any other field. The desired state of every device of the type is worked out again in the same transaction ([desired-state.md](desired-state.md)); when it cannot be, 503 `unavailable` and the default stays as it was |
| `DELETE /api/v1/device-types/<name>` | 204 with no body; 409 `in-use` while a release, a fleet or a device is of it |

A name no device type has is 404 `unknown-device-type` (`unknown device type
"<name>"`), for a show, a change, a delete, and a release that names it.

### Releases

```json
{
  "name": "r1",
  "device_type": "demo-a",
  "os_image_digest": "sha256:<64 hexadecimal characters>",
  "apps": [
    {
      "name": "ticker",
      "class": "independent",
      "image": "ghcr.io/example/ticker@sha256:<64 hexadecimal characters>",
      "config_files": [{"path": "/etc/ticker.conf", "content": "interval=5\n"}],
      "activation": "restart",
      "min_os_version": null
    }
  ],
  "created_at": "2026-12-11T09:31:00Z"
}
```

| Request | Answer |
|---|---|
| `POST /api/v1/releases` | 201 with the release; 404 `unknown-device-type` when `device_type` names none; 409 `already-exists` when the name is taken, by a release of any device type |
| `GET /api/v1/releases[?type=<device type>]` | 200, a page of releases (see [Lists](#lists)), only those of the device type when `type` is given (an empty page for one that does not exist) |
| `GET /api/v1/releases/<name>` | 200 with the release, exactly as it was created |
| `DELETE /api/v1/releases/<name>` | 204 with no body; 409 `in-use` while a device type names it as its default, a fleet as its release, or a device in its override or its desired state |

There is no request that changes a release: `PUT` and `PATCH` are not
served. A name no release has is 404 `unknown-release` (`unknown release
"<name>"`), for a show, a delete, and a default release that names it.

The body of `POST /api/v1/releases` holds `name`, `device_type`,
`os_image_digest` and `apps` (`[]` for none). Each app has:

- `name`, unique in the release: letters, digits, `.`, `_` and `-` of
  ASCII, the first of them neither `.` nor `-`;
- `class`: `platform-bound` (comes with the OS image, and has no `image`),
  `independent` or `feature-on-demand` (both need an `image`);
- `image`: a full image reference ending in `@sha256:` and 64 hexadecimal
  characters;
- `config_files` (optional): a list of `{"path", "content"}`, `content`
  `""` when left out. A `path` is absolute and names a file, has no `.` or
  `..` on its way, and holds no control character, no white space and none
  of `:`, `%`, `$`, `"`, `'` and `\`;
- `activation`: `restart`, `reload` or `none`;
- `min_os_version` (optional): not empty when given;
- `signal` (optional, on an app of class `feature-on-demand` only): one
  `<name>=<value>`, split at its first `=`. The name is a lower-case letter
  followed by up to 63 of `a-z`, `0-9` and `-`; the value is 1 to 256
  characters without a control character. See
  [Features and entitlements](#features-and-entitlements).

A name or a path outside these rules is 400 `invalid-request` naming the
field (`apps[1].name`, `apps[2].config_files[0].path`): a device could not
use it, and would report the app `failed`, reason `stage-failed`. A name
that a unit of the OS image has too is not refused here; the device reports
that app `failed`, reason `unit-not-ours`.

In the answer, `config_files` is always a list and `image` and
`min_os_version` are null when not given. An app of class
`feature-on-demand` has `signal`, null when it names none; an app of another
class has no such key. A `signal` on an app of another class, or one that is
not such a pair, is 400 `invalid-request` naming `apps[<i>].signal` and the
app.

An image named by a tag instead of a digest is refused with 409 `not-pinned`
naming it, once the rest of the body is valid: an `os_image_digest` that is a
tag (`latest`, `9.0`), or an app `image` that is a reference without a digest
(`ghcr.io/ns/ticker:1.0`, `ghcr.io/ns/ticker`). A value that is neither a
digest nor a tag, or an `image` that is not an image reference, is 400
`invalid-request`.

### Deleting what is referred to

A delete is refused with 409 `in-use` while anything refers to the object,
and nothing is deleted. The message names up to 10 of the references, as
resources, and their number: `device type "demo-a" is in use by 12
references: releases/r01, …, releases/r10 and 2 more`. A device type is
referred to by its releases; a release by the device types whose default it
is, by the fleets of its device type (`fleets/<name>`) and the devices of it
(`devices/<did>`); a release by the device types whose default it is, the
fleets that name it, and the devices whose override or desired state names
it (a device in `fleet-conflict` or with a `render-error` keeps a desired
state that may name a release nothing else does). Each resource
registers its references with the catalog
(`catalog.Store.RegisterReferences`), and every delete asks all of them.

## Fleets and devices

A fleet gives the devices of one device type whose labels match its selector
a release, an update mode and config values; a device may be overridden
alone. From these the fleet service works out each device's fleet,
conditions and desired state, by the rules of
[desired-state.md](desired-state.md), before it answers the change that
alters them. Fleets need `fleets:<read|write>`, devices
`devices:<read|write>`: `read` for a list and a show, `write` for everything
else. A PAT without it is refused with 403 `forbidden` before anything else
is looked at, and nothing changes.

A body is one JSON object and a field the endpoint does not know is refused.
Every invalid body is refused with 400 `invalid-request` and a message
naming the field, and the key where there is one (`invalid selector: the
value of "region" is empty`, `invalid labels: key "" is empty`). A change
the database does not take is 503 `unavailable`; a read that fails is 500
`internal`.

Every change is in the audit log with its own action and resource; working
out desired states records nothing:

| Request | `action` | `resource` |
|---|---|---|
| `POST /api/v1/fleets` | `fleet.create` | `fleets/<name>` |
| `PATCH /api/v1/fleets/<name>` | `fleet.set` | `fleets/<name>` |
| `DELETE /api/v1/fleets/<name>` | `fleet.delete` | `fleets/<name>` |
| `PATCH /api/v1/devices/<did>/labels` | `device.label` | `devices/<did>` |
| `PUT /api/v1/devices/<did>/override` | `device.override-set` | `devices/<did>` |
| `DELETE /api/v1/devices/<did>/override` | `device.override-clear` | `devices/<did>` |
| `PUT /api/v1/fleets/<name>/metrics` | `fleet.metrics-set` | `fleets/<name>` |
| `PUT /api/v1/devices/<did>/metrics` | `device.metrics-set` | `devices/<did>` |
| `DELETE /api/v1/devices/<did>/metrics` | `device.metrics-clear` | `devices/<did>` |
| `DELETE /api/v1/devices/<did>` | `device.delete` | `devices/<did>` |
| `POST /api/v1/devices/<did>/update` | `device.update` | `devices/<did>` |
| `POST /api/v1/fleets/<name>/update` | `fleet.update` | `fleets/<name>` |

`change` on a fleet and on a device is the number of its own last change,
and the answer of every change carries it; see [Change
numbers](desired-state.md#change-numbers).

### Fleets

```json
{
  "name": "f1",
  "device_type": "demo-a",
  "selector": {"region": "eu"},
  "release": "r1",
  "update_mode": "automatic",
  "config_values": {"interval": "5"},
  "features": [{"feature": "ticker-ondemand", "prestage": true}],
  "metrics": {"enabled": false, "interval_seconds": 10},
  "change": 7,
  "created_at": "2026-12-11T09:40:00Z"
}
```

| Request | Answer |
|---|---|
| `POST /api/v1/fleets` with `name`, `device_type` and optionally `selector`, `release` (a name or null), `update_mode` and `config_values` | 201 with the fleet; `update_mode` is `automatic`, `selector` and `config_values` `{}` and `release` null when left out; 409 `already-exists` when the name is taken |
| `GET /api/v1/fleets` | 200, a page of fleets (see [Lists](#lists)) |
| `GET /api/v1/fleets/<name>` | 200 with the fleet |
| `PATCH /api/v1/fleets/<name>` with one or more of `release` (a name, or null to clear it), `selector`, `update_mode` and `config_values` | 200 with the fleet and the change's number in `change`; a part the body does not carry stays as it was, and `selector` or `config_values` replaces the whole map. `name` or `device_type` in the body is 400 (`invalid name: the name of a fleet cannot be changed`); a body with no part is 400 `missing change: …` |
| `DELETE /api/v1/fleets/<name>` | 204 with no body; its members are left in no fleet and take their release from their override or their type's default |

A fleet's name follows the rule of device type names. Its `update_mode` is
`automatic` or `safe`. `selector` and `config_values` are JSON objects of
strings (`{}` for none) whose keys and values are 1 to 63 characters. A fleet
without a release leaves its members on their type's default release.

A `device_type` no device type has is 404 `unknown-device-type`; a
`release` no release has is 404 `unknown-release`; a release of another
device type is 409 `type-mismatch` (`invalid release: release "rb" is of
device type "demo-b", not "demo-a"`), on create and on change. A name no
fleet has is 404 `unknown-fleet` (`unknown fleet "<name>"`), for a show, a
change and a delete, except a change of its metrics setting, which is 404
`not-found` ([Metrics](#metrics)).

### Devices

```json
{
  "did": "0123456789abcdef0123456789abcdef",
  "device_type": "demo-a",
  "labels": {"region": "eu"},
  "state": "enrolled",
  "fleet": "f1",
  "override": null,
  "metrics_override": null,
  "conditions": [],
  "desired": {"release": "r1", "update_mode": "automatic", "apps": [ … ], "features": [ … ], "available_features": [ … ], "metrics": {"enabled": false, "interval_seconds": 10}, "change": 7},
  "actual": {"did": "0123456789abcdef0123456789abcdef", "sent_at": "2026-12-11T09:40:00.123Z", "desired_change": 7, … },
  "last_seen": "2026-12-11T09:40:00.2Z",
  "certificate": {"not_after": "2027-12-11T09:35:00Z", "ca": "<hex SHA-256 of the CA's certificate>"},
  "change": 3,
  "created_at": "2026-12-11T09:35:00Z"
}
```

`certificate` is what the fleet service recorded of the certificate it last
issued the device, at its approval and at every renewal: when it expires and
the CA it is under, as the hexadecimal SHA-256 of that CA's certificate. A
certificate under none of the CAs the fleet service trusts is not issued to
a device ([enrollment.md](enrollment.md#renewing-a-certificate)), so `ca` is
`""` only for a certificate recorded while the CA certificates could not be
read, at an approval or at the fill described next. A device enrolled before
certificates were recorded shows what its stored enrollment certificate
says, filled in when the fleet service starts, with `""` when that
certificate is under no CA trusted then; one with nothing recorded shows
`null`.

A device is added when its enrollment is approved ([Enrollment](#enrollment));
no other request of this API adds one. Deleting a device also removes the
enrollment request of its DID, so the device can enroll again with a new
token. Its DID is 32 lowercase hexadecimal
characters. `fleet` is
null for a device in no fleet; `override` is null, or `{"release",
"update_mode"}` with the part it does not set null. `metrics_override` is
the device's own [metrics setting](#metrics), null for none. `conditions` and
`desired` are described in [desired-state.md](desired-state.md).

`actual` is the device's last inventory, the report of what it runs
([device.md](device.md#the-inventory)), as the device sent it: the fleet
service keeps the JSON object whole, keys it does not know included, and
replaces it with the next one. `last_seen` is when it arrived. Both are null
for a device that never reported. A report is not a change: it takes no
change number and makes no audit entry.

`state` is worked out when the device is read, from `last_seen` and the fleet
service's clock:

| `state` | When |
|---|---|
| `enrolled` | the device has never reported |
| `online` | its last report arrived less than 180 s ago |
| `offline` | its last report arrived 180 s ago or earlier |

| Request | Answer |
|---|---|
| `GET /api/v1/devices[?fleet=<name>&type=<device type>&label=<k>=<v>…&state=<state>]` | 200, a page of devices (see [Lists](#lists)) that match every filter given |
| `GET /api/v1/devices/<did>` | 200 with the device |
| `PATCH /api/v1/devices/<did>/labels` with a JSON object of label keys, each a string to set or null to remove | 200 with the device and the change's number in `change`; the other labels stay. One key or value that is empty or longer than 63 characters, or a value that is neither a string nor null, refuses the whole body with 400 naming the key; `{}` is 400 `missing labels: …` |
| `PUT /api/v1/devices/<did>/override` with `release`, `update_mode` or both | 200 with the device and the change's number; the override is replaced, not merged. Neither part is 400 `missing release and update_mode: …`; a release no release has is 404 `unknown-release`; a release of another device type is 409 `type-mismatch` |
| `DELETE /api/v1/devices/<did>/override` | 200 with the device, `override` null, also when it had none |
| `DELETE /api/v1/devices/<did>` | 204 with no body |

A DID no device has, or a path segment that is not a DID, is 404
`unknown-device` (`unknown device "<did>"`), for every device request but
those of its metrics setting, which answer 404 `not-found`
([Metrics](#metrics)).

The device list's filters combine with AND: `fleet` keeps the members of the
fleet (an unknown fleet gives an empty page), `type` the devices of the
device type, each `label` (repeatable, `key=value`) the devices that have
that label, and `state` the devices in that state. A `label` that is not
`key=value` with both sides non-empty (`invalid label: "region" is not
key=value`), or a `state` that is not a device state (`invalid state:
"Sleeping" is not a device state (enrolled, online, offline)`), is 400
`invalid-request`.

### Updating on demand

| Request | Answer |
|---|---|
| `POST /api/v1/devices/<did>/update` (`devices:write`) | 200 with `{"nudges": [{"did": "<did>", "state": "<state>"}]}` |
| `POST /api/v1/fleets/<name>/update` (`fleets:write`) | 200 with one entry per member of the fleet, in the order of the DIDs; `{"nudges": []}` for a fleet without members |

Each sends its devices a nudge, the message that tells a device to fetch its
desired state now ([desired-state.md](desired-state.md#delivering-it-to-the-device)),
and says what became of each. The body may be left out; with one, it is
`{"ttl_seconds": n, "wait_seconds": m, "force": b}`, each optional:

| Field | Range | Default | Meaning |
|---|---|---|---|
| `ttl_seconds` | 1 to 86400 | 300 | how long each nudge lives |
| `wait_seconds` | 1 to 300 | 10 | how long the answer waits at most |
| `force` | `true` or `false` | `false` | with `true`, each device activates the changes it holds back in safe mode without either approval ([Forcing](#forcing)); needs `approvals:force` too |

| `state` | Meaning |
|---|---|
| `acknowledged` | the device's response arrived within the time-to-live |
| `expired` | the time-to-live ended without a response, the broker did not take the nudge, or the fleet service is not connected to the broker |
| `sent` | `wait_seconds` ended while the nudge was neither acknowledged nor expired |

The answer is given as soon as every nudge is settled, and after
`wait_seconds` at the latest; with a wait that is no shorter than the
time-to-live it holds no `sent`. While the fleet service is not connected to
the broker, or has none, every device is `expired` at once. A response that
arrives after its nudge expired changes nothing. An update changes neither a
device's desired state nor its stored report.

The permission is checked first, then the body, then, for an update that
forces, `approvals:force`, then the name. A time that
is not an integer in its range (`0`, `86401`, `1.5`, `300.0`, `"x"`) is 400
`invalid-request` naming the field (`invalid ttl_seconds: 0, want a whole
number of seconds from 1 to 86400`), and so is a `force` that is not the
literal `true` or `false` (`invalid force: "yes", want true or false`; `1`,
`null` and `"true"` are refused alike) and any other key of the body. A
DID no device has is 404 `unknown-device`, a name no fleet has 404
`unknown-fleet`. A refusal sends no nudge and is not in the audit log.

## Approvals

A device in update mode `safe` holds back every change that restarts an
app, removes a running app, stops a running feature that left its desired
state, or reboots the device, and lists each in its
inventory's `changes` ([device.md](device.md#approvals)). Such a change is
activated once the operator has approved it here and the device's signal
`safe-to-update` is `true`, in either order. The fleet service keeps the
changes of each device's last report, with the decision stored for each.

| Request | Permission | Answer |
|---|---|---|
| `GET /api/v1/approvals` | `approvals:read` | 200 with the pending changes |
| `POST /api/v1/approvals/<did>/<change>/approve` | `approvals:write` | 200 with the change, its `decision` `approved` |
| `POST /api/v1/approvals/<did>/<change>/deny` | `approvals:write` | 200 with the change, its `decision` `denied` |

```json
{"approvals": [{"did": "0123456789abcdef0123456789abcdef",
                "id": "app-ticker-extra-5c0f1e2d3a4b",
                "kind": "app", "target": "ticker-extra",
                "summary": "restart ticker-extra for revision 5c0f1e2d3a4b",
                "state": "awaiting-approval", "reason": "device-not-safe",
                "decision": "approved", "decided_by": "3f2c…",
                "decided_at": "2026-12-12T09:30:00Z"}]}
```

The list holds every change that the last report of its device lists, in
the order of the DIDs and then of the ids; a device that is `offline` is
listed with what its last report held. `did` narrows it to one device, and
`limit` and `cursor` page it as the other [lists](#lists) do, with
`next_cursor` beside `approvals` when there is a further page. `kind`,
`target`, `summary`, `state` (`awaiting-approval` or `denied`) and `reason`
are the device's, as last reported. `decision` is `approved`, `denied` or
null, `decided_by` the user's id, or `admin-token`, and `decided_at` when,
RFC 3339 in UTC; both are null without a decision.

An id is `app-<name>-<the first 12 hexadecimal digits of the revision>` for
an app's restart, `app-<name>-removal` for the removal of a running app, and
`os-<the first 12 hexadecimal digits of the image's digest>` for a reboot
into an OS image. A new revision or image is a new change, with no
decision.

A decision replaces the one before it, is recorded in the audit log as
`approval.approve` or `approval.deny` on `approvals/<did>/<change>`, and
nudges the device, whose desired state carries every stored decision of the
device from then on
([desired-state.md](desired-state.md#delivering-it-to-the-device)). While
the fleet service is not connected to the broker the decision is stored all
the same, and the device finds it when it connects. The body is left out or
`{}`; any other is 400 `invalid-request`.

A decision holds until a report of the device no longer lists the change:
it was activated, or the desired state asks for it no more. Nothing else
ends it, neither time nor a restart of the fleet service, and neither does
the report an agent sends when it starts, which names `desired_change` 0
and lists nothing yet. A change listed again later is pending without a
decision.

| Refusal | When |
|---|---|
| 403 `forbidden` | the credential lacks the permission; checked before anything is read |
| 404 `unknown-device` | no device has the DID |
| 404 `unknown-change` | the device never listed a change of that id |
| 409 `wrong-state` | the device listed the change once, and its last report does not: the change is over |
| 503 `unavailable` | the decision could not be stored |

A refusal stores nothing, records nothing and sends nothing. What a device
lists is taken with limits: an entry of `changes` counts when its `id` is 1
to 300 characters of letters, digits, `.`, `_` and `-` and its state is
`awaiting-approval` or `denied`, the first 256 such entries of a report are
kept, and each text is cut to 256 characters. The ids of a device are
known until the device is deleted, but past 1024 of them the ones whose
change is over are forgotten, and then answer 404 `unknown-change`.

### Forcing

An update on demand with `"force": true`
([Updating on demand](#updating-on-demand)), from a credential that carries
`approvals:force` beside `devices:write` or `fleets:write`, tells each
device concerned to activate every change of its current desired state that
it holds back, and every one it stages later under that desired state,
without the operator's approval and whatever `safe-to-update` says. A
change the operator denied stays denied. The answer is the nudges list of
the update without force.

The force belongs to the desired state's change number
([Change numbers](desired-state.md#change-numbers)): the desired state the
device fetches carries `"force": true` while it has that number, and a
later one comes without it. It is stored also when no nudge leaves, and a
`force` of `false` does not take it back. When the force cannot be stored
the answer is 500 `internal`, and no nudge is sent.

Without `approvals:force` the whole update is refused with 403 `forbidden`:
no nudge is sent, with or without force, nothing is stored and nothing is
recorded. That permission is checked before the device or the fleet is
read, so the answer is 403 for a name that does not exist as well.

The audit log holds, beside the update's own `device.update` or
`fleet.update`, one `approval.force` for each device, on
`approvals/<did>/<id>,<id>,…`: the ids of the changes that waited in
`awaiting-approval` in the device's last report, in their order, and
`approvals/<did>` when there was none. A change a device later reports as
forced (`"forced": true` in an app's `update` or in `os_update`) that was
not named there is recorded once as `approval.forced` on
`approvals/<did>/<change>`, by the user `device`.

### Status

`GET /api/v1/status` (`devices:read`) answers 200 with whether the fleet
service is connected to the broker and how many devices are in each state:

```json
{"broker": "connected", "devices": {"online": 2, "offline": 1, "enrolled": 0}}
```

`broker` is `connected` or `unreachable`; a fleet service that was given no
broker says `unreachable`. Without `devices:read` the answer is 403
`forbidden` and holds nothing of the broker or the devices. `/readyz` does
not depend on the broker.

## Features and entitlements

A feature is an app of class `feature-on-demand` that a release lists; it
may name a `signal`. A device gets a feature of its release when an operator
added it to the device or to its fleet, or when the device holds an
entitlement for it ([desired-state.md](desired-state.md#features)). The
fleet's and the device's object show the adds made there under `features`,
`[{"feature", "prestage"}]` in the order of the names, `[]` for none.

| Request | Permission | Answer |
|---|---|---|
| `PUT /api/v1/fleets/<name>/features/<feature>` | `fleets:write` | 200 `{"feature", "prestage"}` |
| `DELETE /api/v1/fleets/<name>/features/<feature>` | `fleets:write` | 200 `{"feature"}` |
| `PUT /api/v1/devices/<did>/features/<feature>` | `devices:write` | 200 `{"feature", "prestage"}` |
| `DELETE /api/v1/devices/<did>/features/<feature>` | `devices:write` | 200 `{"feature"}` |
| `PUT /api/v1/devices/<did>/entitlements/<feature>` | `entitlements:write` | 200 with the entitlement |
| `DELETE /api/v1/devices/<did>/entitlements/<feature>` | `entitlements:write` | 200 `{"did", "feature"}` |
| `GET /api/v1/entitlements` | `entitlements:read` | 200 `{"entitlements": [...]}` |

**Adding.** The body of an add is `{"prestage": <true or false>}`, `{}` or
nothing; `prestage` is false when left out, and any other key is 400
`invalid-request`. An add replaces an earlier add of the same feature there.
`prestage` has a feature with a signal installed on the device before the
signal turns on. The feature must be one the release in force lists as a
feature: the fleet's own `release`, or for a device the release of its
desired state. Otherwise the add is refused with 404 `unknown-feature`
naming the feature and the release, or saying that there is no release in
force; an unknown fleet or DID is 404 `unknown-fleet` or `unknown-device`.
The permission is checked first, then the body, then the names. The audit
action is `feature.add` on `fleets/<name>/features/<feature>` or
`devices/<did>/features/<feature>`.

**Removing.** A remove answers 200 whether the feature was added there or
not. Only one that deleted an add is recorded as `feature.remove`; the other
is recorded as any request no handler named, under its method and route. A
device that holds an entitlement for the feature, or gets it by another add,
keeps it.

**Entitlements.** An entitlement is a device's right to a feature:

```json
{"did": "0123456789abcdef0123456789abcdef",
 "feature": "ticker-ondemand",
 "until": "2030-01-31T23:59:59Z",
 "granted_by": "admin-token",
 "granted_at": "2026-12-12T10:00:00Z"}
```

The body of a grant is `{"until": <an RFC 3339 time, a date, or null>}`,
`{}` or nothing. A date such as `2030-01-31` means the end of that day in
UTC, `2030-01-31T23:59:59Z`; null or left out means no end. A grant replaces
an earlier one of the same feature. The feature's name is a name as the
catalog writes names (1 to 63 characters of `a-z`, `0-9`, `.`, `_` and `-`,
starting with a letter or a digit) and need not be in any release: the
entitlement takes effect for whichever release of the device lists the
feature. `granted_by` is the user of the credential, `admin-token` for the
admin token. An `until` that is not after the fleet service's clock, is
after `2261-12-31T23:59:59Z`, the latest end an entitlement can have, or is
no time and no date, and a feature name that is no such name, are 400
`invalid-request` naming `until` or the feature; a DID no device has is 404
`unknown-device`. A revoke of an entitlement that does not exist, or has
ended, is 404 `unknown-entitlement`. The audit actions are
`entitlement.grant` and `entitlement.revoke` on
`devices/<did>/entitlements/<feature>`.

`GET /api/v1/entitlements` lists the entitlements in force, without those
that have ended, in the order of DID and feature, with `did`, `limit` and
`cursor` as the other [lists](#lists) take them and `next_cursor` beside
`entitlements` when there is a further page.

An entitlement ends at its `until`: from then on it is off the list and
cannot be revoked. Its feature leaves the desired state at the fleet
service's first look for ended entitlements after that, which it takes when
it starts and then once a minute: it deletes them and works the desired
state of their devices out again, with a nudge.

Every add, remove, grant, revoke and end works out the desired state of the
devices it concerns before it is answered; a device whose desired state
differs gets a new change number and is nudged
([desired-state.md](desired-state.md#when-it-is-worked-out)). A deleted
fleet's adds go with it, and a deleted device's adds and entitlements with
the device.

## Metrics

A metrics setting says whether resource metrics are recorded in QM on a
device, and at which sampling interval: `{"enabled": <true or false>,
"interval_seconds": <1 to 10>}`. A fleet shows its setting as `metrics`,
`{"enabled": false, "interval_seconds": 10}` for a new fleet and for one
created before there were metrics settings; a device shows its own as
`metrics_override`, null for none. The setting a device is given, in its
desired state as `metrics`, is its own when it has one, else its fleet's,
else off at 10 s ([desired-state.md](desired-state.md#metrics)). The fleet
service keeps only the setting; it never receives a metric value.

| Request | Permission | Answer |
|---|---|---|
| `PUT /api/v1/fleets/<name>/metrics` | `fleets:write` | 200 with the fleet, its `metrics` the new setting |
| `PUT /api/v1/devices/<did>/metrics` | `devices:write` | 200 with the device, its `metrics_override` the new setting |
| `DELETE /api/v1/devices/<did>/metrics` | `devices:write` | 200 with the device, `metrics_override` null, also when it had none |

The body of a `PUT` is `{"enabled": <true or false>}` with, optionally,
`"interval_seconds"`, a whole number from 1 to 10 written as a JSON integer;
it replaces the whole setting, so one that names no interval is at 10 s,
also when the setting before named another. A body with no `enabled`
(`missing enabled: a metrics setting needs enabled, true or false`), an
`enabled` that is not `true` or `false` (`invalid enabled: "yes", want true
or false`), an `interval_seconds` that is not such a number (`invalid
interval_seconds: 2.5, want a whole number of seconds from 1 to 10`; `0`,
`11`, `5.0`, `"5"` and `null` alike), another key, or a body that is not a
JSON object is 400 `invalid-request`, and nothing changes. The device's
`override` of release and update mode and its metrics setting are apart:
`DELETE /api/v1/devices/<did>/override` leaves `metrics_override` as it is,
and the metrics routes leave `override`.

A fleet or a DID that does not exist, or a path segment that is not a DID,
is 404 `not-found` (`unknown fleet "<name>"`, `unknown device "<did>"`):
unlike the other fleet and device routes, which answer `unknown-fleet` and
`unknown-device`. The permission is checked first, then whether the path
segment is a DID, then the body, and last whether the fleet or the device
exists.

Every accepted request takes a new change number, also one that changes
nothing, and works out the desired state of every device it concerns under
it: for a fleet, the devices a change of the fleet works out (its members,
and the devices of another type its selector matches, which it shows with
`type-mismatch`); for a device, the device. The answer's
`change` is that number; each device concerned shows it, or a later one, as
`desired.change` and is nudged ([desired-state.md](desired-state.md#when-it-is-worked-out)).
A wait for the devices to report where their collection stands is
`fleetctl`'s `--wait` ([cli.md](cli.md#fleets-and-devices)) and the MCP
tools' `wait_seconds` ([mcp.md](mcp.md#waiting-for-metrics)).

## Enrollment

How a device enrolls, its two endpoints outside `/api/v1`, the signing rule
of a request for the outcome and the signer are described in
[enrollment.md](enrollment.md). The operator's endpoints below need
`enrollments:read` for a list and `enrollments:write` for everything else; a
PAT without it is refused with 403 `forbidden` before anything else is
looked at, and nothing changes. A body is one JSON object and a field the
endpoint does not know is refused with 400 `invalid-request`; reopen reads no
body. Both lists
answer newest first, paged as every list is (see [Lists](#lists)). A change
the database does not take is 503 `unavailable`.

An approval and the deletion of a device change whom the MQTT broker admits:
with `FLEETD_BROKER_URL` set, the fleet service publishes the DIDs of all its
devices to the broker within 5 s of either
([broker.md](broker.md#the-fleet-services-side)).

Every change is in the audit log with its own action and resource; the
device's requests are never recorded, whatever their answer:

| Request | `action` | `resource` |
|---|---|---|
| `POST /api/v1/enrollment-tokens` | `enrollment-token.create` | `enrollment-tokens/<id>` for one token, `enrollment-tokens` for several (one entry) |
| `DELETE /api/v1/enrollment-tokens/<id>` | `enrollment-token.revoke` | `enrollment-tokens/<id>` |
| `POST /api/v1/enrollments/<did>/approve` | `enrollment.approve` | `enrollments/<did>` |
| `POST /api/v1/enrollments/<did>/deny` | `enrollment.deny` | `enrollments/<did>` |
| `POST /api/v1/enrollments/<did>/reopen` | `enrollment.reopen` | `enrollments/<did>` |

No answer but the creation's, no audit entry and no log line holds a token's
plaintext; the fleet service keeps only its SHA-256.

### Enrollment tokens

| Request | Answer |
|---|---|
| `POST /api/v1/enrollment-tokens` with optionally `count` and `ttl` (`{}` for the defaults) | 201 `{"items": [{"id", "token", "expires_at", "created_at"}]}`: `count` tokens (1 to 100, 1 when left out), each valid for `ttl` (a Go duration such as `90m` or `48h`, or whole days such as `7d`; 1 minute to 7 days, `24h` when left out). `token` is the plaintext, answered here only |
| `GET /api/v1/enrollment-tokens` | 200, a page of `{"id", "state", "expires_at", "created_at", "used_by"}`, newest first; `state` is `unused`, `used`, `revoked` or `expired`, `used_by` the DID that used the token or null |
| `DELETE /api/v1/enrollment-tokens/<id>` | 204 with no body; the token admits no request any more |

A `count` that is not an integer from 1 to 100 is 400 (`invalid count: 0 is
not an integer from 1 to 100`, or `invalid count: …` for a value that is not
a number); a `ttl` outside its range or not a duration is 400 (`invalid ttl:
"8d" is not a duration from 1m to 7d, such as 24h or 7d`); no token is made.
Revoking an id no token has is 404 `unknown-enrollment-token` (`unknown
enrollment token "<id>"`); revoking a token that is not unused is 409
`wrong-state` (`enrollment token "<id>" is used; only an unused token can be
revoked`).

### Enrollment requests

```json
{
  "did": "0123456789abcdef0123456789abcdef",
  "state": "rejected",
  "device_type": "demo-a",
  "architecture": "aarch64",
  "reason": "not one of ours",
  "requested_at": "2026-12-11T09:30:00Z",
  "decided_at": "2026-12-11T09:31:00Z"
}
```

`reason` is set only while the request is `rejected`, `decided_at` while it
is `approved` or `rejected`; each is null otherwise.

| Request | Answer |
|---|---|
| `GET /api/v1/enrollments[?state=pending\|approved\|rejected]` | 200, a page of requests, newest first, only those in `state` when it is given; any other `state` is 400 (`invalid state: "Maybe" is not pending, approved or rejected`) |
| `POST /api/v1/enrollments/<did>/approve` with optionally `{"labels": {"k": "v"}}` | 200 `{"did", "state": "approved"}`: the device certificate is issued and the device added with the request's device type and the labels, in state `enrolled` with its desired state worked out |
| `POST /api/v1/enrollments/<did>/deny` with `{"reason": "…"}` | 200 `{"did", "state": "rejected", "reason"}`; no device is added and the token stays used |
| `POST /api/v1/enrollments/<did>/reopen` | 200 `{"did", "state": "pending"}`; no new token is needed |

A DID with no enrollment request, or a path segment that is not a DID, is
404 `unknown-enrollment` (`unknown enrollment request "<did>": no enrollment
request has this did`). Approve and deny need a `pending` request, reopen a
`rejected` one; otherwise 409 `wrong-state` (`the enrollment request of <did>
is approved; only a pending request can be approved`). A label key or value
that is empty or longer than 63 characters is 400 (`invalid labels: key ""
is empty`); a reason that is missing, empty or longer than 500 characters is
400 (`invalid reason: give a reason of 1 to 500 characters`). A body that is
not one JSON object, has an unknown field or a field of the wrong JSON type
is refused first, with 400; then the request's state is checked, and then
the labels' and the reason's values.

Approving a request whose device type does not exist is 404
`unknown-device-type` (`unknown device type "ghost": create it, then approve
the enrollment request of <did> again`); a signer that is not configured,
cannot read the CA, refuses (the cert-manager signer's message then carries
cert-manager's reason, [enrollment.md](enrollment.md#the-cert-manager-signer))
or does not answer within 30 s is 503 `unavailable`; a
DID that has a device by then is 409 `did-in-use`. Each leaves the request
`pending`, with no device and no certificate.
