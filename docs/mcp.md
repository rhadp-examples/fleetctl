# The fleet service's MCP server

`fleetd serve` serves the Model Context Protocol at `/mcp`, on the port of
the REST API, so that an AI agent can do everything `fleetctl` does with one
typed tool per action. The server offers tools only: no resources, prompts,
sampling or notifications. How it is built, and why, is
[ADR 06](adr/06-serve-mcp-tools-through-the-rest-handlers.md).

## Connecting

- **Transport:** streamable HTTP, stateless, with JSON responses: every
  request is a `POST /mcp` with one JSON-RPC message and is answered on its
  own. There is no session, and nothing to lose when the fleet service
  restarts. A request with a valid credential and a method other than POST
  is answered 405.
- **Credential:** `Authorization: Bearer <credential>` on every request, the
  same credentials as the REST API (the admin token, an API key from
  `fleetctl login`, or a personal access token). An agent normally holds a PAT
  that an admin made for a local user, with the permissions it needs
  ([api.md](api.md#credentials)).
- **TLS:** as for `fleetctl`, TLS ends in front of `fleetd`. Locally the
  endpoint is `https://localhost:8443/mcp` and the client has to trust
  `.fleetd/ca.crt` (`fleetctl ca show` prints the CA certificates). For
  example, with the MCP Go SDK:

```go
pool := x509.NewCertPool()
pool.AppendCertsFromPEM(caPEM) // .fleetd/ca.crt
transport := &mcp.StreamableClientTransport{
	Endpoint: "https://localhost:8443/mcp",
	HTTPClient: &http.Client{Transport: bearer{
		token: pat,
		next:  &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
	}}, // bearer sets "Authorization: Bearer <pat>" on every request
}
session, err := mcp.NewClient(&mcp.Implementation{Name: "agent"}, nil).Connect(ctx, transport, nil)
```

`initialize` answers the server name `fleetd`, the fleet service's version and
the tools capability.

### Refusals before any tool runs

The credential is checked before the request is read as MCP, and a refusal is
an HTTP answer with the error envelope, not a JSON-RPC error:

| Request | Answer |
|---|---|
| no `Authorization` header | 401 `unauthenticated`, `missing authorization header` |
| a header that is not `Bearer <token>` | 401 `unauthenticated` |
| an unknown, revoked or expired credential | 401 `unauthenticated` (apikit's message, such as `invalid credentials`) |
| the credential of a blocked user | 403 `forbidden`, `user is blocked` |

## Tools

`tools/list` returns every tool, whatever the caller's permissions; a tool the
caller may not use is refused when it is called. Each tool is named as the
`fleetctl` command is, its words joined with `_` (`device-type set` is
`device_type_set`), unless the command names the tool it is offered as:
`fleet metrics enable|disable` and `device metrics enable|disable` are the
one tool `metrics_set`, and `device metrics clear` is `metrics_clear`
([ADR 26](adr/26-offer-several-fleetctl-commands-as-one-mcp-tool.md)). Its input schema is an object that names each argument
with its type and description, lists the required ones, and allows no other
argument. Each description ends by saying what the tool does: `It only
reads.`, `It changes the fleet service's state.` or `It deletes what it
names.`

| Annotations | Tools |
|---|---|
| `readOnlyHint: true` | every tool whose action is a GET |
| `readOnlyHint: false`, `destructiveHint: true` | every tool whose action is a DELETE: the four `*_delete` tools, `device_override_clear`, `metrics_clear` and `enrollment_token_revoke` |
| `readOnlyHint: false`, `destructiveHint: false` | every other tool |

Every tool has `openWorldHint: false`: it acts on the fleet service alone.

| Tool | REST request | Arguments (required in **bold**) | Permission |
|---|---|---|---|
| `ca_show` | `GET /api/v1/ca` | none | any credential |
| `status` | `GET /api/v1/status` | none | `devices:read` |
| `audit_list` | `GET /api/v1/audit` | `since`, `user`, `resource`, `limit`, `cursor` | `audit:read` |
| `device_type_create` | `POST /api/v1/device-types` | **`name`**, **`os_image_repository`**, **`architecture`** | `device_types:write` |
| `device_type_list` | `GET /api/v1/device-types` | `limit`, `cursor` | `device_types:read` |
| `device_type_show` | `GET /api/v1/device-types/<name>` | **`name`** | `device_types:read` |
| `device_type_set` | `PATCH /api/v1/device-types/<name>` | **`name`**, **`default_release`** (string or null) | `device_types:write` |
| `device_type_delete` | `DELETE /api/v1/device-types/<name>` | **`name`**, **`confirm`** | `device_types:write` |
| `release_create` | `POST /api/v1/releases` | **`name`**, **`device_type`**, **`os_image_digest`**, **`apps`** (array of apps, `[]` for none) | `releases:write` |
| `release_list` | `GET /api/v1/releases` | `type`, `limit`, `cursor` | `releases:read` |
| `release_show` | `GET /api/v1/releases/<name>` | **`name`** | `releases:read` |
| `release_delete` | `DELETE /api/v1/releases/<name>` | **`name`**, **`confirm`** | `releases:write` |
| `fleet_create` | `POST /api/v1/fleets` | **`name`**, **`device_type`**, `selector`, `release` (string or null), `update_mode`, `config_values` | `fleets:write` |
| `fleet_list` | `GET /api/v1/fleets` | `limit`, `cursor` | `fleets:read` |
| `fleet_show` | `GET /api/v1/fleets/<name>` | **`name`** | `fleets:read` |
| `fleet_set` | `PATCH /api/v1/fleets/<name>` | **`name`**, `release` (string or null), `selector`, `update_mode`, `config_values`, at least one of them; `wait_seconds` | `fleets:write` (and `fleets:read` and `devices:read` to wait) |
| `fleet_update` | `POST /api/v1/fleets/<name>/update` | **`name`**, **`now`**, `force`, `ttl_seconds`, `wait_seconds` | `fleets:write` (and `approvals:force` with `force` true) |
| `fleet_delete` | `DELETE /api/v1/fleets/<name>` | **`name`**, **`confirm`** | `fleets:write` |
| `device_list` | `GET /api/v1/devices` | `fleet`, `type`, `label` (array of `k=v`), `state`, `limit`, `cursor` | `devices:read` |
| `device_show` | `GET /api/v1/devices/<did>` | **`did`** | `devices:read` |
| `device_label` | `PATCH /api/v1/devices/<did>/labels` | **`did`**, **`labels`** (key to a value, or null to remove) | `devices:write` |
| `device_override_set` | `PUT /api/v1/devices/<did>/override` | **`did`**, `release`, `update_mode` (each string or null) | `devices:write` |
| `device_override_clear` | `DELETE /api/v1/devices/<did>/override` | **`did`** | `devices:write` |
| `device_update` | `POST /api/v1/devices/<did>/update` | **`did`**, **`now`**, `force`, `ttl_seconds`, `wait_seconds` | `devices:write` (and `approvals:force` with `force` true) |
| `device_delete` | `DELETE /api/v1/devices/<did>` | **`did`**, **`confirm`** | `devices:write` |
| `enrollment_token_create` | `POST /api/v1/enrollment-tokens` | `count`, `ttl` | `enrollments:write` |
| `enrollment_token_list` | `GET /api/v1/enrollment-tokens` | `limit`, `cursor` | `enrollments:read` |
| `enrollment_token_revoke` | `DELETE /api/v1/enrollment-tokens/<id>` | **`id`** | `enrollments:write` |
| `enrollment_list` | `GET /api/v1/enrollments` | `state`, `limit`, `cursor` | `enrollments:read` |
| `enrollment_approve` | `POST /api/v1/enrollments/<did>/approve` | **`did`**, `labels` | `enrollments:write` |
| `enrollment_deny` | `POST /api/v1/enrollments/<did>/deny` | **`did`**, **`reason`** | `enrollments:write` |
| `enrollment_reopen` | `POST /api/v1/enrollments/<did>/reopen` | **`did`** | `enrollments:write` |
| `approval_list` | `GET /api/v1/approvals` | `did`, `limit`, `cursor` | `approvals:read` |
| `approval_approve` | `POST /api/v1/approvals/<did>/<change>/approve` | **`did`**, **`change`** | `approvals:write` |
| `approval_deny` | `POST /api/v1/approvals/<did>/<change>/deny` | **`did`**, **`change`** | `approvals:write` |
| `feature_add` | `PUT /api/v1/fleets/<fleet>/features/<feature>` or `PUT /api/v1/devices/<device>/features/<feature>` | **`feature`**, exactly one of `fleet` and `device`, `prestage` | `fleets:write` or `devices:write` |
| `feature_remove` | `DELETE /api/v1/fleets/<fleet>/features/<feature>` or `DELETE /api/v1/devices/<device>/features/<feature>` | **`feature`**, exactly one of `fleet` and `device` | `fleets:write` or `devices:write` |
| `entitlement_grant` | `PUT /api/v1/devices/<did>/entitlements/<feature>` | **`did`**, **`feature`**, `until` (string or null) | `entitlements:write` |
| `entitlement_revoke` | `DELETE /api/v1/devices/<did>/entitlements/<feature>` | **`did`**, **`feature`** | `entitlements:write` |
| `entitlement_list` | `GET /api/v1/entitlements` | `did`, `limit`, `cursor` | `entitlements:read` |
| `metrics_set` | `PUT /api/v1/fleets/<fleet>/metrics` or `PUT /api/v1/devices/<device>/metrics` | exactly one of `fleet` and `device`, **`enabled`** (boolean), `interval_seconds` (integer, 1 to 10); `wait_seconds` | `fleets:write` or `devices:write` (and `devices:read`, and `fleets:read` for a fleet, to wait) |
| `metrics_clear` | `DELETE /api/v1/devices/<did>/metrics` | **`did`**; `wait_seconds` | `devices:write` (and `devices:read` to wait) |

`feature_add` and `feature_remove` are one tool each over two endpoints:
`fleet` sends the call to the fleet's endpoint and `device` to the device's.
A call with neither, or with both, is refused with 400 `invalid-request`
naming the two arguments, and nothing is sent. `metrics_set` is one tool over
two endpoints the same way. Neither they nor `entitlement_revoke` nor
`metrics_clear` take `confirm`: they take back a setting, as
`device_override_clear` does.

A path argument goes into the path, the others into the query of a GET and
into the JSON body of any other method (`device_label`'s `labels` is the whole
body), as [api.md](api.md) describes each endpoint. The create tools take the
object itself as arguments, the JSON a `create <file>` command reads. The
argument types:

| Type | Arguments |
|---|---|
| integer | `limit`, `count`, `wait_seconds`, `ttl_seconds`, `interval_seconds`: a JSON number without a fraction; `1e2` and `5.0` are taken as `100` and `5`, and a string such as `"5"` is refused. The tool sends the whole number, so `metrics_set` takes `interval_seconds` `5.0` as `5`, which the REST API itself, given `5.0`, refuses |
| boolean | `confirm`, `now`, `force`, `metrics_set`'s `enabled` |
| string or null | `release` (of `fleet_create`, `fleet_set` and `device_override_set`), `default_release`, `device_override_set`'s `update_mode` |
| array of strings | `device_list`'s `label`, each `k=v` |
| array of objects | `release_create`'s `apps`, each an app as the REST API takes it |
| object of strings | `selector`, `config_values`, `enrollment_approve`'s `labels` |
| object of strings or null | `device_label`'s `labels` (null removes the label) |
| string | every other argument |

A null inside an object of strings or an array of strings is refused.

`device_show` returns the device with `actual`, its last inventory, and
`last_seen` beside `desired`; `device_list`'s `state` is `Enrolled`, `Online`
or `Offline` ([api.md](api.md#devices)).

`device_update` and `fleet_update` are the commands `device update --now` and
`fleet update --now`: `now` must be true, as the flag must be given, and is
not sent to the endpoint. A call without it, or with `now` false, is refused
with 400 `invalid-request` and nothing is sent. `ttl_seconds` (1 to 86400)
and `wait_seconds` (1 to 300) are checked before any request. The result is
the endpoint's `{"nudges": [...]}` ([api.md](api.md#updating-on-demand)), and
the tool call returns when the endpoint answers, after `wait_seconds` at the
latest. `force` is the flag `--force`: it is sent in the body as given, and
with `true` each device activates the changes it holds back in safe mode
without either approval ([api.md](api.md#forcing)). A `force` that is no
boolean is refused with 400 `invalid-request` naming it before any request,
and `force` true from a credential without `approvals:force` is the
endpoint's 403 `forbidden`: nothing is sent to a device.

`approval_list`, `approval_approve` and `approval_deny` are the commands of
`fleetctl approval` ([api.md](api.md#approvals)): the list returns the
changes devices in safe mode hold back, and a decision is stored and
recorded with the caller's credential, as the REST request's is. `change`
is the `id` `approval_list` gives.

## Results

A tool does its action by sending the REST request to the fleet service's own
handlers, in process, with the caller's credential. So it gets the data, the
permission checks and the refusals of the REST API, and a changing tool leaves
the same audit entry, with its own request id.

- **Success:** `isError` false; the endpoint's JSON as `structuredContent` and
  as the one text content. An answer without a body, a delete's, is `{}`.
- **Refusal by the REST API:** `isError` true; the text content and
  `structuredContent` are the REST API's error envelope with its `code`,
  `message` and `error_type`, for example a token without the permission:

  ```json
  {"error": {"code": 403, "message": "insufficient permissions", "error_type": "forbidden"}}
  ```

- **Arguments that do not match the schema** (a required one missing, one of
  the wrong type, or one the schema does not name): a tool error with code 400,
  `error_type` `invalid-request` and a message that names the argument. No REST
  request is sent.
- **A delete without `confirm: true`:** the four `*_delete` tools refuse a call
  whose `confirm` is missing or false with a tool error, code 400, `error_type`
  `confirm-required` (`deleting fleet "prod" needs the argument confirm set to
  true; nothing was deleted`). Nothing is deleted. `device_override_clear` and
  `enrollment_token_revoke` take no `confirm`.

Reads, refused calls, `tools/list` and `initialize` are not in the audit log
([api.md](api.md#the-audit-log)).

## Waiting in `fleet_set`

`fleet_set` takes an optional integer `wait_seconds`, 1 to 300 (another value
is a tool error `invalid-request` naming `wait_seconds`, and nothing changes).
It is never sent to the REST API. When the call carries `wait_seconds` and a
`release` other than the fleet's current one, the tool first reads the fleet
(`GET /api/v1/fleets/<name>`) and its members (`GET /api/v1/devices?fleet=<name>`)
with the caller's credential, so waiting needs `fleets:read` and
`devices:read` besides `fleets:write`. A refusal of either is the tool's
result, as the REST API gives it, and nothing changes. Then it sends the
change, and waits once it is accepted. It lists the
fleet's members (`GET /api/v1/devices?fleet=<name>`, every page) at most once a
second, until each one's desired state shows the change's number or a later
one and the member rests, by the rule of `fleetctl fleet set --wait`
([cli.md](cli.md#fleets-and-devices)): it is `Enrolled`, or `Offline` with a
last report whose `os_update` is not `Activating`, or its
last report names the change of its desired state, every app's `update`
in it is null, `Updated`, `RolledBack`, `Failed`, `Blocked`,
`AwaitingApproval` or `Denied`, and its `os_update` is null, `Updated`,
`RolledBack`, `Failed`, `AwaitingApproval` or `Denied`. The OS update is the first of a member's
`updates`, with the `target` `os`. It then returns:

```json
{"fleet": {…the fleet, as PATCH answers it…},
 "devices": [{"did": "…", "state": "Online", "desired_release": "r2", "done": true,
   "updates": [{"target": "ticker-extra", "state": "Updated", "reason": null}]}]}
```

When the seconds run out first, or the caller goes away, the tool returns a
tool error with the members as last listed beside the error. The change stays
accepted:

```json
{"error": {"code": 504, "message": "1 of 2 members of fleet \"prod\", as last listed, had taken change 7 in and come to rest when 30 s ran out; the change stays accepted", "error_type": "timeout"},
 "devices": [{"did": "…", "state": "Online", "desired_release": "r2", "done": false,
   "updates": [{"target": "ticker-extra", "state": "Activating", "reason": null}]}]}
```

When the listing is refused during the wait (the token was revoked, say), the
tool error is the REST API's refusal with `"fleet"` beside it, and its message
says that the change was accepted and stays.

Without `wait_seconds`, without `release`, or with the release the fleet has
already, the result is the fleet and the call does not wait. `fleetctl fleet set --wait` does the same, for up to 3600
seconds ([cli.md](cli.md#fleets-and-devices)).

## Waiting for metrics

`metrics_set` and `metrics_clear` take an optional integer `wait_seconds`, 1
to 300 (another value, `0`, `301` or `1.5`, is a tool error `invalid-request`
naming `wait_seconds`, and nothing changes). It is never sent to the REST
API. With it, the tool first checks with the caller's credential that it may
read what it would wait for: the devices (`devices:read`), and for a fleet
the fleets (`fleets:read`). A refusal is the tool's result, as the REST API
gives it, and nothing changes. Then it sends the change and, once it is
accepted, reads the devices it concerns at most once a second: the fleet's
members (`GET /api/v1/devices?fleet=<fleet>`, every page) or the one device
(`GET /api/v1/devices/<did>`). It waits until each is done by the rule of
`fleetctl`'s metrics commands ([cli.md](cli.md#fleets-and-devices)): its
desired state shows the change's number or a later one, and it is
`Enrolled` or `Offline`, or its last report names the change of its desired
state and carries `metrics.qm` with the `state` `Active`, `Inactive` or
`Failed`. It then returns:

```json
{"fleet": {…the fleet, as PUT answers it…},
 "devices": [{"did": "…", "state": "Online", "done": true,
   "metrics": {"state": "Active", "interval_seconds": 5, "reason": null}}]}
```

with `"device"` in place of `"fleet"` for a device. When the seconds run out
first, the result is a tool error with the error type `timeout` and the code
504, with the devices as last read beside it; the change stays accepted. The
QM agent of this version does not report `metrics.qm`, so a wait for an
`Online` device runs out until the package `qm_metrics_collection` lands.

## Tools of other parts of the fleet service

Another part of the fleet service adds its tools by describing each action
once, as an `mcpserver.Action` (`internal/mcpserver/registry.go`). The action
gives its tool's name and description, the REST method and the path below
`/api/v1` with `:name` segments for path arguments, and its arguments as
`mcpserver.Arg`s with a `Kind` (`KindString`, `KindInteger`, `KindBoolean`,
`KindNullableString`, `KindStringList`, `KindStringMap`,
`KindNullableStringMap`, `KindObjectList`), whether each is required, and
`Body` for an argument that is the whole body. It sets `Confirms` to the noun
of the object an action deletes, which gives the tool a required `confirm`.

The actions go to the fleet service in `fleetd.Options.Extensions`, each
`fleetd.Extension` with its permissions, its routes under `/api/v1` and its
actions. Their tools get the credential check, the argument check, the
`confirm` rule, the refusals and the audit entries of the tools above. The
fleet service does not start, and `fleetd serve` exits 1 with an error naming
the tool, when a name is registered twice, when no `fleetctl` command has it,
or when the action cannot be sent as described: a method other than GET,
POST, PUT, PATCH or DELETE, a `:name` path segment that no argument names, a
path argument that is not a required string, a GET argument that is not a
string, an integer or an array of strings, a DELETE argument outside the
path, or a whole-body argument beside other body arguments.
