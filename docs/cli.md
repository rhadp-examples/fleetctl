# The command line: `fleetctl` and `fleetd`

The project ships two programs. `fleetctl` is the client you, as an
operator, use to drive a fleet: define what devices run, admit new devices,
group them into fleets, roll out releases and watch them land. `fleetd` is
the fleet service itself, plus the helpers that run beside it: the MQTT
broker, a TLS proxy and a one-command local setup. This document is for
operators and for anyone scripting `fleetctl`, by hand or from an AI agent.
For how the pieces fit together, read [architecture.md](architecture.md)
first.

## Contents

- [Pointing fleetctl at a fleet service](#pointing-fleetctl-at-a-fleet-service): where the endpoint, credential and CA come from.
- [Output and exit codes](#output-and-exit-codes): JSON on stdout, no prompts, what each exit code means.
- [Device types and releases](#device-types-and-releases): define what a kind of device runs.
- [Enrollment](#enrollment): admit a new device.
- [Fleets and devices](#fleets-and-devices): group devices, roll out a release and wait, update now, approvals, features, metrics.
- [Status and the audit log](#status-and-the-audit-log): is the service healthy, and who did what.
- [Command reference](#command-reference): every `fleetctl` command on one page.
- [fleetd](#fleetd): the server-side subcommands and when you use each.

## Pointing fleetctl at a fleet service

`fleetctl` needs three things: the fleet service's URL, a credential, and,
when the service's certificate is not signed by a CA your system already
trusts, a CA file. Each comes from the first of these that sets it:

| Setting | Flag | Environment variable | `config.toml` key |
|---|---|---|---|
| Endpoint URL | `--endpoint-url` | `FLEETCTL_ENDPOINT_URL` | `endpoint_url` |
| Credential | `--api-key` | `FLEETCTL_API_KEY` | `api_key` |
| Extra CA certificates (PEM) | `--ca-file` | `FLEETCTL_CA_FILE` | `ca_file` |

The configuration file is `~/.fleetctl/config.toml`, or
`$FLEETCTL_CONFIG_DIR/config.toml` when that variable is set. The CA file's
certificates are trusted in addition to the system's, not instead of them.
These names hold for a binary built with `make build`, which links
`fleetctl` with the token prefix `fleetctl`.

The credential is one of:

- the **admin token**, made at the fleet service's first start, which may do
  everything;
- an **API key** from `fleetctl login`, which, like the admin token, may do everything;
- a **personal access token** (PAT) with a list of permissions, which an
  admin makes for a local user, for example for a script or an AI agent
  ([api.md](api.md#credentials) lists the permissions).

Against the local fleet service of `make cloud-up`, the quickest route is
environment variables:

```sh
export FLEETCTL_ENDPOINT_URL=https://localhost:8443
export FLEETCTL_API_KEY="$(cat .fleetd/admin-token)"
export FLEETCTL_CA_FILE=.fleetd/ca.crt
fleetctl status
```

To store the settings instead, `fleetctl login --api-key <key>` (or
`--api-key -` to read the key from stdin) checks the key against the fleet
service and writes the endpoint, the key and the CA file to `config.toml`.
Without `--api-key`, `login` signs you in through the browser with the
service's OAuth provider.

To give a script or an agent a narrow credential:

```sh
fleetctl admin users create --username rollout-bot --email bot@example.com
fleetctl admin tokens create rollout-bot --name rollouts \
  --permissions fleets:read,fleets:write,devices:read --expires 30
```

## Output and exit codes

`fleetctl` is built to be scripted and to be driven by agents:

- **stdout carries JSON and nothing else**: the fleet service's answer on
  success, an error envelope on failure. Human-readable messages go to
  stderr.
- **It never prompts.** Every input is an argument, a flag, a file or stdin.
  A destructive command asks for `--confirm` instead of a yes/no question.
- **It describes itself.** `fleetctl <command> --help --json` prints a
  command's arguments, flags and subcommands as one JSON object;
  `fleetctl --help --json` prints the whole command tree.

| Exit | Meaning | stdout |
|---|---|---|
| 0 | success | the answer's JSON |
| 1 | the fleet service refused or failed the request, or a `--wait` ran out | the error envelope |
| 2 | a mistake on your side, or the fleet service could not be reached or trusted; nothing was changed | an error envelope |

The error envelope is:

```json
{"error": {"code": 404, "message": "…", "error_type": "unknown-release"}}
```

For a refusal by the fleet service, `error_type` is the service's own (see
[api.md](api.md#errors)). Failures found on the client side carry one of
these, always with exit 2:

| `error_type` | When |
|---|---|
| `usage` | an unknown command or flag, a bad flag value, a wrong number of arguments, a missing required flag, no endpoint or credential from any source, an unusable CA file or endpoint URL |
| `unreachable` | no answer from the fleet service (`cannot reach the fleet service at <url>: <reason>`) |
| `untrusted-certificate` | the server's certificate is signed neither by the CA file nor by a CA the system trusts; the request and the credential were not sent |
| `unreadable-file` | the file of a `create` cannot be read, is empty, or does not hold exactly one JSON object (`-` reads stdin) |
| `confirm-required` | a `delete` without `--confirm` (`deleting release "r1" needs --confirm; nothing was deleted`) |

A `--wait` that runs out prints `error_type` `timeout` with exit 1 (see
[Rolling out a release and waiting](#rolling-out-a-release-and-waiting)).
Each request gives up after 30 seconds, TLS handshake included.

The account commands that come from the apikit library (`login`, `user`,
`keys`, `tokens`, `admin`, `version`) follow the same rules for mistakes
found before they run, but print errors they meet while running without an
`error_type` ([ADR 02](adr/02-type-client-mistakes-before-a-command-runs.md)).

## Device types and releases

A **device type** is a kind of device: its OS image repository and its CPU
architecture. A **release** is an immutable, fully pinned set of software
for one device type: an OS image digest and the apps that run in QM. You
never edit a release; to change what devices run, create a new release and
point a fleet (or the device type's default) at it. See
[api.md](api.md#device-types-and-releases) for every field.

A device type, `demo-a.json`:

```json
{"name": "demo-a", "os_image_repository": "ghcr.io/example/demo-os", "architecture": "aarch64"}
```

A release of it, `r1.json`, every image pinned by its digest:

```json
{
  "name": "r1",
  "device_type": "demo-a",
  "os_image_digest": "sha256:<64 hexadecimal characters>",
  "apps": [
    {"name": "base-tools", "class": "platform-bound", "activation": "none"},
    {
      "name": "ticker",
      "class": "independent",
      "image": "ghcr.io/example/ticker@sha256:<64 hexadecimal characters>",
      "config_files": [{"path": "/etc/ticker.conf", "content": "interval=5\n"}],
      "activation": "restart",
      "min_os_version": "1.2"
    }
  ]
}
```

```sh
fleetctl device-type create demo-a.json
fleetctl release create r1.json                  # or: cat r1.json | fleetctl release create -
fleetctl device-type set demo-a --default-release r1
fleetctl release list --type demo-a
fleetctl release delete r1 --confirm             # exit 1, in-use: demo-a names it as its default
```

The default release is what a device of the type runs when no fleet or
override gives it one; `--default-release none` clears it. You can delete
a device type or a release only when nothing refers to it. Typical
refusals: `unknown-device-type`, `unknown-release`, `already-exists`,
`not-pinned`, `type-mismatch`, `in-use`, `invalid-request`.

## Enrollment

A new device asks to join with a one-time token; you approve its request,
and the fleet service signs its certificate. Neither step prompts, so a
person or an agent can do it ([enrollment.md](enrollment.md) explains the
whole flow):

```sh
fleetctl enrollment token create --count 1 --ttl 24h   # put the token on the device
fleetctl enrollment list --state pending
fleetctl enrollment approve 0123456789abcdef0123456789abcdef --label region=eu
fleetctl device show 0123456789abcdef0123456789abcdef
```

- `token create` issues 1 to 100 tokens (`--count`, 1 by default), each
  valid for `--ttl` (a duration from `1m` to `7d`, such as `48h`; 24 hours
  by default). It prints each token's plaintext **once**; `token list`
  never shows it again. `token revoke <id>` withdraws an unused token.
- `approve` adds the device, with the labels you give (`--label k=v`,
  repeatable). The device type the device reports must exist.
- `deny <did> --reason <text>` rejects a request (1 to 500 characters);
  `reopen <did>` makes a rejected request pending again, with no new token.

Typical refusals: `wrong-state`, `unknown-enrollment`,
`unknown-device-type`, `unavailable`.

## Fleets and devices

A **fleet** groups devices of one type by a label selector and gives them a
release, an update mode (`automatic` or `safe`) and config values. From
those, the fleet service works out each device's **desired state** and
pushes it to connected devices; [desired-state.md](desired-state.md) explains
how. A device belongs to the one fleet of its type whose selector its labels
match. One that matches none runs its device type's default release; one
that matches two or more belongs to none and keeps its last desired state
(condition `fleet-conflict`).

### Creating and changing a fleet

A fleet is created from a JSON file and then changed with flags:

```json
{"name": "f1", "device_type": "demo-a", "selector": {"region": "eu"}, "config_values": {"interval": "5"}}
```

```sh
fleetctl fleet create f1.json
fleetctl fleet set f1 --release r1 --update-mode safe
fleetctl fleet show f1
fleetctl device list --fleet f1 --state online
```

`fleet set <name>` sends only what its flags name, and each flag replaces
that part alone:

| Flag | Changes |
|---|---|
| `--release <r>`, `--release none` | the fleet's release, or clears it |
| `--update-mode automatic\|safe` | how members take an update ([Approvals](#approvals)) |
| `--selector k=v` (repeatable) | the selector: the pairs given are the whole new selector |
| `--no-selector` | clears the selector: every device of the fleet's type matches |
| `--value k=v` (repeatable) | the config values: the pairs given are all the new values |
| `--no-values` | clears the config values |
| `--wait <seconds>` | with `--release`, waits for the rollout ([below](#rolling-out-a-release-and-waiting)) |

At least one changing flag is needed, and a flag cannot be combined with the
one that clears the same part. `fleet delete <name> --confirm` deletes the
fleet; its members are left in no fleet.

### Labels and overrides

Labels decide which fleet a device belongs to. An override pins one device
to a release or update mode, whatever its fleet says, for example to try a
release on one device first:

```sh
fleetctl device label 0123456789abcdef0123456789abcdef site=north role-   # set site, remove role
fleetctl device override set 0123456789abcdef0123456789abcdef --release r2
fleetctl device override clear 0123456789abcdef0123456789abcdef
```

`device label` takes `k=v` to set a label and `k-` to remove it; other
labels stay. `device override set` needs `--release`, `--update-mode` or
both, and replaces the whole override. `device show <did>` prints the
device with its desired state and, as `actual`, its last report and
`last_seen` (both null before its first report).

### Rolling out a release and waiting

`fleet set --release` returns as soon as the fleet service has accepted the
change. Each accepted change gets a **change number**
([desired-state.md](desired-state.md#change-numbers)). With `--wait
<seconds>` (1 to 3600), `fleetctl` then follows the rollout: once a second
it lists the fleet's members until each one has received a desired state
with that change number (or a later one) and has come to rest.

```mermaid
sequenceDiagram
    participant Op as fleetctl
    participant FS as fleetd
    participant Dev as Device (app agent)
    Op->>FS: PATCH fleet f1, release r2
    FS-->>Op: fleet, change 9
    FS->>Dev: desired state, change 9
    loop once a second, until every member rests or time runs out
        Dev->>FS: report: OS and app updates under change 9
        Op->>FS: list devices of fleet f1
        FS-->>Op: each member's change number and last report
    end
    Op-->>Op: print fleet and devices, exit 0
```

A member **rests** when nothing more will happen by itself:

- it never reported (`enrolled`), or
- it is `offline` and was not activating an OS update when it last reported,
  or
- its last report names the change of its desired state, every app update is
  `updated`, `rolled-back`, `failed`, `blocked`, `awaiting-approval` or
  `denied`, and the OS update is `updated`, `rolled-back`, `failed`,
  `awaiting-approval` or `denied`.

Updates in `staging`, `activating` or `ready-to-activate` keep the wait
going. A device that goes offline while activating an OS update is away for
its reboot, so the wait keeps going until it reports back. The states are
explained in [device.md](device.md).

On success `fleet set` prints:

```json
{"fleet": { … }, "devices": [{"did": "…", "state": "online", "desired_release": "r2", "done": true,
  "updates": [{"target": "os", "state": "updated", "reason": null},
              {"target": "ticker", "state": "updated", "reason": null}]}]}
```

`updates` lists the OS update first (target `os`), then each app with an
update. **A finished wait means nothing more will happen on its own, not
that every update succeeded: read the states.** When the time runs out
first, `fleet set` prints the members as last listed beside a `timeout`
error and exits 1; the change itself stays accepted:

```json
{"error": {"code": 1, "message": "1 of 2 members of fleet \"f1\", as last listed, had taken change 9 in and come to rest when 60 s ran out; the change stays accepted", "error_type": "timeout"},
 "devices": [ … ]}
```

**A fleet service that cannot be reached does not end the wait.** The
change was accepted before the wait began, so a listing that gets no
answer (the cluster's load balancer refusing connections for a while, the
fleet service restarting) is tried again a second later, until the time
runs out. If it runs out before a listing got through again, the
`timeout` envelope adds why: `…when 60 s ran out; by then the fleet
service could not be reached (cannot reach the fleet service at <url>:
<reason>); the change stays accepted`, with the members as last listed.
Any other failure of a listing, such as a refusal by the fleet service,
ends the wait at once with that error. The metrics commands' `--wait`
does the same.

Some waits can only run out: a member with a `render-error` keeps its
earlier change number, and an online device whose agent is too old to
report a change number never matches. A device in `fleet-conflict` is no
member and is not waited for. A fleet without members returns at once.

### Updating now

A connected device picks up a new desired state by itself. To make a device,
or every member of a fleet, fetch its desired state right away, nudge it:

```sh
fleetctl device update 0123456789abcdef0123456789abcdef --now
fleetctl fleet update f1 --now --ttl 60 --wait 60
```

```json
{"nudges": [{"did": "0123456789abcdef0123456789abcdef", "state": "acknowledged"}]}
```

`--now` is required. `--ttl` (1 to 86400 seconds, 300 by default) is how
long each nudge stays valid for a device that is away; `--wait` (1 to 300,
10 by default) is how long the command waits for acknowledgements. The exit
code is 0 whatever the nudges' states ([api.md](api.md#updating-on-demand)).

With `--force`, each device also activates the changes it holds back in
safe mode without waiting for either approval. That needs the permission
`approvals:force`; without it the whole update is refused with 403
`forbidden` and nothing reaches a device.

### Approvals

A device in update mode `safe` holds back disruptive steps (an app's
restart, the removal of a running app, a reboot into a new OS image) until
both you and the device approve ([device.md](device.md#approvals) explains
the device's side). Your part:

```sh
fleetctl approval list --did 0123456789abcdef0123456789abcdef
fleetctl approval approve 0123456789abcdef0123456789abcdef app-ticker-extra-5c0f1e2d3a4b
fleetctl approval deny 0123456789abcdef0123456789abcdef os-22aa33bb44cc
```

`<change>` is the `id` that `approval list` prints. A denied change stays
staged until it is approved or leaves the desired state. Typical refusals:
`unknown-device`, `unknown-change`, `wrong-state` (the change is over),
`forbidden`. See [api.md](api.md#approvals).

### Features and entitlements

A **feature** is an optional app (class `feature-on-demand`) that a release
lists. A device gets it only when you add it to the device or its fleet, or
when the device holds an **entitlement** to it, granted for good or until a
date ([desired-state.md](desired-state.md#features)):

```sh
fleetctl feature add ticker-ondemand --fleet f1 --prestage
fleetctl feature remove ticker-ondemand --device 0123456789abcdef0123456789abcdef
fleetctl entitlement grant 0123456789abcdef0123456789abcdef ticker-ondemand --until 2030-01-31
fleetctl entitlement revoke 0123456789abcdef0123456789abcdef ticker-ondemand
fleetctl entitlement list --did 0123456789abcdef0123456789abcdef
```

`feature add` and `feature remove` take exactly one of `--fleet` and
`--device`. `--prestage` installs a feature that has a signal before its
signal turns on. `--until` is an RFC 3339 time, or a date such as
`2030-01-31` for the end of that day in UTC.

### Metrics

You can switch on the recording of resource metrics in QM for a whole fleet,
or for one device whatever its fleet says
([api.md](api.md#metrics)):

```sh
fleetctl fleet metrics enable f1 --interval 5 --wait 60
fleetctl device metrics disable 0123456789abcdef0123456789abcdef
fleetctl device metrics clear 0123456789abcdef0123456789abcdef   # follow the fleet again
```

`--interval` (only on `enable`) is the sampling period, 1 to 10 whole
seconds, 10 by default. With `--wait <seconds>` (1 to 3600) the command
waits until each device concerned has received the change and reported
where its recording stands (`active`, `inactive` or `failed`), or is
`enrolled` or `offline`. Apps and the OS image are not looked at. It prints
the fleet (or device) and each device's `metrics`:

```json
{"fleet": { … }, "devices": [{"did": "…", "state": "online", "done": true,
  "metrics": {"state": "active", "interval_seconds": 5, "reason": null}}]}
```

A wait that runs out prints the `timeout` envelope with the devices and
exits 1, as for `fleet set`. How to read and convert a recording is in
[device.md](device.md).

## Status and the audit log

```sh
fleetctl status
fleetctl audit list --since 2026-12-01T00:00:00Z --resource fleets/f1
fleetctl ca show
```

`status` tells you whether the fleet service is connected to the broker
and how many devices are in each state:

```json
{"broker": "connected", "devices": {"online": 2, "offline": 1, "enrolled": 0}}
```

`audit list` shows every change made through the REST API, the CLI or the
MCP server, newest first; filter by `--since` (RFC 3339), `--user` (a user
id, or `admin-token`) and `--resource` (the resource or anything below it).
`ca show` prints the CA certificates the fleet service trusts and, while a
CA is being replaced, the overlap and how many devices are still on the old
one ([enrollment.md](enrollment.md#replacing-the-ca)).

Every `list` command returns one page. Pass `--limit <n>` (1 to 1000) and
`--cursor <next_cursor>` to page through ([api.md](api.md#lists)).

## Command reference

`<did>` is a device's 32-character hexadecimal ID. A `<file>` of `-` reads
stdin. Every `list` also takes `--limit` and `--cursor`; every `delete`
needs `--confirm`.

| Command | What it does |
|---|---|
| `login [--api-key <key>\|-]`, `user`, `keys`, `tokens`, `admin`, `version` | apikit's account commands: sign in, manage your keys and tokens, and (as admin) users and their tokens |
| `status` | broker connection and device counts |
| `ca show` | the CA certificates the fleet service trusts |
| `audit list [--since <time>] [--user <id>] [--resource <kind>/<name>]` | audit entries, newest first |
| `device-type create <file>` / `list` / `show <name>` / `delete <name>` | manage device types |
| `device-type set <name> --default-release <r>\|none` | set or clear the default release |
| `release create <file>` / `list [--type <device type>]` / `show <name>` / `delete <name>` | manage releases |
| `fleet create <file>` / `list` / `show <name>` / `delete <name>` | manage fleets |
| `fleet set <name> [--release <r>\|none] [--update-mode automatic\|safe] [--selector k=v …\|--no-selector] [--value k=v …\|--no-values] [--wait <s>]` | change a fleet; with `--release` and `--wait`, follow the rollout |
| `fleet update <name> --now [--force] [--ttl <s>] [--wait <s>]` | nudge every member to fetch its desired state now |
| `fleet metrics enable <name> [--interval <s>] [--wait <s>]` / `disable <name> [--wait <s>]` | switch metrics recording for a fleet |
| `device list [--fleet <f>] [--type <t>] [--label k=v …] [--state enrolled\|online\|offline]` | list devices matching every filter |
| `device show <did>` / `delete <did>` | show or delete a device |
| `device label <did> k=v\|k- …` | set or remove labels |
| `device override set <did> [--release <r>] [--update-mode automatic\|safe]` / `clear <did>` | pin one device's release or update mode |
| `device update <did> --now [--force] [--ttl <s>] [--wait <s>]` | nudge one device |
| `device metrics enable <did> [--interval <s>] [--wait <s>]` / `disable <did>` / `clear <did>` | the device's own metrics setting |
| `enrollment token create [--count <n>] [--ttl <duration>]` / `list` / `revoke <id>` | one-time enrollment tokens |
| `enrollment list [--state pending\|approved\|rejected]` | enrollment requests, newest first |
| `enrollment approve <did> [--label k=v …]` / `deny <did> --reason <text>` / `reopen <did>` | decide on a request |
| `approval list [--did <did>]` / `approve <did> <change>` / `deny <did> <change>` | changes held back in safe mode |
| `feature add <feature> --fleet <f>\|--device <did> [--prestage]` / `remove <feature> --fleet <f>\|--device <did>` | features on demand |
| `entitlement grant <did> <feature> [--until <time\|date>]` / `revoke <did> <feature>` / `list [--did <did>]` | entitlements to features |

The REST endpoint behind each command, with its permission, is in
[api.md](api.md); the matching MCP tool is in [mcp.md](mcp.md#tools).

## fleetd

`fleetd` is one binary with several jobs. In production on OpenShift, the
manifests run `serve`, `broker` and `bootstrap` for you
([openshift.md](openshift.md)); on your own machine, `local up` runs
everything at once.

| Command | What it is for | When you use it |
|---|---|---|
| `fleetd serve [--addr host:port] [--db path] [--admin-email email]` | the fleet service: REST API, MCP server at `/mcp` ([mcp.md](mcp.md)), device enrollment, over plain HTTP | the main process in any deployment |
| `fleetd broker` | the MQTT 5 broker that devices and the fleet service connect to ([broker.md](broker.md)) | beside `serve`, wherever devices connect |
| `fleetd proxy --listen [host]:port --upstream host:port --cert file --key file` | ends TLS in front of `serve` | locally; on OpenShift a Route does this |
| `fleetd bootstrap [--db path] [--admin-email email]` | the first start in a cluster: makes the admin token and stores it in a Secret | once, as a Kubernetes Job ([openshift.md](openshift.md#the-first-start-fleetd-bootstrap)) |
| `fleetd local up [--state-dir dir] [--port p] [--tls-port p] [--broker-port p] [--device-address host]` | starts broker, service and proxy on this machine (`make cloud-up`) | development and the end-to-end walk-through |
| `fleetd local down [--state-dir dir]` | stops what `local up` started, keeping its state (`make cloud-down`) | when you are done |

All long-running commands stop cleanly on SIGTERM or SIGINT.

### serve

`serve` listens on `--addr`, else `FLEETD_ADDR`, else `127.0.0.1:8080`,
and keeps its data in the database `--db`, else `FLEETD_DB`, else apikit's
`database.path` from `config.toml` (read from `$XDG_CONFIG_HOME`, else the
working directory; [ADR 03](adr/03-take-fleetds-address-from-its-own-setting.md)).

**First start.** On a database that never started, run `serve` with
`--admin-email` (or `ADMIN_EMAIL`): it writes the admin token to the file
`admin_token` beside `config.toml`, names that file on stderr, and exits 0
without serving. Run it again to serve.

The rest of its settings are environment variables:

| Variable | What it sets |
|---|---|
| `FLEETD_CA_CERT_FILE` | the CA certificate(s) device certificates are issued under and that `GET /api/v1/ca` serves; re-read once a minute, so a replaced CA starts an overlap |
| `FLEETD_CA_OVERLAP` | how long the old CA stays trusted after it is replaced (a duration, default `720h`) |
| `FLEETD_SIGNER` | who signs device certificates: `local` (default) or `cert-manager` |
| `FLEETD_CA_KEY_FILE` | the CA key the `local` signer signs with |
| `FLEETD_SIGNER_ISSUER` | the cert-manager `Issuer` the `cert-manager` signer asks (required with it) |
| `FLEETD_SERVER_CERTIFICATES` | the cert-manager Certificates issued anew when an overlap ends (default `fleetd-broker,fleetd-broker-client`), beside the route's |
| `FLEETD_ROUTE` | the service's OpenShift Route: its Certificate `<route>-cert` is issued anew when an overlap ends, and the route then filled anew (default `fleetd`) |
| `FLEETD_BROKER_CLIENT_CERTIFICATE` | the Certificate issued anew when the broker refuses the service during an overlap (default `fleetd-broker-client`) |
| `FLEETD_BROKER_URL` | the broker to connect to, `tls://host:port`; unset means no broker |
| `FLEETD_BROKER_CLIENT_CERT_FILE`, `FLEETD_BROKER_CLIENT_KEY_FILE` | the service's client certificate for the broker |
| `FLEETD_BROKER_PUBLIC_URL` | the broker's address as devices reach it, which an approved device is told |
| `FLEETD_REGISTRY_PUBLIC_URL`, `FLEETD_REGISTRY_CREDENTIAL_URL` | the registry front's registry and credential endpoints as devices reach them, `https://host[:port]`; set both or neither. With them every image reference a device is given names the front ([registry.md](registry.md#how-devices-use-it)) |

A bad setting (an unknown signer, a missing issuer, an overlap that is not a
positive duration, a broker URL that is not `tls://host:port`, an unreadable
client certificate, one registry front address without the other or one
that is not `https://host[:port]`) stops `serve` at start with a message naming it. A
broker that cannot be reached stops nothing: the REST API, the MCP server
and `/readyz` keep answering. How CA replacement and signing work is in
[enrollment.md](enrollment.md).

### broker

`broker` listens on `FLEETD_BROKER_ADDR` (default `:8883`) with the server
certificate and key of `FLEETD_BROKER_CERT_FILE` and
`FLEETD_BROKER_KEY_FILE`, and admits only clients whose certificate is
under a CA of `FLEETD_CA_CERT_FILE` or under a CA the fleet service told it
to trust. It re-reads these files for each connection, so you can rotate
them without a restart. A missing setting exits 2; an unreadable file or an
address it cannot listen on exits 1. It logs one JSON object per line on
stderr ([broker.md](broker.md#the-log)).

### proxy

`proxy` ends TLS with the given certificate and passes each request to the
plain address of `serve`. A request that does not arrive over TLS is
answered 400; when `serve` does not answer, the proxy answers 502 with
`error_type` `unavailable`. `--listen` defaults to `:8443` and
`--upstream` to `127.0.0.1:8080`.

### bootstrap

`bootstrap` does the first start on OpenShift: it creates the admin on the
database (`--db`, else `FLEETD_DB`) with `--admin-email`, else
`ADMIN_EMAIL`, and stores the admin token in the Secret
`fleetd-admin-token` (key `admin-token`) of the pod's namespace. When the
Secret exists it does nothing, so it is safe to run again. It exits 0 on
success, 1 with `fleetd bootstrap: <error>` on stderr, 2 for a misused flag.

### local up and local down

`local up` gives you a complete fleet service on your machine, which devices
in QEMU can reach. `make cloud-up` runs it with the state directory
`.fleetd`; set `ADMIN_EMAIL` on the first run.

```mermaid
sequenceDiagram
    participant You
    participant Up as fleetd local up
    participant B as broker (:8883)
    participant S as serve (127.0.0.1:8080)
    participant P as proxy (:8443)
    You->>Up: ADMIN_EMAIL=… make cloud-up
    Up->>Up: check the ports are free
    Up->>Up: first run: admin token, CA, certificates
    Up->>B: start
    Up->>S: start, connected to the broker
    Up->>P: start, in front of serve
    Up->>B: wait for a TLS connection
    Up->>P: wait up to 30 s for /readyz
    Up-->>You: {"endpoint_url", "admin_token_file", "ca_file", "broker_url"}
```

On the first run it makes, in the state directory, the admin token
(`admin-token`), a local CA (`ca.crt`, `ca.key`), the proxy's and the
broker's server certificates, and the service's client certificate for the
broker. The server certificates name `localhost`, `127.0.0.1`, `::1`, the
machine's addresses and the device address (`--device-address`, default
`10.0.2.2`, the address under which a QEMU guest reaches its host). Later
runs reuse the CA, the token and the database, and renew a certificate only
when it expires within 30 days, is not under the CA, or misses a name
([ADR 04](adr/04-renew-the-local-server-certificate-under-the-same-ca.md)).
Keys are mode 0600 and the state directory 0700.

The three processes run in the background with their process ids in
`broker.pid`, `fleetd.pid` and `proxy.pid` and their logs in `broker.log`,
`fleetd.log` and `proxy.log`. `FLEETD_BROKER_*` variables of your shell are
not passed on. When a step fails, `local up` stops what it started and
exits non-zero.

`local down` stops the three processes and keeps the state directory, so
the next `local up` resumes with the same devices and token. It exits 0
when nothing runs, and never signals an unrelated process that reused a
recorded id.
