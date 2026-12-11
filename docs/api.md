# The fleet service's REST API

`fleetd serve` serves apikit's REST API (users, keys, personal access
tokens, organizations, OAuth login) under `/api/v1`, apikit's probes at the
root, and the fleet service's own endpoints below. It speaks plain HTTP on a
loopback address unless told otherwise; TLS ends in front of it (locally at
`fleetd proxy`). [api/openapi.yaml](../api/openapi.yaml) describes the fleet
service's own endpoints and the probes in OpenAPI 3.1.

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
`enrollments:read`, `enrollments:write`, `audit:read`. A PAT requested with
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
`already-exists`, `not-pinned`, `type-mismatch`, `in-use`; see [Device types
and releases](#device-types-and-releases)). apikit's own handlers answer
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

Any valid credential. Answers the CA certificates the fleet service trusts,
read on each request from the file `FLEETD_CA_CERT_FILE` names:

```json
{"certificates": [{"pem": "-----BEGIN CERTIFICATE-----\n…", "not_after": "2036-12-11T09:00:00Z"}], "replacing": false}
```

When `FLEETD_CA_CERT_FILE` is unset, the file does not exist or cannot be
read, or it holds no PEM certificate, the answer is 503 `unavailable` with a
message naming `FLEETD_CA_CERT_FILE` (for example `no CA certificate is
configured: FLEETD_CA_CERT_FILE is not set`).

## The audit log

The fleet service records one entry for every request under `/api/v1` whose
method is not GET, HEAD or OPTIONS, that carries an operator credential, and
that is answered with a 2xx status: the changes apikit's own handlers make
(users, keys, tokens) included. Reads, refusals and requests without a
credential are not recorded. An entry:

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

Every list of the fleet service's own resources (device types and releases;
the audit log pages newest first, as above) answers one page in the order of
the items' names:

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
  "os_image_repository": "quay.io/example/demo-os",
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
| `PATCH /api/v1/device-types/<name>` with exactly `{"default_release": "<release>"}` or `{"default_release": null}` | 200 with the device type, its default release set, or cleared by null; 404 `unknown-release` for a name no release has; 409 `type-mismatch` for a release of another device type; 400 `invalid-request` for any other field |
| `DELETE /api/v1/device-types/<name>` | 204 with no body; 409 `in-use` while a release is of it |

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
      "image": "quay.io/example/ticker@sha256:<64 hexadecimal characters>",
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
| `DELETE /api/v1/releases/<name>` | 204 with no body; 409 `in-use` while a device type names it as its default |

There is no request that changes a release: `PUT` and `PATCH` are not
served. A name no release has is 404 `unknown-release` (`unknown release
"<name>"`), for a show, a delete, and a default release that names it.

The body of `POST /api/v1/releases` holds `name`, `device_type`,
`os_image_digest` and `apps` (`[]` for none). Each app has:

- `name`, unique in the release;
- `class`: `platform-bound` (comes with the OS image, and has no `image`),
  `independent` or `feature-on-demand` (both need an `image`);
- `image`: a full image reference ending in `@sha256:` and 64 hexadecimal
  characters;
- `config_files` (optional): a list of `{"path", "content"}`, `path` not
  empty, `content` `""` when left out;
- `activation`: `restart`, `reload` or `none`;
- `min_os_version` (optional): not empty when given.

In the answer, `config_files` is always a list and `image` and
`min_os_version` are null when not given.

An image named by a tag instead of a digest is refused with 409 `not-pinned`
naming it, once the rest of the body is valid: an `os_image_digest` that is a
tag (`latest`, `9.0`), or an app `image` that is a reference without a digest
(`quay.io/ns/ticker:1.0`, `quay.io/ns/ticker`). A value that is neither a
digest nor a tag, or an `image` that is not an image reference, is 400
`invalid-request`.

### Deleting what is referred to

A delete is refused with 409 `in-use` while anything refers to the object,
and nothing is deleted. The message names up to 10 of the references, as
resources, and their number: `device type "demo-a" is in use by 12
references: releases/r01, …, releases/r10 and 2 more`. A device type is
referred to by its releases; a release by the device types whose default it
is. Other resources register their references with the catalog
(`catalog.Store.RegisterReferences`), and every delete asks all of them.
