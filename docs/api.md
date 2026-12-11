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
TLS proxy answers 502 with the envelope and `error_type` `unavailable`. apikit's own handlers answer without an
`error_type`; the fleet service adds one from the status, keeping `code` and
`message`, and keeps an `error_type` a handler set:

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
  action, resource)` (package `internal/audit`), otherwise the method and the
  route, and the request's path below `/api/v1`.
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
