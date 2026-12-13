# The command line: `fleetctl` and `fleetd`

## fleetctl

`fleetctl` is apikit's command tree (v0.5.0), named `fleetctl`, with apikit's
commands and the fleet service's own. `make build` links it with apikit's
token prefix `fleetctl`; the settings below hold only in a binary linked that
way.

| Command | What it does |
|---|---|
| `login`, `user`, `keys`, `tokens`, `admin`, `version` | apikit's commands, unchanged (`admin users create`, `admin tokens create <user> --name <n> --permissions <list> [--expires 0\|30\|60\|90]`, …) |
| `ca show` | `GET /api/v1/ca`: the CA certificates the fleet service trusts and, while a CA is being replaced, the overlap, its end and how many devices are still under the old CA |
| `status` | `GET /api/v1/status`: whether the fleet service is connected to the broker, and how many devices are `Online`, `Offline` and `Enrolled` |
| `audit list [--since <time>] [--user <id>] [--resource <kind>/<name>] [--limit <n>] [--cursor <c>]` | `GET /api/v1/audit`: audit entries, newest first, with the filters given |
| `device-type create <file>` | `POST /api/v1/device-types` with the JSON object of the file, or of stdin for `-` |
| `device-type list [--limit <n>] [--cursor <c>]` | `GET /api/v1/device-types`: a page of device types, in the order of their names |
| `device-type show <name>` | `GET /api/v1/device-types/<name>` |
| `device-type set <name> --default-release <release\|none>` | `PATCH /api/v1/device-types/<name>`: sets the default release, or clears it with `none` (sent as null) |
| `device-type delete <name> --confirm` | `DELETE /api/v1/device-types/<name>`; prints `{}` |
| `release create <file>` | `POST /api/v1/releases` with the JSON object of the file, or of stdin for `-` |
| `release list [--type <device type>] [--limit <n>] [--cursor <c>]` | `GET /api/v1/releases`: a page of releases, in the order of their names, only those of the device type with `--type` |
| `release show <name>` | `GET /api/v1/releases/<name>` |
| `release delete <name> --confirm` | `DELETE /api/v1/releases/<name>`; prints `{}` |
| `fleet create <file>` | `POST /api/v1/fleets` with the JSON object of the file, or of stdin for `-` |
| `fleet list [--limit <n>] [--cursor <c>]` | `GET /api/v1/fleets`: a page of fleets, in the order of their names |
| `fleet show <name>` | `GET /api/v1/fleets/<name>` |
| `fleet set <name> [--release <r>\|none] [--update-mode automatic\|safe] [--selector k=v …\|--no-selector] [--value k=v …\|--no-values] [--wait <seconds>]` | `PATCH /api/v1/fleets/<name>` with the parts the flags name; with `--wait` and `--release`, waits until every member has taken the change in and rests |
| `fleet update <name> --now [--force] [--ttl <seconds>] [--wait <seconds>]` | `POST /api/v1/fleets/<name>/update`: nudges every member of the fleet and prints what became of each nudge; with `--force` each also activates the changes it holds back in safe mode |
| `fleet metrics enable <name> [--interval <seconds>] [--wait <seconds>]` | `PUT /api/v1/fleets/<name>/metrics` with `{"enabled": true}`, and `interval_seconds` when `--interval` is given: records resource metrics in QM on every member |
| `fleet metrics disable <name> [--wait <seconds>]` | `PUT /api/v1/fleets/<name>/metrics` with `{"enabled": false}` |
| `fleet delete <name> --confirm` | `DELETE /api/v1/fleets/<name>`; prints `{}` |
| `device list [--fleet <name>] [--type <device type>] [--label k=v …] [--state <state>] [--limit <n>] [--cursor <c>]` | `GET /api/v1/devices`: a page of devices, in the order of their DIDs, that match every filter given |
| `device show <did>` | `GET /api/v1/devices/<did>`: the device with its fleet, conditions and desired state, and beside it `actual`, its last inventory, and `last_seen`, when that arrived (both null before its first report) |
| `device label <did> k=v\|k- …` | `PATCH /api/v1/devices/<did>/labels`: `k=v` sets a label, `k-` removes it (sent as null) |
| `device override set <did> [--release <r>] [--update-mode automatic\|safe]` | `PUT /api/v1/devices/<did>/override` with the parts given, which replace the override |
| `device override clear <did>` | `DELETE /api/v1/devices/<did>/override` |
| `device metrics enable <did> [--interval <seconds>] [--wait <seconds>]` | `PUT /api/v1/devices/<did>/metrics` with `{"enabled": true}`, and `interval_seconds` when `--interval` is given: the device's own setting, whatever its fleet's |
| `device metrics disable <did> [--wait <seconds>]` | `PUT /api/v1/devices/<did>/metrics` with `{"enabled": false}` |
| `device metrics clear <did> [--wait <seconds>]` | `DELETE /api/v1/devices/<did>/metrics`: the device follows its fleet's setting again |
| `device update <did> --now [--force] [--ttl <seconds>] [--wait <seconds>]` | `POST /api/v1/devices/<did>/update`: nudges the device and prints what became of the nudge |
| `device delete <did> --confirm` | `DELETE /api/v1/devices/<did>`; prints `{}` |
| `enrollment token create [--count <n>] [--ttl <duration>]` | `POST /api/v1/enrollment-tokens` with the flags given; prints the tokens with their plaintexts, which no later command prints |
| `enrollment token list [--limit <n>] [--cursor <c>]` | `GET /api/v1/enrollment-tokens`: a page of tokens with their states, newest first |
| `enrollment token revoke <id>` | `DELETE /api/v1/enrollment-tokens/<id>`; prints `{}` |
| `enrollment list [--state Pending\|Approved\|Rejected] [--limit <n>] [--cursor <c>]` | `GET /api/v1/enrollments`: a page of enrollment requests, newest first |
| `enrollment approve <did> [--label k=v …]` | `POST /api/v1/enrollments/<did>/approve` with the labels given: the device gets its certificate and is added |
| `enrollment deny <did> --reason <text>` | `POST /api/v1/enrollments/<did>/deny` |
| `enrollment reopen <did>` | `POST /api/v1/enrollments/<did>/reopen`: a rejected request is pending again |
| `approval list [--did <did>] [--limit <n>] [--cursor <c>]` | `GET /api/v1/approvals`: the changes devices in safe mode hold back, with the decision stored for each |
| `approval approve <did> <change>` | `POST /api/v1/approvals/<did>/<change>/approve`: the operator's approval of a held change |
| `approval deny <did> <change>` | `POST /api/v1/approvals/<did>/<change>/deny`: the change stays staged until it is approved or leaves the desired state |

