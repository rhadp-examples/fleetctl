# The MCP server: driving the fleet from an AI agent

`fleetd serve` speaks the Model Context Protocol (MCP) at `/mcp`, on the
same port as the REST API. Through it, an AI agent can do everything
`fleetctl` does, one typed tool per command: create releases, approve
enrollments, roll a release out to a fleet and wait for it to land. This
document is for whoever connects an agent to a fleet service: how to give it
a credential, which tools it gets, what their results look like and how the
long-running tools wait. For the overall picture, see
[architecture.md](architecture.md).

## Contents

- [Why an MCP server](#why-an-mcp-server): what it gives an agent that the CLI does not.
- [Connecting](#connecting): URL, credential, TLS, and the refusals before any tool runs.
- [Tools](#tools): how tools map to `fleetctl` commands, and the full list.
- [Results](#results): what success and failure look like.
- [Waiting in `fleet_set`](#waiting-in-fleet_set): following a rollout from one tool call.
- [Waiting for metrics](#waiting-for-metrics): the same for metrics settings.
- [Adding tools](#adding-tools): a note for developers.

## Why an MCP server

An agent could run `fleetctl` in a shell, and `fleetctl` is built for that
(JSON on stdout, no prompts, see [cli.md](cli.md#output-and-exit-codes)).
The MCP server removes the shell: the agent sees typed tools with a JSON
schema for each, and calls them over HTTP.

What does **not** change is the trust model. Each tool sends the same REST
request the matching `fleetctl` command sends, to the fleet service's own
handlers, in process, with the caller's credential. So an agent:

- holds an ordinary credential, usually a personal access token with only
  the permissions it needs;
- gets exactly the REST API's permission checks, validation and refusals;
- leaves the same audit entries as a person using the CLI.

There is no separate MCP authorization layer to configure or to get wrong
([ADR 06](adr/06-serve-mcp-tools-through-the-rest-handlers.md)).

```mermaid
sequenceDiagram
    participant A as AI agent
    participant M as fleetd /mcp
    participant R as REST handlers (in process)
    participant L as audit log
    A->>M: POST /mcp, tools/call fleet_set (prod, r2), Bearer PAT
    M->>M: check credential, check arguments
    M->>R: PATCH /api/v1/fleets/prod with the caller's credential
    R->>R: permission check (fleets:write), validation
    R->>L: audit entry (a change)
    R-->>M: 200 fleet
    M-->>A: result: structuredContent = fleet
```

The server offers tools only: no resources, prompts, sampling or
notifications.

## Connecting

| | |
|---|---|
| URL | `https://<fleet service>/mcp`; locally `https://localhost:8443/mcp` |
| Transport | streamable HTTP, stateless, JSON responses: every request is one `POST /mcp` with one JSON-RPC message. There is no session, so a restart of the fleet service loses nothing. Another method is answered 405. |
| Credential | `Authorization: Bearer <credential>` on every request: the admin token, an API key from `fleetctl login`, or a PAT |
| TLS | ends in front of `fleetd`, as for `fleetctl`. Locally, trust `.fleetd/ca.crt` (`fleetctl ca show` prints the CAs) |

`initialize` answers the server name `fleetd`, the fleet service's version
and the tools capability.

**Give the agent its own PAT.** An admin creates a local user for the agent
and a token with the permissions it needs; the [Tools](#tools) table lists
the permission of each tool, and [api.md](api.md#credentials) lists them
all:

```sh
fleetctl admin users create --username fleet-agent --email agent@example.com
fleetctl admin tokens create fleet-agent --name mcp \
  --permissions fleets:read,fleets:write,devices:read,releases:read --expires 30
```

**Configure the client.** Any MCP client that speaks streamable HTTP and can
send a header works. For example, a project `.mcp.json` for Claude Code:

```json
{
  "mcpServers": {
    "fleetd": {
      "type": "http",
      "url": "https://localhost:8443/mcp",
      "headers": {"Authorization": "Bearer ${FLEETD_PAT}"}
    }
  }
}
```

Against the local fleet service, the client must also trust `.fleetd/ca.crt`
(for Node.js-based clients, `NODE_EXTRA_CA_CERTS=.fleetd/ca.crt`). With the
MCP Go SDK:

```go
pool := x509.NewCertPool()
pool.AppendCertsFromPEM(caPEM) // .fleetd/ca.crt
transport := &mcp.StreamableClientTransport{
	Endpoint: "https://localhost:8443/mcp",
	HTTPClient: &http.Client{Transport: bearer{ // sets "Authorization: Bearer <pat>"
		token: pat,
		next:  &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
	}},
}
session, err := mcp.NewClient(&mcp.Implementation{Name: "agent"}, nil).Connect(ctx, transport, nil)
```

### Refusals before any tool runs

The credential is checked before the request is read as MCP. A refusal is
an HTTP answer with the REST API's error envelope, not a JSON-RPC error:

| Request | Answer |
|---|---|
| no `Authorization` header | 401 `unauthenticated`, `missing authorization header` |
| a header that is not `Bearer <token>` | 401 `unauthenticated` |
| an unknown, revoked or expired credential | 401 `unauthenticated` |
| the credential of a blocked user | 403 `forbidden`, `user is blocked` |

## Tools

Each tool is a `fleetctl` command, its words joined with `_`:
`device-type set` is `device_type_set`, `enrollment token create` is
`enrollment_token_create`. Two exceptions merge commands
([ADR 26](adr/26-offer-several-fleetctl-commands-as-one-mcp-tool.md)):
`fleet metrics enable|disable` and `device metrics enable|disable` are the
one tool `metrics_set`, and `device metrics clear` is `metrics_clear`.

What helps an agent choose:

- **Descriptions** say what the tool does, what it needs and what it
  returns, and end with `It only reads.`, `It changes the fleet service's
  state.` or `It deletes what it names.`
- **Annotations**: tools that send a GET have `readOnlyHint: true`; those
  that send a DELETE have `destructiveHint: true` (the `*_delete` tools,
  `device_override_clear`, `metrics_clear`, `enrollment_token_revoke` and
  the take-backs `feature_remove` and `entitlement_revoke`); every tool has
  `openWorldHint: false`, as it acts on the fleet service alone.
- **Input schemas** name every argument with its type and description, list
  the required ones, and allow no others.
- `tools/list` returns every tool whatever the caller's permissions; a tool
  the caller may not use is refused when called.

Arguments are the command's arguments and flags, in snake case. The
`create` tools take the fields of the JSON object that `fleetctl … create
<file>` reads. Everything the REST API does with them is in
[api.md](api.md).

| Tool | `fleetctl` command | Arguments (required in **bold**) | Permission |
|---|---|---|---|
| `ca_show` | `ca show` | none | any credential |
| `status` | `status` | none | `devices:read` |
| `audit_list` | `audit list` | `since`, `user`, `resource`, `limit`, `cursor` | `audit:read` |
| `device_type_create` | `device-type create` | **`name`**, **`os_image_repository`**, **`architecture`** | `device_types:write` |
| `device_type_list` | `device-type list` | `limit`, `cursor` | `device_types:read` |
| `device_type_show` | `device-type show` | **`name`** | `device_types:read` |
| `device_type_set` | `device-type set` | **`name`**, **`default_release`** (string or null) | `device_types:write` |
| `device_type_delete` | `device-type delete` | **`name`**, **`confirm`** | `device_types:write` |
| `release_create` | `release create` | **`name`**, **`device_type`**, **`os_image_digest`**, **`apps`** (array, `[]` for none) | `releases:write` |
| `release_list` | `release list` | `type`, `limit`, `cursor` | `releases:read` |
| `release_show` | `release show` | **`name`** | `releases:read` |
| `release_delete` | `release delete` | **`name`**, **`confirm`** | `releases:write` |
| `fleet_create` | `fleet create` | **`name`**, **`device_type`**, `selector`, `release` (string or null), `update_mode`, `config_values` | `fleets:write` |
| `fleet_list` | `fleet list` | `limit`, `cursor` | `fleets:read` |
| `fleet_show` | `fleet show` | **`name`** | `fleets:read` |
| `fleet_set` | `fleet set` | **`name`**; at least one of `release` (string or null), `selector`, `update_mode`, `config_values`; `wait_seconds` | `fleets:write` (and `fleets:read`, `devices:read` to wait) |
| `fleet_update` | `fleet update --now` | **`name`**, **`now`**, `force`, `ttl_seconds`, `wait_seconds` | `fleets:write` (and `approvals:force` with `force`) |
| `fleet_delete` | `fleet delete` | **`name`**, **`confirm`** | `fleets:write` |
| `device_list` | `device list` | `fleet`, `type`, `label` (array of `k=v`), `state`, `limit`, `cursor` | `devices:read` |
| `device_show` | `device show` | **`did`** | `devices:read` |
| `device_label` | `device label` | **`did`**, **`labels`** (key to value, or null to remove) | `devices:write` |
| `device_override_set` | `device override set` | **`did`**, `release`, `update_mode` (each string or null) | `devices:write` |
| `device_override_clear` | `device override clear` | **`did`** | `devices:write` |
| `device_update` | `device update --now` | **`did`**, **`now`**, `force`, `ttl_seconds`, `wait_seconds` | `devices:write` (and `approvals:force` with `force`) |
| `device_delete` | `device delete` | **`did`**, **`confirm`** | `devices:write` |
| `enrollment_token_create` | `enrollment token create` | `count`, `ttl` | `enrollments:write` |
| `enrollment_token_list` | `enrollment token list` | `limit`, `cursor` | `enrollments:read` |
| `enrollment_token_revoke` | `enrollment token revoke` | **`id`** | `enrollments:write` |
| `enrollment_list` | `enrollment list` | `state`, `limit`, `cursor` | `enrollments:read` |
| `enrollment_approve` | `enrollment approve` | **`did`**, `labels` | `enrollments:write` |
| `enrollment_deny` | `enrollment deny` | **`did`**, **`reason`** | `enrollments:write` |
| `enrollment_reopen` | `enrollment reopen` | **`did`** | `enrollments:write` |
| `approval_list` | `approval list` | `did`, `limit`, `cursor` | `approvals:read` |
| `approval_approve` | `approval approve` | **`did`**, **`change`** (an `id` from `approval_list`) | `approvals:write` |
| `approval_deny` | `approval deny` | **`did`**, **`change`** | `approvals:write` |
| `feature_add` | `feature add` | **`feature`**, exactly one of `fleet` and `device`, `prestage` | `fleets:write` or `devices:write` |
| `feature_remove` | `feature remove` | **`feature`**, exactly one of `fleet` and `device` | `fleets:write` or `devices:write` |
| `entitlement_grant` | `entitlement grant` | **`did`**, **`feature`**, `until` (string or null) | `entitlements:write` |
| `entitlement_revoke` | `entitlement revoke` | **`did`**, **`feature`** | `entitlements:write` |
| `entitlement_list` | `entitlement list` | `did`, `limit`, `cursor` | `entitlements:read` |
| `metrics_set` | `fleet\|device metrics enable\|disable` | exactly one of `fleet` and `device`, **`enabled`** (boolean), `interval_seconds` (1 to 10), `wait_seconds` | `fleets:write` or `devices:write` (and `devices:read`, plus `fleets:read` for a fleet, to wait) |
| `metrics_clear` | `device metrics clear` | **`did`**, `wait_seconds` | `devices:write` (and `devices:read` to wait) |

A few rules that differ from a plain mapping:

- **Deletes need `confirm: true`.** The four `*_delete` tools refuse a call
  whose `confirm` is missing or false, and nothing is deleted. Tools that
  take a setting back (`device_override_clear`, `enrollment_token_revoke`,
  `feature_remove`, `entitlement_revoke`, `metrics_clear`) take no
  `confirm`.
- **`now` must be true** in `device_update` and `fleet_update`, as
  `--now` must be given to the command. Their `ttl_seconds` is 1 to 86400
  and `wait_seconds` 1 to 300; they return `{"nudges": [...]}`
  ([api.md](api.md#updating-on-demand)). `force: true` also activates
  changes held back in safe mode without either approval, and needs
  `approvals:force` ([api.md](api.md#forcing)).
- **Exactly one of `fleet` and `device`** in `feature_add`,
  `feature_remove` and `metrics_set`: it chooses whether the fleet's or the
  device's endpoint is called.
- **Integers must be JSON numbers**: `"5"` is refused.

## Results

| Outcome | `isError` | Content |
|---|---|---|
| success | false | the endpoint's JSON, as `structuredContent` and as the one text content; `{}` for an answer without a body |
| refused by the REST API | true | the REST API's error envelope, with its `code`, `message` and `error_type` |
| arguments that do not match the schema | true | code 400, `invalid-request`, a message naming the argument; nothing is sent |
| a delete without `confirm: true` | true | code 400, `confirm-required` (`deleting fleet "prod" needs the argument confirm set to true; nothing was deleted`) |
| a wait that runs out | true | code 504, `timeout`, with the devices as last read ([below](#waiting-in-fleet_set)) |

For example, a token without the permission:

```json
{"error": {"code": 403, "message": "insufficient permissions", "error_type": "forbidden"}}
```

A tool that changes something leaves the same audit entry as its REST
request, with its own request id. Reads, refused calls, `tools/list` and
`initialize` are not audited ([api.md](api.md#the-audit-log)).

## Waiting in `fleet_set`

An agent that rolls out a release usually wants to know when the rollout has
landed. Pass `wait_seconds` (1 to 300) with a `release` other than the
fleet's current one, and `fleet_set` changes the fleet and then follows the
rollout in the same call, as `fleetctl fleet set --wait` does
([cli.md](cli.md#rolling-out-a-release-and-waiting)). `wait_seconds` is
never sent to the REST API.

1. Before changing anything, it reads the fleet and its members with the
   caller's credential, so waiting needs `fleets:read` and `devices:read`
   besides `fleets:write`. A refusal is the result, and nothing changes.
2. It sends the change and reads the change number from the answer.
3. At most once a second it lists the fleet's members, until each one has a
   desired state with that change number (or a later one) and **rests**: it
   never reported (`enrolled`); or it is `offline` and was not activating an
   OS update when it last reported; or its last report names that change,
   every app update is `updated`, `rolled-back`, `failed`, `blocked`,
   `awaiting-approval` or `denied`, and the OS update is `updated`,
   `rolled-back`, `failed`, `awaiting-approval` or `denied`.

It then returns the fleet and its members:

```json
{"fleet": {…the fleet, as PATCH answers it…},
 "devices": [{"did": "…", "state": "online", "desired_release": "r2", "done": true,
   "updates": [{"target": "os", "state": "updated", "reason": null},
               {"target": "ticker-extra", "state": "updated", "reason": null}]}]}
```

`updates` holds the OS update first (target `os`), then each app with an
update. A finished wait means nothing more will happen on its own, not that
every update succeeded: read the states.

When the seconds run out first, or the client goes away, the result is a
`timeout` tool error with the members as last listed. **The change stays
accepted**; the agent can follow up with `device_list` or `device_show`.

```json
{"error": {"code": 504, "message": "1 of 2 members of fleet \"prod\", as last listed, had taken change 7 in and come to rest when 30 s ran out; the change stays accepted", "error_type": "timeout"},
 "devices": [{"did": "…", "state": "online", "desired_release": "r2", "done": false,
   "updates": [{"target": "ticker-extra", "state": "activating", "reason": null}]}]}
```

If the listing is refused during the wait (the token was revoked, say), the
result is that refusal with `"fleet"` beside it, and its message says that
the change was accepted and stays. Without `wait_seconds`, without
`release`, or with the release the fleet already has, the tool returns the
fleet and does not wait. The MCP wait is capped at 300 seconds so that a
call does not outlive a client's timeout; `fleetctl` allows up to 3600.

## Waiting for metrics

`metrics_set` and `metrics_clear` take the same optional `wait_seconds` (1
to 300). With it, the tool first checks that the caller may read what it
would wait for (`devices:read`, and `fleets:read` for a fleet), sends the
change, and then reads the fleet's members, or the one device, at most once
a second. A device is done when its desired state shows the change number
(or a later one) and it is `enrolled` or `offline`, or its last report names
that change and its QM metrics recording is `active`, `inactive` or
`failed`. This is the rule of `fleetctl`'s metrics commands
([cli.md](cli.md#metrics)). The tool returns:

```json
{"fleet": {…the fleet, as PUT answers it…},
 "devices": [{"did": "…", "state": "online", "done": true,
   "metrics": {"state": "active", "interval_seconds": 5, "reason": null}}]}
```

with `"device"` in place of `"fleet"` for a device. When the seconds run out
first, the result is a `timeout` tool error (code 504) with the devices as
last read; the change stays accepted.

## Adding tools

Each tool is declared once as an action: its name, the REST method and path
it sends, and its typed arguments. Other parts of the fleet service can
register actions of their own, and their tools get the same credential
check, argument check, `confirm` rule, refusals and audit entries. The fleet
service refuses to start when a tool name is registered twice or has no
`fleetctl` command of the same name, which keeps the CLI and the MCP server
in step. The details are in the code under `internal/mcpserver/`.