There is no `orgs` command: organizations are unused. The device-type and
release commands are described in [Device types and
releases](#device-types-and-releases), the fleet and device commands in
[Fleets and devices](#fleets-and-devices), where the approval commands are
too, the enrollment commands in
[Enrollment](#enrollment); the endpoints they call, in
[api.md](api.md#device-types-and-releases),
[api.md](api.md#fleets-and-devices) and [api.md](api.md#enrollment).

### Settings

The endpoint, the credential and the CA file come from the flags
`--endpoint-url`, `--api-key` and `--ca-file`, else from
`FLEETCTL_ENDPOINT_URL`, `FLEETCTL_API_KEY` and `FLEETCTL_CA_FILE`, else from
`endpoint_url`, `api_key` and `ca_file` in `$HOME/.fleetctl/config.toml`
(`$FLEETCTL_CONFIG_DIR/config.toml` when set). The CA file's certificates are
trusted in addition to the system's.

### Output and exit codes

`fleetctl` writes JSON and nothing else to stdout, human-readable messages to
stderr, and never reads from the terminal. `fleetctl <command> --help --json`
prints the command's arguments, flags and subcommands as one JSON object;
`fleetctl --help --json` prints the whole command tree.

| Exit | When | stdout |
|---|---|---|
| 0 | success | the answer's JSON |
| 1 | the fleet service refused or failed the request | the fleet service's error envelope |
| 2 | a mistake on the client side, or the fleet service could not be reached or trusted | an error envelope |

The error envelope is `{"error": {"code": N, "message": "…", "error_type":
"…"}}`. For the fleet service's own commands (`ca show`, `audit list`,
`device-type …`, `release …`, `fleet …`, `device …`) it carries the fleet service's
`error_type` (see [api.md](api.md#errors)); an error answer without one gets
the one its status maps to there, and a success answer that is not JSON is
`internal` with the answer's status as `code` (exit 1). A failure on the
client side carries one of these:

| `error_type` | When | `code` |
|---|---|---|
| `usage` | a mistake found before the command runs: an unknown command or flag, a flag value of the wrong kind, a wrong number of arguments, a missing required flag, no endpoint or credential from any source; in the fleet service's own commands also an unusable CA file or endpoint URL | 2 |
| `unreachable` | one of the fleet service's own commands got no answer; the message names the endpoint URL (`cannot reach the fleet service at <url>: <reason>`) | 2 |
| `untrusted-certificate` | one of the fleet service's own commands reached a server whose certificate is signed neither by the CA file nor by a CA the system trusts; neither the request nor the credential was sent (`server certificate is not trusted: <url>: <reason>`) | 2 |
| `unreadable-file` | the file of a `create` cannot be read, is empty, or does not hold exactly one JSON object; the message names the file, or `stdin` for `-` (`file r1.json is empty`); nothing was sent | 2 |
| `confirm-required` | a `delete` without `--confirm` (`deleting release "r1" needs --confirm; nothing was deleted`); nothing was sent | 2 |

Each request of the fleet service's own commands gives up after 30 s, its
TLS handshake included.
`fleet set --wait <seconds>`, and the `--wait` of a metrics command, that
runs out before every device it waits for is done prints the envelope `{"error": {"code": 1, "message": "…",
"error_type": "timeout"}, "devices": [ … ]}` and exits 1 (see [Fleets and
devices](#fleets-and-devices)).

apikit's own commands are unchanged ([ADR 02](adr/02-type-client-mistakes-before-a-command-runs.md)):
a mistake found before they run is `usage` as above, but an error they meet
while running is printed in apikit's form, `{"error": {"code": N, "message":
"…"}}` without an `error_type`, and a refusal of the fleet service through
them carries its `code` and `message` but not its `error_type`.

### Device types and releases

A device type and a release are created from JSON files (`-` reads stdin).
A device type:

```json
{"name": "demo-a", "os_image_repository": "quay.io/example/demo-os", "architecture": "aarch64"}
```

A release of it, every image pinned by its digest:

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
      "image": "quay.io/example/ticker@sha256:<64 hexadecimal characters>",
      "config_files": [{"path": "/etc/ticker.conf", "content": "interval=5\n"}],
      "activation": "restart",
      "min_os_version": "1.2"
    }
  ]
}
```

```
fleetctl device-type create demo-a.json
fleetctl release create r1.json
fleetctl device-type set demo-a --default-release r1
fleetctl device-type show demo-a
fleetctl release delete r1 --confirm    # exit 1, error_type in-use: demo-a names it as its default
```

A release is never changed: to change what a device type runs, create a
new release and make it the default. A refusal of the fleet service is
printed as it came, with exit code 1: `unknown-device-type`,
`unknown-release`, `already-exists`, `not-pinned`, `type-mismatch`,
`in-use`, `invalid-request` (see [api.md](api.md#device-types-and-releases)).

### Fleets and devices

A fleet is created from a JSON file (`-` reads stdin) and changed with
flags:

```json
{"name": "f1", "device_type": "demo-a", "selector": {"region": "eu"}, "config_values": {"interval": "5"}}
```

```
fleetctl fleet create f1.json
fleetctl fleet set f1 --release r1 --wait 60
fleetctl device list --fleet f1 --label site=north --state Enrolled
fleetctl device label 0123456789abcdef0123456789abcdef site=north role-
fleetctl device override set 0123456789abcdef0123456789abcdef --release r2
fleetctl device show 0123456789abcdef0123456789abcdef
fleetctl device override clear 0123456789abcdef0123456789abcdef
```

`fleet set <name>` sends only the parts its flags name, each replacing that
part alone:

| Flag | Sends |
|---|---|
| `--release <r>`, `--release none` | `release`: the name, or null to clear it |
| `--update-mode automatic\|safe` | `update_mode` |
| `--selector k=v` (repeatable) | `selector`: the pairs given are the whole new selector |
| `--no-selector` | `selector: {}`: every device of the fleet's type matches |
| `--value k=v` (repeatable) | `config_values`: the pairs given are all the new values |
| `--no-values` | `config_values: {}` |

No flag that changes something, `--selector` with `--no-selector`, `--value`
with `--no-values`, or a pair without `=` or with an empty key is `usage`
(exit 2), and nothing is sent. `device label` takes `k=v` to set a label and
`k-` to remove it; any other argument is `usage`. A pair with an empty value
(`k=`) is sent as it is, and the fleet service refuses it with 400
`invalid-request` (exit 1). `device override set` needs `--release`,
`--update-mode` or both, else `usage`. Each delete needs `--confirm`.

**Waiting.** `fleet set` returns as soon as the fleet service has answered.
With `--wait <seconds>` (a whole number from 1 to 3600, else `usage` naming
`--wait`, and nothing sent) and `--release`, it reads the change's number
from the answer and lists the fleet's devices (`GET
/api/v1/devices?fleet=<name>`, every page) once a second until each is done:
it shows a desired state worked out under that number or a later one
([Change numbers](desired-state.md#change-numbers)), and it rests. A device
rests when its state is `Enrolled` (it never reported), when its state is
`Offline` and its last report does not name an OS update that is
`Activating`, or when its last report names the change of its desired state or a later one
(`actual.desired_change`), every app's `update` in it is null, `Updated`,
`RolledBack`, `Failed`, `Blocked`, `AwaitingApproval` or `Denied`
([device.md](device.md#the-apps)), and its OS update (`actual.os_update`) is
null, `Updated`, `RolledBack`, `Failed`, `AwaitingApproval` or `Denied`
([device.md](device.md#the-os-image)). An app or an OS image in `Staging` or
`Activating`, an OS image in `ReadyToActivate`, and a report that is no
inventory, keep the wait going. So does a device that went `Offline` while
its OS update was `Activating`: it is away for the reboot and reports the
update's end when it is back, so the wait goes on until it does or the
seconds run out. It then prints:

```json
{"fleet": { … }, "devices": [{"did": "…", "state": "Online", "desired_release": "r1", "done": true,
  "updates": [{"target": "os", "state": "Updated", "reason": null},
              {"target": "ticker-extra", "state": "Updated", "reason": null}]}]}
```

`updates` holds the OS update first, when the report has one, with the
`target` `os`, then one entry for each app of the device's last report that
has an update, with the app's name as `target`, and is `[]` for a device
without any. A wait that ends says that nothing more will happen by itself, not that
every update succeeded: read the states.

A fleet without members returns at once with `"devices": []`. With `--wait`
and flags that do not change the release, `fleet set` sends its one request
and prints the fleet. The time starts when the change is answered, and every
request of the wait ends when it runs out. When it runs out first,
`fleet set` prints the devices of its last complete pass beside the
error and exits 1; the change itself stays accepted:

```json
{"error": {"code": 1, "message": "1 of 2 members of fleet \"f1\", as last listed, had taken change 9 in and come to rest when 60 s ran out; the change stays accepted", "error_type": "timeout"},
 "devices": [{"did": "…", "state": "Online", "desired_release": "r1", "done": false,
   "updates": [{"target": "ticker-extra", "state": "Activating", "reason": null}]}, …]}
```

A device in `fleet-conflict` is no member and is not waited for; a member
with a `render-error` keeps its earlier change number, so a wait for it runs
out. So does a wait for an `Online` device whose reports name no
`desired_change`, as those of an agent of an earlier version. `device
override set` has no `--wait`.

**Metrics.** `fleet metrics enable|disable <name>` and `device metrics
enable|disable|clear <did>` switch the recording of resource metrics in QM
([api.md](api.md#metrics)):

```
fleetctl fleet metrics enable f1 --interval 5 --wait 60
fleetctl device metrics disable 0123456789abcdef0123456789abcdef
fleetctl device metrics clear 0123456789abcdef0123456789abcdef
```

Each sends its one request and prints the fleet or the device as the fleet
service answered it; a refusal is printed as it came with exit 1 (404
`not-found` for a fleet or a DID that does not exist). Only `enable` takes
`--interval`, a whole number of seconds from 1 to 10 written in decimal (10
when left out; `010` is 10, and `0x5` is `usage`);
another value (`invalid --interval 11: want whole seconds from 1 to 10`), an
`--interval` given to `disable` or `clear` (`fleet metrics disable takes no
--interval`), and anything but exactly one `<name>` or `<did>` (`device
metrics enable takes exactly one <did>, got 2 arguments`) is `usage` (exit
2), and nothing is sent.

With `--wait <seconds>` (a whole number from 1 to 3600, else `usage` naming
`--wait`, and nothing sent), each reads the change's number from the answer
and then, once a second, the devices the change concerns: the fleet's
members (`GET /api/v1/devices?fleet=<name>`, every page), or the one device
(`GET /api/v1/devices/<did>`). It waits until each is done: its desired
state shows the change's number or a later one, and its state is `Enrolled`
or `Offline`, or its last report names the change of its desired state or a
later one and carries `metrics.qm` ([device.md](device.md#the-inventory))
with the `state` `Active`, `Inactive` or `Failed`. Apps and the OS image are
not looked at. It then prints:

```json
{"fleet": { … }, "devices": [{"did": "…", "state": "Online", "done": true,
  "metrics": {"state": "Active", "interval_seconds": 5, "reason": null}}]}
```

with `"device"` in place of `"fleet"` for a device's command. A device's
`metrics` is the `metrics.qm` of its last report, null when it has none. A
fleet without members returns at once with `"devices": []`. When the seconds
run out first, the command prints the timeout envelope with the devices of
its last complete pass and exits 1; the change stays accepted:

```json
{"error": {"code": 1, "message": "1 of 2 members of fleet \"f1\", as last listed, had reported where their metrics collection stands under change 9 when 60 s ran out; the change stays accepted", "error_type": "timeout"},
 "devices": [ … ]}
```

The QM agent of this version does not report `metrics.qm`, so a wait for an
`Online` device runs out until the package `qm_metrics_collection` lands.

**Updating now.** A change of a device's desired state reaches a connected
device by itself. `device update <did> --now` and `fleet update <name> --now`
tell the device, or every member of the fleet, to fetch its desired state at
once, and print what became of each nudge
([api.md](api.md#updating-on-demand)):

```
fleetctl device update 0123456789abcdef0123456789abcdef --now
fleetctl fleet update f1 --now --ttl 60 --wait 60
```

```json
{"nudges": [{"did": "0123456789abcdef0123456789abcdef", "state": "Acknowledged"}]}
```

`--ttl` (1 to 86400, 300 when left out) is how many seconds each nudge
lives, `--wait` (1 to 300, 10 when left out) how many the command waits at
most; each is sent only when given. Without `--now`, or with a `--ttl` or a
`--wait` outside its range, the command is `usage` (exit 2) and nothing is
sent. The exit code is 0 whatever the states are. The request is given the
wait and 30 s more.

With `--force` the update also tells each device to activate the changes it
holds back in safe mode without either approval
([api.md](api.md#forcing)); `"force": true` is sent only when the flag is
given. It needs `approvals:force`; without it the fleet service refuses the
whole update with 403 `forbidden` (exit 1) and nothing is sent to a device.

**Approving.** A device in update mode `safe` holds back an app's restart,
the removal of a running app and a reboot until the operator and the device
have both approved ([device.md](device.md#approvals)). The commands of
`fleetctl approval` are the operator's part ([api.md](api.md#approvals)):

```
fleetctl approval list --did 0123456789abcdef0123456789abcdef
fleetctl approval approve 0123456789abcdef0123456789abcdef app-ticker-extra-5c0f1e2d3a4b
fleetctl approval deny 0123456789abcdef0123456789abcdef os-22aa33bb44cc
```

| Command | Request | Permission |
|---|---|---|
| `approval list [--did <did>] [--limit n] [--cursor c]` | `GET /api/v1/approvals` | `approvals:read` |
| `approval approve <did> <change>` | `POST /api/v1/approvals/<did>/<change>/approve` | `approvals:write` |
| `approval deny <did> <change>` | `POST /api/v1/approvals/<did>/<change>/deny` | `approvals:write` |

Each prints the fleet service's answer: `list` the pending changes as
`{"approvals": [...]}`, `approve` and `deny` the change with its decision.
`<change>` is the `id` the list prints. A refusal is printed as the error
envelope with exit 1: 404 `unknown-device` or `unknown-change`, 409
`wrong-state` for a change that is over, 403 `forbidden`. Another number of
arguments than two is `usage` (exit 2), and nothing is sent.

**Features and entitlements.** A feature is an app of class
`feature-on-demand` that a release lists
([api.md](api.md#features-and-entitlements)):

```
fleetctl feature add ticker-ondemand --fleet f1 --prestage
fleetctl feature remove ticker-ondemand --device 0123456789abcdef0123456789abcdef
fleetctl entitlement grant 0123456789abcdef0123456789abcdef ticker-ondemand --until 2030-01-31
fleetctl entitlement revoke 0123456789abcdef0123456789abcdef ticker-ondemand
fleetctl entitlement list --did 0123456789abcdef0123456789abcdef
```

| Command | Request | Permission |
|---|---|---|
| `feature add <feature> --fleet <fleet> [--prestage]` | `PUT /api/v1/fleets/<fleet>/features/<feature>` | `fleets:write` |
| `feature add <feature> --device <did> [--prestage]` | `PUT /api/v1/devices/<did>/features/<feature>` | `devices:write` |
| `feature remove <feature> --fleet <fleet>` | `DELETE /api/v1/fleets/<fleet>/features/<feature>` | `fleets:write` |
| `feature remove <feature> --device <did>` | `DELETE /api/v1/devices/<did>/features/<feature>` | `devices:write` |
| `entitlement grant <did> <feature> [--until <time or date>]` | `PUT /api/v1/devices/<did>/entitlements/<feature>` | `entitlements:write` |
| `entitlement revoke <did> <feature>` | `DELETE /api/v1/devices/<did>/entitlements/<feature>` | `entitlements:write` |
| `entitlement list [--did <did>] [--limit n] [--cursor c]` | `GET /api/v1/entitlements` | `entitlements:read` |

Each prints the fleet service's answer. `feature add` and `feature remove`
take exactly one of `--fleet` and `--device`: neither, or both, is `usage`
(exit 2) and nothing is sent. `--prestage` has a feature with a signal
installed before its signal turns on. `--until` is an RFC 3339 time, or a
date such as `2030-01-31` for the end of that day in UTC; without it the
entitlement has no end. A refusal is printed as the error envelope with exit
1: 404 `unknown-feature`, `unknown-fleet`, `unknown-device` or
`unknown-entitlement`, 400 `invalid-request`, 403 `forbidden`.

`device list --state` takes `Enrolled`, `Online` or `Offline`
([api.md](api.md#devices)). `fleetctl status` prints:

```json
{"broker": "connected", "devices": {"online": 2, "offline": 1, "enrolled": 0}}
```

### Enrollment

An operator, person or agent, admits a device with two commands and no
prompt: one token for the device, then the approval of its request
([enrollment.md](enrollment.md)):

```
fleetctl enrollment token create --count 1 --ttl 24h
fleetctl enrollment list --state Pending
fleetctl enrollment approve 0123456789abcdef0123456789abcdef --label region=eu
fleetctl device show 0123456789abcdef0123456789abcdef
```

`token create` sends `{}` without flags, so the fleet service's defaults (one
token, valid for 24 h) apply; `--ttl` is a duration such as `48h` or `7d`. It
prints the fleet service's answer, `{"items": [{"id", "token", "expires_at",
"created_at"}]}`; `token` is shown this once. `approve` sends `{"labels":
{…}}` only with `--label`, and no body without. A `--count` that is not an
integer, a `--label` that is not `k=v` with a non-empty key and value (`k-`
included), or `deny` without `--reason`, is `usage` (exit 2) naming the flag,
and nothing is sent. A refusal of the fleet service (`wrong-state`,
`unknown-enrollment`, `unknown-device-type`, `unavailable`, …) is printed
unchanged with exit 1.

## fleetd

```
fleetd serve [--addr host:port] [--db path] [--admin-email email]
fleetd bootstrap [--db path] [--admin-email email]
fleetd proxy --listen [host]:port --upstream host:port --cert file --key file
fleetd broker
fleetd local up [--state-dir dir] [--port port] [--tls-port port] [--broker-port port] [--device-address host]
fleetd local down [--state-dir dir]
```

- `serve` serves the REST API, and the MCP server at `/mcp`
  ([mcp.md](mcp.md)), over plain HTTP until SIGTERM or SIGINT. The
  address is `--addr`, else `FLEETD_ADDR`, else `127.0.0.1:8080`; the
  database is `--db`, else `FLEETD_DB`, else apikit's `database.path`; both
  win over `config.toml` ([ADR 03](adr/03-take-fleetds-address-from-its-own-setting.md)).
  apikit's `config.toml` is read from `$XDG_CONFIG_HOME`, else the working
  directory. With `--admin-email` (else `ADMIN_EMAIL`) on a database that
  never started, it does apikit's first start: it writes the admin token to
  `admin_token` beside `config.toml`, names that file on stderr and exits 0
  without serving. `FLEETD_CA_CERT_FILE` names the CA certificate
  `GET /api/v1/ca` serves; when its first certificate is replaced, an
  overlap of `FLEETD_CA_OVERLAP` (a duration, default `720h`; anything that
  is no duration above 0 stops `serve` at start) runs in which the old CA is
  trusted too, and at its end, with the cert-manager signer, the
  Certificates `FLEETD_SERVER_CERTIFICATES` names (comma-separated, default
  `fleetd-broker,fleetd-broker-client`) are issued anew; during an overlap
  the one `FLEETD_BROKER_CLIENT_CERTIFICATE` names (default
  `fleetd-broker-client`) is issued anew when the broker refuses the fleet
  service
  ([enrollment.md](enrollment.md#replacing-the-ca)). Device certificates are issued by the signer
  `FLEETD_SIGNER` names, `local` when unset, or `cert-manager`; any other
  value stops `serve` at start, naming the variable, and so does
  `cert-manager` without `FLEETD_SIGNER_ISSUER`. The local signer signs with
  the CA key in the file `FLEETD_CA_KEY_FILE` names, under the certificate of
  `FLEETD_CA_CERT_FILE`, both read at each approval; the cert-manager signer
  asks the cert-manager `Issuer` `FLEETD_SIGNER_ISSUER` names for each
  certificate ([enrollment.md](enrollment.md#approval-and-the-signer)).
  With `FLEETD_BROKER_URL` (`tls://host:port`) it holds a connection to the
  MQTT broker, with the client certificate and key of
  `FLEETD_BROKER_CLIENT_CERT_FILE` and `FLEETD_BROKER_CLIENT_KEY_FILE`,
  trusting the CAs of `FLEETD_CA_CERT_FILE` and, during an overlap, the old
  CA, and publishes the list of enrolled devices and the CAs it trusts there ([broker.md](broker.md#the-fleet-services-side)).
  When the URL is set and it is not `tls://host:port`, or one of the two
  files is not set or cannot be read, `serve` exits 1 naming the setting and
  listens on nothing. A broker that cannot be reached stops nothing: the REST
  API, the MCP server and `/readyz` answer as without one.
  `FLEETD_BROKER_PUBLIC_URL` is the broker's address as devices reach it,
  which an approved device is told.
- `bootstrap` is the first start on OpenShift, run by a one-time Job: it does
  apikit's first start on the database (`--db`, else `FLEETD_DB`) with
  `--admin-email`, else `ADMIN_EMAIL`, and stores the admin token in the
  Secret `fleetd-admin-token` of the pod's namespace, key `admin-token`; it
  does nothing when the Secret exists. It exits 0 on success, 1 with
  `fleetd bootstrap: <error>` on stderr, and 2 for a misused flag
  ([openshift.md](openshift.md#the-first-start-fleetd-bootstrap)).
- `proxy` ends TLS with the given certificate and passes every request to the
  upstream's plain address; a request that does not arrive over TLS is
  answered 400 by the TLS listener and never passed on. When the upstream
  does not answer, the proxy answers 502 with the error envelope and
  `error_type` `unavailable`.
- `broker` runs the MQTT 5 broker between the devices and the fleet service
  until SIGTERM or SIGINT, which end it with exit 0. It listens on
  `FLEETD_BROKER_ADDR` (default `:8883`) with the server certificate and key
  of `FLEETD_BROKER_CERT_FILE` and `FLEETD_BROKER_KEY_FILE`, read anew for
  each connection, and admits only clients with a certificate under a CA of
  the file `FLEETD_CA_CERT_FILE` names, read anew for each connection, or
  under a CA the fleet service named in its list. Without one of the three files it
  exits 2 naming the setting; with a file that is not PEM, or an address it
  cannot listen on, it exits 1 with one line on stderr. It logs one JSON
  object per line on stderr ([broker.md](broker.md)).
- `local up` runs the fleet service on this machine (`make cloud-up`, state
  directory `.fleetd`, ports 8080, 8443 and 8883). On the first run, which
  `ADMIN_EMAIL` must be set for, it does the first start and moves the admin
  token to `admin-token` (mode 0600), and creates `ca.crt`/`ca.key` (ECDSA
  P-256, 10 years) and `server.crt`/`server.key` for `localhost`,
  `127.0.0.1`, `::1`, the machine's addresses and `10.0.2.2`, under which a
  device in QEMU reaches this machine; keys are mode 0600. It
  also creates `broker.crt`/`broker.key`, the broker's server certificate
  for the same names and addresses, and `fleet-service.crt`/`fleet-service.key`,
  the fleet service's client certificate with the common name
  `fleet-service`. It
  checks the three ports are free before starting anything, starts `broker`
  on `:<broker-port>` (default 8883), `serve` on
  `127.0.0.1:<port>` with `FLEETD_CA_CERT_FILE` and `FLEETD_CA_KEY_FILE` naming
  `ca.crt` and `ca.key`, `FLEETD_BROKER_URL=tls://127.0.0.1:<broker-port>`,
  the client certificate's two files and
  `FLEETD_BROKER_PUBLIC_URL=tls://<device address>:<broker-port>`, and `proxy`
  on `:<tls-port>` in the background (process
  ids in `broker.pid`, `fleetd.pid` and `proxy.pid`, each locked by its process while it
  runs, logs in `broker.log`, `fleetd.log` and `proxy.log`),
  waits for a TLS connection to the broker and up to 30 s for `/readyz`
  through the proxy, and prints
  `{"endpoint_url","admin_token_file","ca_file","broker_url"}`, the last
  `tls://localhost:<broker-port>`. `--device-address` (default `10.0.2.2`, a
  host name or an IP address) is the address devices reach this machine by;
  both server certificates name it. `FLEETD_BROKER_*` variables of the
  caller's environment are not passed on. Later runs reuse the CA,
  the admin token and the database; each certificate is reused unless
  it is not under the CA, expires within 30 days or misses one of those names and addresses
  ([ADR 04](adr/04-renew-the-local-server-certificate-under-the-same-ca.md)).
  The state directory is kept at mode 0700.
  When a step fails it stops what it started and exits non-zero.
- `local down` (`make cloud-down`) stops the three processes and keeps the state
  directory; it exits 0 when nothing runs. It signals a recorded process id
  only while its file is locked, so never a later process that reused the
  id.
