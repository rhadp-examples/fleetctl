# Devices: what runs on a device and how it works

A device is an AutoSD system with two partitions: the host, which owns the
OS image, and QM, where the apps run. A device built without QM has the
host alone, which then runs the apps too
([An image without QM](#an-image-without-qm)). fleetctl puts a few programs on it.
They enroll the device with the fleet service, keep one connection to the
cloud, report what the device runs, and bring it to the desired state an
operator chose: an OS image, apps, features and a metrics setting. The
device checks every change itself and undoes it when it fails, without help
from the cloud or a person.

Read this page if you run devices, in QEMU or on real hardware, and want to
know what runs on them, how an update proceeds, and how to build, boot and
troubleshoot one. For the overall picture, read
[architecture.md](architecture.md) first.

## Contents

- [The programs on a device](#the-programs-on-a-device): what runs where,
  and how the parts talk.
- [The device-state service](#the-device-state-service): the device's own
  signals, such as `safe-to-update`.
- [The host agent](#the-host-agent): the host's status, and
  [the OS update](#the-os-update) with bootc.
- [The app agent](#the-app-agent): the device's side of the fleet.
  - [Enrolling](#enrolling), [the connection to the broker](#the-connection-to-the-broker)
    and [renewing the certificate](#renewing-the-certificate).
  - [The inventory](#the-inventory) it reports and
    [the desired state](#the-desired-state) it applies.
  - [The OS image](#the-os-image), [the apps](#the-apps),
    [features](#features) and [metrics](#metrics).
  - [Approvals](#approvals): holding disruptive changes in update mode `safe`.
- [The host's metrics](#the-hosts-metrics): a recording on the host from boot.
- [The device image](#the-device-image): building a bootable disk.
- [The images a release names](#the-images-a-release-names): building and
  pushing an OS image for a release.
- [Devices in QEMU](#devices-in-qemu): booting devices on your machine.
- [Logging in and troubleshooting](#logging-in-and-troubleshooting): SSH,
  logs, `bootc status`, `qmc exec`.
- [Developing the device programs](#developing-the-device-programs): building,
  testing and running the programs by hand.

## The programs on a device

| Program | Runs in | What it does |
|---|---|---|
| `device-state` | host, `device-state.service` | holds the device's signals, `name=value` pairs the vehicle's own software sets |
| `host-agent` | host, `host-agent.service` | answers the app agent's questions about the host, and changes the OS image with bootc |
| `app-agent` | QM, the container `app-agent` (the host's, on an image without QM) | enrolls the device, holds its broker connection, reports the inventory, applies the desired state |
| `metrics-keeper` | host, only on images built with host metrics | keeps the host's metrics recording within its limits |

The app agent is the only program that talks to the cloud. It cannot change
the host itself: it asks the host agent, which runs only its own programs
with arguments it has checked. Nothing in these programs knows a vehicle:
signals are plain `name=value` data, and an app is whatever image a release
names.

The two agents talk uProtocol over Zenoh on one Unix socket,
`/run/hostlink/hostlink.sock`, which QM is shown. There is no network
address and no peer discovery. The app agent learns the device's DID from
the host agent over this link. How the link works, from the socket to the
polling rounds and what to check when it fails, is in
[hostlink.md](hostlink.md).

Every program exits 2 for a mistake in how it was called, 1 for a failure,
and 0 when SIGTERM or SIGINT ends it. Each logs one JSON object per line on
stderr, with `level`, `event` and the event's fields; on a device that is
the journal ([Logging in and troubleshooting](#logging-in-and-troubleshooting)).
This page lists the events you are likely to look for.

## The device-state service

The device-state service holds the device's signals in memory. Other
software on the device sets them; the app agent reads them through the host
agent. Two kinds of signal matter to fleetctl:

- `safe-to-update=true` is the device's approval of disruptive changes in
  update mode `safe` ([Approvals](#approvals)).
- A feature's signal, such as `accessory=connected`, starts and stops that
  feature ([Features](#features)).

Signals do not outlive the service: one that starts again holds none.

```sh
device-state serve [--socket <path>]
device-state set <name>=<value>... [--socket <path>]
device-state get [--socket <path>]
```

```sh
$ device-state set safe-to-update=true accessory=connected
{"signals":{"accessory":"connected","safe-to-update":"true"}}
```

`set` stores the pairs, replacing earlier values; `set` and `get` print
every signal the service holds. The socket is `--socket`, else
`$DEVICE_STATE_SOCKET`, else `/run/device-state/device-state.sock` (mode
0600). A name is a lowercase letter and up to 63 lowercase letters, digits
and hyphens; a value is 1 to 256 characters without control characters; the
service holds at most 256 signals.

| Outcome | Exit | stderr |
|---|---|---|
| `set` with no pair or an invalid one; nothing is stored | 2 | names the argument |
| `set` would hold more than 256 signals; nothing is stored | 1 | `device-state: too-many-signals: the service holds at most 256 signals` |
| no service answers within 2 s | 1 | `device-state service unreachable at <socket>` |

## The host agent

The host agent is the app agent's only way to the host. It answers six
requests and refuses anything else (`PERMISSION_DENIED`,
`operation-not-allowed`, logged as `refused`):

| Request | What it does |
|---|---|
| read status | the host's DID, device type, architecture, OS images, QM's state, OS update and metrics state |
| read signals | what the device-state service holds (`UNAVAILABLE`, `device-state-unavailable` when it does not answer in 2 s) |
| stage, activate, roll back, drop | change the OS image or what boots next ([The OS update](#the-os-update)) |

```json
{"did": "0123456789abcdef0123456789abcdef", "architecture": "aarch64", "device_type": "demo-a",
 "os": {"booted":   {"image": "ghcr.io/ns/demo-a-os:2", "digest": "sha256:22…", "version": "2.0"},
        "staged":   null,
        "rollback": {"image": "ghcr.io/ns/demo-a-os:1", "digest": "sha256:11…", "version": null}},
 "qm": "running", "os_update": null, "rolled_back_digest": null, "metrics": {"state": "inactive"}}
```

- `did` is `/etc/machine-id`, and `device_type` the one line of
  `/usr/lib/fleet/device-type`, which the device image holds (`null`
  without it). A machine id or device type that is not valid stops the
  agent with exit 1.
- `os` is what `bootc status --json` names as booted, staged and rollback.
  When bootc cannot be run, fails or takes more than 3 s, it is
  `{"state":"unknown","reason":"bootc-unavailable"}`.
- `qm` is `running` when `qm.service` is active, else `stopped`; on an
  image built without QM it is `absent`, and `qm.service` is not asked
  about. Whether the image has QM is read once at the start from
  `/usr/lib/fleet/qm`: only `off` says it has none; without the file, or
  with anything else in it, the image has QM
  ([ADR 37](adr/37-tell-qm-absent-on-an-image-the-qm-file-says-has-none.md)).
- `metrics` is `{"state":"active"}` when the image was built with host
  metrics and `pmlogger.service` is active, else `{"state":"inactive"}`
  ([The host's metrics](#the-hosts-metrics)).

```sh
host-agent [--socket <path>] [--device-state-socket <path>] [--machine-id-file <path>]
           [--device-type-file <path>] [--host-metrics-file <path>] [--qm-file <path>]
           [--bootc <program>] [--systemctl <program>] [--skopeo <program>]
           [--state-dir <path>] [--boot-id-file <path>] [--auth-file <path>]
           [--pull-retry-seconds <n>] [--post-boot-timeout-seconds <n>]
```

The defaults are what a device uses: the socket `$HOSTLINK_SOCKET`, else
`/run/hostlink/hostlink.sock`; the files named above and
`/usr/lib/fleet/host-metrics`; `/usr/lib/fleet/qm`; `bootc`, `systemctl` and `skopeo` from
`PATH`; the state directory `/var/lib/host-agent`; the boot id from
`/proc/sys/kernel/random/boot_id`; the auth file `/run/ostree/auth.json`; a
pull retry wait of 5 s and a post-boot check of 300 s.

### The OS update

An OS update replaces the host's image with bootc and reboots into it. The
host agent checks before and after: it stages only an image built for its
device type, and after the reboot it checks the device's health and goes
back to the previous image when the check fails. Nobody in the cloud or in
QM can stop that return
([ADR 20](adr/20-update-the-os-image-through-the-host-agents-own-checks-and-state.md)).
The app agent decides *when* to ask ([The OS image](#the-os-image)); the host
agent decides *whether* it can.

```mermaid
sequenceDiagram
    participant F as fleet service
    participant QA as app-agent
    participant HA as host-agent
    participant H as skopeo / bootc / systemctl
    F->>QA: desired state names os_image repo@sha256:…
    QA->>HA: stage repo@sha256:…
    HA-->>QA: staging
    HA->>H: skopeo inspect: label device.type matches?
    HA->>H: bootc switch image
    Note over HA: ready-to-activate
    QA->>QA: update mode safe? wait for approvals
    QA->>HA: activate sha256:…
    HA->>HA: record the digest in os-update.json
    HA-->>QA: activating
    HA->>H: systemctl reboot
    Note over HA,H: the device boots the new image
    HA->>HA: post-boot check, up to 300 s
    alt qm.service active, app agent connected, platform apps healthy
        Note over HA: updated
    else the check fails in time
        HA->>H: bootc rollback, systemctl reboot
        Note over HA: rolled-back (health-check-failed)
    end
    QA->>F: inventory with os_update
```

The update's state is `os_update` in every status and inventory, `null`
while there is none:

```json
{"state": "rolled-back", "digest": "sha256:33…", "reason": "health-check-failed", "failed_checks": ["app-unhealthy:clock"]}
```

```mermaid
stateDiagram-v2
    state "staging" as staging
    state "ready-to-activate" as ready
    state "activating" as activating
    state "updated" as updated
    state "failed" as failed
    state "rolled-back" as rolledback
    [*] --> staging: stage
    staging --> ready: bootc switch succeeded
    staging --> failed: type-mismatch, pull-failed
    [*] --> ready: roll back (bootc rollback)
    [*] --> failed: rollback-failed
    ready --> activating: activate, reboot
    ready --> [*]: drop
    activating --> ready: systemctl reboot failed
    activating --> updated: post-boot check passed
    activating --> rolledback: health-check-failed, boot-failed
```

`activating` covers both the reboot and the check after it. In update mode
`safe` the app agent reports a `ready-to-activate` image as
`awaiting-approval` or `denied` until it may activate it
([Approvals](#approvals)).

**Stage.** The image must be pinned, `<repository>@sha256:<64 lowercase
hex>`. The host agent reads its label `device.type` with `skopeo inspect
--no-tags`, which asks the registry for the image alone and not for the
repository's tags (the registry front serves no tag list), and stages only
an image whose label is its own device type (else
`failed`, `type-mismatch`, and bootc is not run). A label that cannot be
read or a `bootc switch` that fails is tried 3 times, 5 s and 10 s apart,
then the update is `failed`, `pull-failed`. The booted image is never
touched. `bootc switch` has 1800 s.

**Stage with a credential.** A stage request for an image of the registry
front carries a credential ([hostlink.md](hostlink.md#the-requests)). The
host agent writes it into its auth file, `/run/ostree/auth.json`, as
`{"auths": {"<registry host>": {"auth": "<base64 of username:password>"}}}`,
mode 0600, in a directory it makes with mode 0700 when there is none. It
reads the label with `skopeo inspect --no-tags --authfile <file> docker://<image>`
and runs `bootc switch <image>` as without a credential: bootc reads that
file by itself. The file is deleted when the stage ends, however it ends,
and the credential is kept in memory for that stage alone, its retries
included. An agent that is stopped during a stage deletes the file as it
stops, and an auth file the agent finds when it starts, left by one that
was killed, is deleted before the socket answers (`auth-file-removed`). A request without a credential writes no file and
passes no `--authfile`.

That bootc reads the file was read in bootc's source, at the tag `v1.17.5`:
`get_global_authfile` in `crates/ostree-ext/src/globals.rs` opens, as root,
`/run/ostree/auth.json` first, then `/etc/ostree/auth.json` and
`/usr/lib/ostree/auth.json`, and `merge_default_container_proxy_opts` in
`crates/ostree-ext/src/container/mod.rs` gives the file it found to every
pull that names no credentials of its own.

**Activate.** The host agent records the digest, the booted digest and the
boot id in `os-update.json`, answers `activating`, and runs `systemctl
reboot`. When the reboot fails, the update is `ready-to-activate` again and
the next activate tries again.

**The post-boot check.** For up to 300 s after the reboot, every 2 s, the
host agent checks that:

- `qm.service` is active (else `qm-not-running`), on an image with QM;
- the app agent has sent it a request since it started (else
  `app-agent-not-connected`);
- every platform-bound app is healthy, as the app agent last reported
  (else `app-unhealthy:<name>`).

When all hold, the update is `updated`. When time runs out, the host agent
runs `bootc rollback` and reboots, and the update is `rolled-back`,
`health-check-failed`, with the checks that failed.

**Other cases.**

- *A boot that failed.* The bootloader gives a new image 7 tries before it
  returns to the one before. The host agent sees the old image in a new
  boot (by the boot id) and reports `rolled-back`, `boot-failed`.
- *A reboot nobody asked for.* A host that reboots while an image is
  queued boots that image. The host agent notices at start
  (`booted-unasked`) and runs the same check with the same way back.
- *The image the host left* is reported as `rolled_back_digest`, and is
  not staged again until another image is `updated`.
- *Roll back* queues the rollback image with `bootc rollback`; it is then
  `ready-to-activate`, and an activate boots it.
- *Drop* takes back whatever is queued for the next boot, with one or two
  `bootc rollback`s. A host with a staged image and no rollback image (one
  that never updated) cannot drop it.

`os-update.json` in the state directory is what lets the host agent tell,
after any reboot, an update that passed from one that failed to boot or
never rebooted.

**Refusals.** The app agent reports a refusal as the update's `failed`
reason.

| Message | Status | When |
|---|---|---|
| `not-pinned` | `INVALID_ARGUMENT` | stage with an image not pinned by digest |
| `busy` | `ABORTED` | an image is `staging` or `activating`, or a drop is in progress |
| `not-staged` | `FAILED_PRECONDITION` | activate for a digest that is not `ready-to-activate` |
| `bad-credential` | `INVALID_ARGUMENT` | stage with a credential that fits no auth file; nothing was run |
| `rolled-back` | `FAILED_PRECONDITION` | stage or roll back to the image the host left |
| `no-rollback-image` | `FAILED_PRECONDITION` | roll back or drop without a rollback image |
| `bootc-unavailable` | `UNAVAILABLE` | activate or roll back while `bootc status` fails |
| `state-not-written` | `INTERNAL` | `os-update.json` could not be written; no reboot |
| `drop-failed` | `INTERNAL` | a `bootc rollback` of a drop failed |

**Log events** of `host-agent.service`:

| Event | Level | When |
|---|---|---|
| `refused` | warn | a request was refused; with `operation`, `reason`, and for `type-mismatch` both device types |
| `bootc-unavailable`, `bootc-available` | warn, info | `bootc status` began or stopped failing; with `reason` (`not-started`, `failed`, `no-answer`, `not-read`, `no-status`) and, for `failed`, bootc's `stderr` |
| `program-failed` | warn | `bootc switch`, `bootc rollback` or `systemctl reboot` exited non-zero; with `program`, `args`, `code` (null when a signal ended it) and `stderr`, the last 4096 bytes it wrote to stderr. The line saying what that means for the update follows. |
| `staging`, `staged`, `stage-retry`, `stage-failed` | info, warn | staging began, succeeded, failed an attempt, failed |
| `activating`, `rebooting` | info | the state file was written; the reboot was asked for |
| `post-boot-check`, `updated` | info | the check began; it passed |
| `post-boot-check-failed`, `rolled-back` | warn | the check timed out; the host went back |
| `booted-unasked`, `not-rebooted`, `never-booted`, `queued-image` | warn, info | what the host agent found at start: an unrequested boot into the queued image, no reboot, a third image booted, an image still queued |
| `rollback-queued`, `dropped`, `drop-failed` | info, error | a roll back or a drop was done, or a drop failed |
| `rollback-failed`, `reboot-failed`, `state-not-read`, `state-not-written` | warn, error | a program or the state file failed |

## The app agent

The app agent is the device's side of the fleet. It reads the host's status
and signals every 2 s, enrolls the device with its seed, and from the
approval on holds the device's one connection to the cloud: the MQTT
broker. Over it, it reports the inventory and fetches the desired state,
and it brings QM's apps and the host's OS image to what that state names.
It listens on nothing, and connects only to the seed's endpoint and the
broker.

| Flag | Default | What |
|---|---|---|
| `--socket` | `$HOSTLINK_SOCKET`, else `/run/hostlink/hostlink.sock` | the host agent's socket |
| `--seed-dir` | `/etc/fleet/seed` | the seed: `endpoint`, `ca.crt`, `token` |
| `--state-dir` | `/var/lib/app-agent` | key, certificate, desired state, app state |
| `--units-dir` | `/etc/containers/systemd` | QM's quadlet units |
| `--runtime-dir` | `/run/app-agent` | where the auth file of a pull through the registry front is while the pull runs; made with mode 0700 |
| `--poll-interval-seconds`, `--answer-limit-seconds`, `--ask-again-seconds` | 2, 5, 10 | how often it asks the host agent, how long it waits, and the wait after no answer |
| `--outcome-interval-seconds`, `--rejected-interval-seconds` | 10, 300 | how often it asks for the enrollment outcome, and after a rejection |
| `--retry-cap-seconds` | 300 | the longest back-off for the fleet service, the broker and renewals |
| `--renewal-limit-seconds` | 60 | how long a certificate renewal waits for its answer |
| `--inventory-interval-seconds` | 60 | between inventories when nothing changed |
| `--reconcile-interval-seconds` | 900 | between asks for the desired state when nothing nudges |
| `--health-timeout-seconds` | 120 | how long an app revision has to become healthy |
| `--pull-retry-seconds` | 5 | the wait before the second pull of an app image (twice that before the third) |
| `--metrics-dir` | `/var/log/pcp/pmlogger/fleet` | the metrics archive directory |
| `--metrics-look-seconds`, `--metrics-max-megabytes`, `--metrics-max-age-seconds`, `--metrics-min-free-megabytes` | 30, 50, 86400, 20 | the recording's limits ([Metrics](#metrics)); 0 turns the free-space check off |

When the host agent does not answer, the app agent logs
`host-agent-unreachable`, keeps running, and treats nothing of the host as
known until it answers again. It logs `host-status` and `signals` whenever
they change.

### Enrolling

A device enrolls once, with a one-time token, and an operator approves it
([enrollment.md](enrollment.md)). The seed is three files in `--seed-dir`:
`endpoint` (an `https://` URL), `ca.crt` (the only CA trusted for it) and
`token`.

```mermaid
sequenceDiagram
    participant QA as app-agent
    participant F as fleet service
    actor O as operator
    participant B as MQTT broker
    QA->>QA: make a P-256 key and a CSR, store both
    QA->>F: POST /enroll/requests (token, DID, device type, architecture, CSR)
    F-->>QA: pending
    O->>F: fleetctl enrollment approve DID
    loop every 10 s until approved
        QA->>F: GET /enroll/requests/DID, signed with the key
        F-->>QA: pending / rejected / approved
    end
    F-->>QA: approved: certificate, CA certificates, broker address
    QA->>B: connect with the certificate (client id = DID)
    QA->>B: inventory, then ask for the desired state
```

The agent enrolls once it has a seed, a device type from the host agent and
no certificate. Until the fleet service answers, it resends the stored
request unchanged, also after a restart, so a request whose answer was lost
is not refused. When the seed holds a new token, at the start or after the
broker refused the device, it discards what it had and enrolls with a new
key: that is how a deleted device joins again. A device that cannot enroll
still runs, without any network socket.

| Event | Level | When | Fields |
|---|---|---|---|
| `enrollment-requested` | info | the fleet service took the request | `did` |
| `enrolled` | info | approved, and the result stored | `did`, `broker` |
| `enrollment-rejected` | warn | rejected; asked again every 300 s, so a reopened request still gets through | `reason` |
| `enrollment-refused` | error | refused, such as a used or revoked token (401 `invalid-enrollment-token`); nothing more is sent until the seed holds another token | `status`, `error_type`, `message` |
| `fleet-service-unreachable` | warn | no connection, an untrusted certificate, or an answer to retry; back-off 1 s, 2 s, 4 s … up to 300 s | `reason` (`connect`, `untrusted-certificate`, `status-<code>`, `invalid-answer`), `retry_seconds`, `error` |
| `not-enrolled` | info | the agent cannot enroll; it looks again every 10 s | `reason`: `no-seed`, `incomplete-seed` (with `file`), `device-type-unknown` |

**The state directory** is QM's `/var/lib/app-agent`, mounted into the
agent's container, so it survives the container and OS updates. Its files
are the agent's alone (mode 0600):

| File | Content |
|---|---|
| `device.key`, `device.csr`, `device.crt`, `ca.crt` | the device's key, its certificate request, its certificate (common name = DID) and the CAs it trusts |
| `*.next` | a renewed key, certificate and CAs not yet connected with |
| `broker` | the broker's address, `tls://host:port` |
| `request.sha256`, `token.sha256`, `refused.sha256` | hashes of the token a request was made with, taken or refused |
| `desired.json` | the desired state last taken in |
| `apps/<name>/` | each app's state and config files |
| `metrics/pmlogger.config` | QM's metrics logger configuration (mode 0644) |

### The connection to the broker

With a certificate and a broker address, the agent connects as a uProtocol
MQTT 5 client whose client id is the DID. It presents `device.crt`, trusts
only `ca.crt`, and checks that the broker's certificate names the address
it connects to
([ADR 13](adr/13-build-the-mqtt-transport-from-a-copy-that-checks-the-brokers-name.md)).
The connection is up within 30 s of the approval, and within 10 s of a
start with a stored certificate. The device publishes on `<did>/fleet` and
subscribes to `fleet/<did>` ([broker.md](broker.md)); the inventory and the
desired state both travel over that pair
([ADR 14](adr/14-report-and-reconcile-over-the-devices-one-topic-pair.md)).
The agent reconnects itself after a loss
([ADR 12](adr/12-reconnect-to-the-broker-in-the-app-agent-not-in-the-mqtt-transport.md)).
Every message that goes over this connection, and how, is in
[uplink.md](uplink.md).

| Event | Level | When | Fields |
|---|---|---|---|
| `connected` | info | the broker admitted the device | `did`, `broker` |
| `broker-unreachable` | warn | the broker cannot be reached or verified (its name not looked up among them), the connection was lost, or the subscription was not taken in 5 s; back-off up to 300 s | `reason` (`connect`, `connection-lost`, `not-listening`, `invalid-address`, `client`), `retry_seconds`, `error` |
| `broker-refused` | warn | the broker answered and refused the device, which then counts as not enrolled; the agent keeps trying and checks its seed for a new token every 10 s | `broker`, `reason_code` (the CONNACK's, such as 135 Not authorized), `retry_seconds` |
| `broker-unknown` | warn | enrolled, but the approval named no broker | `did` |

### Renewing the certificate

The agent renews its own certificate over the broker connection, without a
new enrollment ([enrollment.md](enrollment.md#renewing-a-certificate)). It
renews when fewer than 30 days are left (it checks at each connection and
hourly), or at once when the fleet service sends `{"renew": true}`. It makes
a new key, gets a certificate from the fleet service, reconnects with the
new files, and keeps them only once the broker admits it; from then on it
trusts exactly the CAs of the answer
([ADR 23](adr/23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)).
Whatever fails, it goes back to the key and certificate it had and tries
again with its back-off: a device is never left offline with a certificate
the broker would admit.

A device whose certificate expired, or whose CA the broker no longer
trusts, cannot renew. Only a new token in its seed, after the operator
deleted the device, brings it back
([enrollment.md](enrollment.md#replacing-the-ca)).

| Event | Level | When | Fields |
|---|---|---|---|
| `renewal-requested` | info | the request was sent | `did` |
| `certificate-renewed` | info | connected with the new certificate, which is kept | `did`, `not_after` |
| `renewal-failed` | warn | a renewal ended without a new certificate | `did`, `reason` (`no-answer`, `status-<CODE>`, `invalid-answer`, `wrong-certificate`, `broker-refused`, `broker-unreachable-with-new`, `connection-given-up`, `not-kept`, `no-key`), `retry_seconds` |
| `certificate-unreadable`, `renewal-not-kept` | warn, error | the certificate cannot be read; the new files could not be renamed into place | `reason` |

### The inventory

The inventory is what the device tells the fleet service about itself. The
fleet service keeps the last one and shows it as the device's `actual`
([api.md](api.md#devices); `fleetctl device show <did>`).

```json
{"did": "0123456789abcdef0123456789abcdef",
 "sent_at": "2026-12-11T09:40:00.123456Z",
 "desired_change": 7,
 "update_mode": "automatic",
 "os": {"booted": {"image": "ghcr.io/ns/demo-a-os:2", "digest": "sha256:22…", "version": "2.0"}, "staged": null, "rollback": null},
 "os_update": {"state": "updated", "digest": "sha256:22…", "reason": null, "failed_checks": []},
 "qm": "running",
 "signals": {"state": "known", "values": {"safe-to-update": "true"}},
 "apps": [{"name": "clock", "class": "independent", "revision": "sha256:5c…",
           "image_digest": "sha256:aa…", "image_revision": "1f0e9d2", "config_digest": "sha256:9d…",
           "unit_state": "active", "health": "healthy",
           "update": {"state": "updated", "reason": null, "revision": "sha256:5c…", "failed_revision": null}}],
 "changes": [{"id": "app-clock-7a1b2c3d4e5f", "kind": "app", "target": "clock",
              "summary": "restart clock for revision 7a1b2c3d4e5f",
              "state": "awaiting-approval", "reason": "device-not-safe",
              "operator": "approved", "device": "not-safe"}],
 "features": [{"name": "clock-ondemand", "state": "staged", "reason": null,
               "signal": "accessory=connected", "revision": "sha256:3e…",
               "update": {"state": "updated", "reason": null, "revision": "sha256:3e…", "failed_revision": null},
               "unit_state": "inactive", "health": "none"}],
 "metrics": {"qm": {"state": "active", "interval_seconds": 5, "reason": null},
             "host": {"state": "active"}}}
```

| Key | Content |
|---|---|
| `desired_change`, `update_mode` | of the desired state last taken in (`0` and `automatic` before the first). An inventory names change N only once its apps, OS update and metrics reflect N, so a wait for a change can trust it. |
| `os`, `os_update` | the host's OS images, and the OS update ([The OS update](#the-os-update), [The OS image](#the-os-image)) |
| `qm` | `running`, `stopped`, `absent` (an image without QM) or `unknown` |
| `signals` | `{"state":"known","values":{…}}`, or `unknown` with reason `device-state-unavailable` |
| `apps`, `features` | [The apps](#the-apps), [Features](#features) |
| `changes` | what is held in update mode `safe` ([Approvals](#approvals)); also an entry of kind `desired-state`, `failed`, `invalid-desired-state` while the last answer could not be taken in |
| `metrics` | where QM's and the host's collections stand ([Metrics](#metrics), [The host's metrics](#the-hosts-metrics)); never a metric's value. The metrics waits of `fleetctl` and the MCP tools read it ([cli.md](cli.md#metrics), [mcp.md](mcp.md#waiting-for-metrics)). |

While the host agent is silent, `os`, `signals` and `metrics.host` are
`{"state":"unknown","reason":"host-agent-unreachable"}` and `qm` is
`unknown`: the agent never reports stale host data.

An inventory is sent when a connection begins, within 5 s of any change,
and every 60 s otherwise; nothing is queued while offline. The agent logs
`inventory-sent` (with `why`: `connected`, `changed`, `interval`) and
`inventory-not-sent` (retried after 5 s).

### The desired state

The desired state is what the fleet service worked out for the device: a
release (OS image and apps), features, an update mode, approvals and a
metrics setting ([desired-state.md](desired-state.md)). The agent asks for
it when a connection begins, when the fleet service nudges it (`fleetctl
device update <did> --now`), and every 900 s
([desired-state.md](desired-state.md#delivering-it-to-the-device)). It
answers a nudge at once, which is how the fleet service knows the device
heard it.

An answer is taken in whole or not at all. A valid one is applied and
stored in `desired.json`; an agent that starts applies that file until the
fleet service answers, so a device keeps working offline. Anything else
changes nothing and is logged as `invalid-desired-state`.

| Event | Level | When | Fields |
|---|---|---|---|
| `nudged` | info | a nudge arrived | `did` |
| `desired-state-taken` | info | an answer was taken in | `did`, `why` (`connected`, `nudge`, `interval`), `change`, `update_mode` |
| `invalid-desired-state` | warn | an answer was not a valid desired state | `did`, `why`, `reason` |
| `desired-state-unavailable` | warn | the request failed, was refused (`status-<name>`) or got no answer in 5 s (`no-answer`); the next nudge, connection or interval tries again | `did`, `why`, `reason` |
| `desired-state-not-kept`, `nudge-not-acknowledged`, `message-dropped` | warn | `desired.json` could not be written; a nudge could not be answered; an unexpected message arrived | `did`, `reason` |

### The OS image

Every 2 s the agent compares the desired state's `os_image` with the
host's status and sends the host agent at most one request:

| When the host… | Request |
|---|---|
| has neither booted nor queued the image | stage |
| has the image as its rollback image | roll back |
| tells the image as `ready-to-activate` | activate, in update mode `automatic`; in `safe` only once approved or forced ([Approvals](#approvals)) |
| has another image queued, while the desired state names the booted image or none | drop |
| is staging or activating, has left this image (`rolled_back_digest`), or cannot read its OS images | none |

A reference not pinned by digest never reaches the host agent: it is
reported as `failed`, `not-pinned`. A refusal is reported as `failed` with
the refusal's message ([Refusals](#the-os-update)). A refused activate is
sent again later; after a refused stage or roll back, or a failed image, the
agent waits for a new desired state. An activation by force shows as
`"forced": true` in `os_update`, also after the reboot.

An `os_image` under the desired state's `registry_host` is staged with a
credential of the registry front
([Pulling through the registry front](#pulling-through-the-registry-front)):
the agent gets it before it asks for the stage and sends it with the
request. A front that refuses the device makes the update `failed`,
`registry-<error>`, and no stage is asked for. While the credential
endpoint gives none, the update is `staging` and the endpoint is asked
again at most every 10 s. After a stage that ended `failed`, `pull-failed`,
the credential is forgotten, so that the next stage asks for a new one.

The agent logs `os-stage`, `os-roll-back`, `os-activate` and `os-drop` when
it sends a request, `os-request-refused` and `os-request-unanswered` when
one fails, and `os-update` when the reported state changes.

### The apps

An app is a container image plus config files, brought to the `revision`
the desired state names ([desired-state.md](desired-state.md)):

| Class | What it is | How the agent runs it |
|---|---|---|
| `platform-bound` | baked into the OS image, with its own unit | never pulled; config files are added through the drop-in `<units-dir>/<name>.container.d/10-fleet.conf`; the baked unit is never changed |
| `independent` | installed by the fleet | pulls the image and writes the quadlet unit `<units-dir>/<name>.container` |
| `feature-on-demand` | started by a signal | as an independent app, see [Features](#features) |

The agent runs QM's own `podman` and `systemctl` from inside its container
([ADR 16](adr/16-apply-app-revisions-with-qms-own-programs-and-report-them-from-the-inventory.md),
[ADR 19](adr/19-show-the-app-agent-qms-podman-and-systemd-and-signal-the-container.md)).
It works on a thread of its own, so nudges are answered while an app
updates, and handles each app on its own. It changes only units it wrote:
an app whose unit someone else wrote is `failed`, `unit-not-ours`.

**How an app update proceeds:**

1. **Hold.** An app whose `min_os_version` is above the booted OS image's
   `version` is `blocked`, `os-too-old` (or `os-version-unknown`). It is
   applied once the booted version is high enough.
2. **Stage.** An independent app's image is pulled if QM lacks it (3
   attempts, then `failed`, `pull-failed`). The config files are written
   beside the running revision's. A name, path or image that cannot go
   into a unit is `failed`, `stage-failed`.
3. **Activate.** The config files and the unit are put in place. A changed
   unit means a daemon-reload and a restart. A change of config content
   alone follows the app's activation mode: `restart` restarts it,
   `reload` sends the container SIGHUP, `none` does nothing. In update mode
   `safe`, anything that restarts the app waits for approval.
4. **Check.** The app has 120 s to be active and pass `podman healthcheck
   run` (no health check counts as passing). It is `activating` meanwhile.
5. **Return.** An app that is not healthy in time gets its previous
   revision back, in either update mode: `rolled-back`,
   `health-check-failed`. When that fails too, or there is none, a
   platform-bound app falls back to what the OS image holds and an
   independent app is stopped: `failed`, `health-check-failed`. A failed
   revision is not tried again until the desired state names another.

```mermaid
stateDiagram-v2
    state "blocked" as blocked
    state "staging" as staging
    state "awaiting-approval" as awaiting
    state "denied" as denied
    state "activating" as activating
    state "updated" as updated
    state "rolled-back" as rolledback
    state "failed" as failed
    [*] --> blocked: min_os_version not met
    blocked --> staging: booted OS new enough
    [*] --> staging: new revision
    staging --> failed: pull-failed, stage-failed, unit-not-ours
    staging --> awaiting: mode safe, and the change restarts the app
    awaiting --> denied: operator denies
    denied --> awaiting: operator approves later
    awaiting --> activating: both approvals, force, or mode automatic
    staging --> activating: mode automatic, or nothing to restart
    activating --> updated: active and healthy in time
    activating --> rolledback: previous revision healthy again
    activating --> failed: health-check-failed, activation-failed
```

**The same revision with another image reference.** The revision is a
fingerprint of the image as the release names it, so the desired state can
name a revision the agent holds with another reference: after the fleet
service is given a registry front, or loses it. The agent then keeps what
it holds, for the running revision, a staged one and the one before: it
pulls nothing, restarts nothing, and its state and the unit keep the
reference they have. A unit that is lost is written again with that
reference.

The agent keeps the running revision and the one before, and deletes older
images and config. An independent app that leaves the desired state is
stopped and its unit, config, images and volume `<name>-data` deleted; a
platform-bound app that leaves loses its drop-in and runs from its baked
unit. A desired state without apps removes every installed app; a device
with no desired state removes nothing. In update mode `safe`, removing a
running app is held like a restart
([ADR 17](adr/17-hold-a-removal-that-stops-or-restarts-an-app-in-safe-mode.md)).

**After a restart of the device.** QM's `/etc` is not kept: only what the
OS image holds there comes back, so the units and drop-ins the agent wrote
are gone. The agent keeps everything else under `/var`: the apps' state,
their config files and images, and the last desired state. Its first
reconcile, from that desired state and without the fleet service, finds an
app or feature whose revision runs and whose unit or drop-in is missing,
writes the file again, runs `daemon-reload`, and starts it as it ran: an
app or a feature without a signal with `restart` and the health check, in
update mode `safe` too, without an approval; a feature with a signal is
put in place, and its signal starts it. A unit that is there with another
content is left as it is. Until then such an app does not run, and an app
of the OS image runs with its baked config
([ADR 35](adr/35-put-back-the-units-qm-loses-when-the-device-restarts.md)).

Limitations today: QM's containers share one network, so two apps cannot
listen on one port.

**In the inventory**, an `apps` entry has the app's `name` and `class`; its
running `revision` (`baked` for a platform-bound app the fleet gave none,
null for an independent app that does not run); `image_digest` and
`image_revision` (the label `org.opencontainers.image.revision`) of its
image; its `config_digest`; `unit_state` as `systemctl is-active` prints it
(`unknown` when unreadable); `health` (`healthy`, `unhealthy` or `none`);
and `update`, null or `{"state", "reason", "revision", "failed_revision"}`,
plus `"forced": true` when forced. Units in the units directory that the
agent did not write and no desired state names are listed as platform-bound
apps at revision `baked`.

| Event | Level | When | Fields |
|---|---|---|---|
| `app-update` | info | an app's update ended, in whatever state | `app`, `revision`, `state`, `reason` |
| `app-removed` | info | an app that left the desired state was removed | `app`, `class` |
| `unit-lost` | info | the unit or drop-in of an app or feature that runs is missing, and is put back | `app`, `revision`, `unit` |
| `app-not-healthy` | warn | an app was not healthy in time | `app`, `seconds` |
| `app-call-failed`, `app-call-timed-out` | warn | a `podman` or `systemctl` call failed, or was killed at its limit (1800 s per pull) | `program`, `args` |
| `app-not-staged`, `app-not-activated`, `app-not-restored` | warn | a revision could not be staged, activated or put back | `app`, `revision`, `reason` |
| `apps-not-reconciled`, `apps-not-listed`, `features-not-listed` | error | a reconcile or an inventory listing ended abnormally | `reason` |

### Pulling through the registry front

A desired state from a fleet service that names a registry front carries
`registry_host` and `registry_credential_url`
([registry.md](registry.md#how-devices-use-it)). An image whose reference
begins with `registry_host` and a `/` is pulled with a credential; any
other image, and every image of a desired state without the two fields, is
pulled as before, with no request and no auth file.

**The credential.** The agent sends `POST <registry_credential_url>/credential`
with its device certificate, trusting the fleet's CA (`ca.crt`, and
`ca.crt.next` during a CA replacement), and waits at most 30 s. It keeps
the answer in memory, never on disk, and uses it for every pull until less
than an hour of it is left; then it asks again. Pulls that need one at the
same time share one request.

| The endpoint… | An app or feature update | The OS update |
|---|---|---|
| answers with a credential | goes on | goes on |
| refuses the device (401 with `error`) | `failed`, `registry-<error>`: `registry-not-enrolled`, `registry-expired`, `registry-untrusted`, `registry-no-certificate`; nothing is pulled | the same reason; no stage is asked for |
| gives none (unreachable, 503, any other answer) | a failed pull attempt: 3 attempts, then `failed`, `pull-failed` | stays `staging`, also for an image whose earlier stage failed; asked again at most every 10 s |

The agent logs `registry-credential-not-given` (warn) with `reason` when it
is given none. No log line holds a credential.

**The pull.** The agent writes
`{"auths": {"<registry_host>": {"auth": "<base64 of username:password>"}}}`
to `auth.json` in its runtime directory, mode 0600, and runs `podman pull
<image>` with `REGISTRY_AUTH_FILE` naming the file: the arguments are those
of a pull without a credential. The file is deleted when the pull ends. A
pull that fails makes the agent forget the credential, so that the next
attempt is preceded by a new request; one that succeeds leaves it kept. The
agent removes the auth file when it is stopped during a pull, and one it
finds in the runtime directory when it starts.

### Features

A feature is an app of class `feature-on-demand` that runs only while one
of the device's signals is on, for example an accessory's app that runs
while `accessory=connected`. The desired state lists the features the
device is entitled to ([desired-state.md](desired-state.md#features)); the
agent knows no feature or signal by name
([ADR 22](adr/22-install-features-through-the-app-reconciler-and-the-fleets-work-out.md)).

The agent installs a feature like an independent app, after the apps:

| The feature | The agent | State |
|---|---|---|
| names no signal | installs and starts it, and checks its health | `active` |
| names a signal, and is pre-staged, entitled or installed | installs it without starting it | `staged` |
| names a signal, and is neither | waits for its signal | not listed |

A signal is on while the device-state service holds the name with exactly
that value. When it turns on, the agent starts a `staged` feature
(`active`), with no broker connection needed. When it turns off, the agent
stops it, and it stays installed (`staged`). Neither needs an approval: the
device asked. While signals are unknown, nothing is switched. A feature's
unit is not started at boot; the agent starts it when its signal is on.

When the signal turns on for a feature the device does not have, the agent
asks the fleet service for it. If it is in the device's desired state the
answer is `granted` and the agent installs and starts it; otherwise nothing
is pulled and the feature is listed as `not-entitled` while the signal
stays on. Without a connection it is `pending`, `offline`, and asked for
again.

A feature that leaves the desired state is removed like an app. In update
mode `safe`, stopping an `active` one is held as the change
`feature-<name>-stop` ([Approvals](#approvals)).

A `features` entry has `name`, `state` (`active`, `staged`, `pending`,
`not-entitled` or `failed`), `reason` (for `pending`: `installing`,
`offline`, `os-too-old`, `os-version-unknown`; for `failed`, as for an app),
`signal`, `revision`, and, while installed, `update`, `unit_state` and
`health` as for an app.

```sh
fleetctl release create release.json        # an app {"name": "clock-ondemand", "class": "feature-on-demand", "signal": "accessory=connected", ...}
fleetctl entitlement grant <did> clock-ondemand
device-state set accessory=connected        # on the device: the feature starts
device-state set accessory=disconnected     # the feature stops and stays installed
fleetctl entitlement revoke <did> clock-ondemand
```

### Metrics

The app agent records QM's resource metrics (the host's, on an image without
QM) with Performance Co-Pilot (PCP)
while the desired state's `metrics` is on (for example `fleetctl fleet
metrics enable <fleet> --interval 5`, [cli.md](cli.md#metrics)) and stops
when it is off. The recording stays on the device; nothing sends it
anywhere. It runs beside the apps: it restarts no app, is never held in
update mode `safe`, and plays no part in health checks
([ADR 27](adr/27-switch-the-collection-of-metrics-beside-the-apps-and-ask-systemd-whether-the-logger-is-there.md)).

The image ships QM's PCP stopped. With each desired state, the agent writes
the logger's configuration and starts `pmcd.service` and
`pmlogger.service`, restarts the logger for a new interval, or stops both
when `metrics` is off; it logs `metrics-started` or `metrics-stopped`.
Every `<n>` seconds (1 to 10) QM records, for QM as a whole and for each of
its units:

| Metric | What |
|---|---|
| `cgroup.cpu.stat`, `cgroup.cpu.stat.usage` | CPU time |
| `cgroup.memory.current` | memory |
| `cgroup.io.stat.rbytes`, `cgroup.io.stat.wbytes` | bytes read from and written to disk |
| `network.interface.in.bytes`, `network.interface.out.bytes` | bytes per network interface QM sees |

**Where the recording is.** PCP archives in QM's
`/var/log/pcp/pmlogger/fleet` (on the host,
`/var/qm/log/pcp/pmlogger/fleet`), outside the OS image, so they survive
reboots, OS updates and rollbacks. Each archive is a set of files named
after the minute it began (`20261211.09.40.meta`, `.index`, `.0`, …). Read
one with PCP's tools, for example `qmc exec -- pmdumplog -z -a <archive>`.

**Limits.** Every 30 s the agent deletes archives older than 24 h, then the
oldest until the rest take less than 50 MB (minus 10 MB of headroom), never
the one being written; at 5 MB it tells the logger to begin a new archive.
When less than 20 MB is free, the recording gives way to the apps: the
agent stops `pmlogger.service` and reports `failed`, `storage-full`, and
the first desired state that finds enough space starts it again. The
limits are the `--metrics-*` options
([ADR 28](adr/28-keep-the-metrics-recording-within-its-limits-in-the-app-agent-and-convert-it-uninterpolated.md)).

#### Converting a recording to OpenTelemetry

Log in to the device and convert an archive in QM by its base name:

```sh
qmc exec -- fleet-pcp2opentelemetry -a /var/log/pcp/pmlogger/fleet/<base> -r cgroup network > recording.json
```

It prints one OTLP JSON metrics object per record, one per line: each
metric with its name and unit, each data point with the sample's raw value
(`-r`: counters as monotonic sums, instant metrics as gauges) and its time,
the control group as the attribute `instname`, and the resource attribute
`partition` `qm`. It takes the exporter's options and metric names; `-S`
and `-T` narrow the time. Do not pass `-F`, which runs the objects
together. Use this wrapper, not `pcp2opentelemetry` itself: the exporter
replays an archive on its own time grid with interpolated values, which
are not the recorded samples ([errata](errata/18_metrics_recordings.md)).

```json
{"resourceMetrics": [{"resource": {"attributes": [{"key": "hostname","value": {"stringValue": "qm"}},{"key": "partition","value": {"stringValue": "qm"}}, …]},"scopeMetrics": [{"scope": {"name": "performance-co-pilot","version": "7.2.3"},"metrics": [{"name": "cgroup.memory.current","unit": "By","gauge": {"dataPoints": [{"asInt": 270368768,"timeUnixNano": "1797190166833422080","attributes": [{"key": "instname","value": {"stringValue": "/"}}, …]}]}}]}]}]}
```

#### Where the collection stands

The inventory's `metrics.qm`:

| `state` | `interval_seconds` | `reason` | When |
|---|---|---|---|
| `active` | the interval | null | the logger runs at the desired interval |
| `inactive` | null | null | `metrics` is off and nothing runs |
| `failed` | null | `metrics-start-failed` | the start failed, or the logger was not active 60 s later; tried again at the next desired state |
| `failed` | null | `metrics-unavailable` | the OS image's QM has no PCP; not tried again until another OS image is booted |
| `failed` | null | `storage-full` | too little free space |
| `failed` | null | `metrics-stop-failed` | the stop failed; tried again at the next desired state |

While a start is in progress, the inventory keeps naming the change before,
so a wait for the new change ends only once the logger runs. Events:
`metrics-started`, `metrics-stopped`, `metrics-pruned` (with `archives` and
`why`: `age` or `size`), `metrics-rolled`, and, at warn or error,
`metrics-failed` (with `reason` and the program's `output`),
`metrics-prune-failed`, `metrics-roll-failed`, `metrics-look-failed` and
`metrics-not-switched`.

### Approvals

In update mode `safe` the agent holds back every disruptive change until
both the operator and the device approve it
([ADR 21](adr/21-hold-disruptive-changes-on-the-devices-word-and-the-operators-stored-decision.md)):
an app's restart for a new revision, the removal of a running app, the
stop of a running feature, and the reboot into a staged OS image.

- **The operator's approval**: the desired state carries `approved` for the
  change's id (`fleetctl approval approve <did> <change>`,
  [cli.md](cli.md#approvals), [api.md](api.md#approvals)).
- **The device's approval**: the signal `safe-to-update` is exactly `true`
  (`device-state set safe-to-update=true`). `false`, `TRUE` or `1` are not
  safe. While signals are unknown or the signal was never set, the change
  waits, whatever the operator approved.

With both approvals, an app's change is activated within one reconcile and
an OS reboot within 10 s. Update mode `automatic`, a change that restarts
nothing, and the return after a failed health or boot check need no
approval. A denied change stays staged, in `denied`, until a later desired
state approves it or no longer names it. Another revision or image is a new
change, with no decision.

An entry of the inventory's `changes`:

| Key | Content |
|---|---|
| `id` | `app-<name>-<12 hex of the revision>`, `app-<name>-removal`, `feature-<name>-stop`, or `os-<12 hex of the digest>` |
| `kind`, `target` | `app` and the app, `feature` and the feature, or `os` and `os` |
| `summary` | `restart <app> for revision <12 hex>`, `remove <app>`, `stop <feature>`, or `reboot into <12 hex>` |
| `state` | `awaiting-approval` or `denied` |
| `reason` | `device-state-unavailable`, else `device-not-safe`, else `operator-approval-missing`; `operator-denied` for a denied change |
| `operator`, `device` | `approved`, `denied` or `none`; `approved`, `not-safe` or `unavailable` |

**Force.** A desired state with `"force": true` (`fleetctl device update
<did> --now --force`, [api.md](api.md#forcing)) activates every change
held in `awaiting-approval`, and every disruptive change of that desired
state staged later, without either approval. A `denied` change stays
denied. What force activated is marked `"forced": true` in the app's
`update` or in `os_update`.

## The host's metrics

An image built with `HOST_METRICS=on` ([The device image](#the-device-image))
records the host's resource metrics with PCP from boot, every 10 s. Nothing
switches it: not the host agent, the fleet service or the desired state;
only another OS image changes it. An image built without the option has no
PCP on the host.

| Metric | What |
|---|---|
| `kernel.all.cpu`, `mem.util`, `disk.all` | the host's CPU time, memory and disk |
| `network.interface.in.bytes`, `network.interface.out.bytes` | bytes per network interface, QM's `qm-veth` among them |
| `cgroup.cpu.stat.usage`, `cgroup.memory.current` | CPU time and memory of `host-agent.service`, `qm.service` and QM's groups below it |

The archives are in the host's `/var/log/pcp/pmlogger/fleet` and survive
reboots and OS updates. The first archive of a boot is named by the clock
the image was built with, until chrony sets the time
([ADR 29](adr/29-build-the-host-metrics-image-from-a-manifest-devkit-writes.md)).
`metrics-keeper.service` keeps them within 24 h and 50 MB, by the app
agent's rules without the free-space check:

```sh
metrics-keeper [--dir <path>] [--look-seconds <n>] [--max-megabytes <n>]
               [--max-age-seconds <n>] [--systemctl <program>]
```

Its defaults are `/var/log/pcp/pmlogger/fleet`, 30 s, 50 MB and 86400 s. It
logs `started`, `stopped` and the app agent's `metrics-pruned`,
`metrics-rolled` and failure events.

Convert the host's recording as QM's, but on the host (`partition` is
`host`); add `kernel.all.cpu mem.util disk.all` to convert those too:

```sh
fleet-pcp2opentelemetry -a /var/log/pcp/pmlogger/fleet/<base> -r cgroup network > recording.json
```

The inventory's `metrics.host` is `{"state": "active"}` while the host's
logger runs, else `{"state": "inactive"}`, or `unknown` while the host agent
is silent. A logger that does not run costs the device nothing: no unit
needs it, and no check after an OS update looks at it.

## The device image

```sh
make image DEVICE_TYPE=demo-a                   # writes images/demo-a-<arch>.qcow2
make image DEVICE_TYPE=demo-a HOST_METRICS=on   # the same, with the host recording metrics from boot
```

`make image` builds the device image of one device type on your machine: a
minimal AutoSD bootc image for QEMU with a QM partition, as a QCOW2 disk
for your machine's architecture (`aarch64` or `x86_64`). The disk's path is
the last line of stdout; the build's output goes to stderr. A failed build
leaves no disk
([ADR 32](adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)).

It needs rootful Podman and nothing else: `automotive-image-builder` runs
in its own privileged container. On macOS run a rootful Podman machine
(`podman machine set --rootful`, `podman machine start`). The builder does
not run inside a container; in a DevSpace, use `make device-image`
([devspace-build.md](devspace-build.md)).

| Variable | Default | What |
|---|---|---|
| `DEVICE_TYPE` | required | the device type; must also be valid in an image name ([ADR 11](adr/11-build-only-device-types-that-are-image-names.md)) |
| `HOST_METRICS` | `off` | `on` builds `device/manifests/device-host-metrics.aib.yml` instead of `device/manifests/device.aib.yml` |
| `HOST_PROGRAMS_IMAGE` | `ghcr.io/rhadp/host-programs:latest` | where the host's programs are copied from |
| `PULL` | `newer` | `never` uses the `HOST_PROGRAMS_IMAGE` in Podman's storage, such as one built from `containers/host-programs/Containerfile` |
| `QM` | `on` | `off` builds `device/manifests/device-noqm.aib.yml`, the image without QM ([An image without QM](#an-image-without-qm)) |
| `SELINUX` | `enforcing` | SELinux's mode on the device; `permissive` logs what the policy would deny and denies nothing |
| `FLEET_RPMS` | `pull` | `build` builds the repository of the device's own RPMs from this working tree (`containers/fleet-rpms`) instead of taking `FLEET_RPMS_IMAGE` |
| `FLEET_RPMS_IMAGE` | `ghcr.io/rhadp/fleet-rpms:latest` | the RPM repository in an image that `fleet-selinux` is installed from |
| `AIB_IMAGE`, `DISTRO` | `quay.io/centos-sig-automotive/automotive-image-builder:1.3.8`, `autosd` | the image builder and distro |

The app agent comes from `ghcr.io/rhadp/app-agent:latest`, and the package
`fleet-selinux` from the RPM repository in `ghcr.io/rhadp/fleet-rpms:latest`,
which the Makefile copies out to `device/build/rpms` and gives the image
builder. GitHub Actions builds these images from `containers/` on `main`
([ADR 31](adr/31-build-the-container-images-in-github-actions-from-containers.md)).
`make image` and `make device-image` share one pinned builder, because
bootc cannot switch a device between images with different boot layouts
([ADR 33](adr/33-build-every-device-image-with-one-pinned-image-builder.md)).
The two manifests are full copies of each other apart from the host's PCP:
change one, change both.

**What the image holds:**

| Where | What |
|---|---|
| host | `device-state.service` and `host-agent.service`; `/usr/lib/fleet/device-type` and `/usr/lib/fleet/host-metrics` |
| host | `fleet-device-id.service`, which prints `fleet-device did=<machine id>` to the console at every boot |
| host | `fleet-seed.service`, which copies the seed to `/var/lib/fleet/seed` once ([Devices in QEMU](#devices-in-qemu)) |
| host | `fleet-selinux` and `fleet-selinux-qm`, the fleet's SELinux policy modules (`device/selinux/fleet.cil`, `fleet-qm.cil`) |
| host | `sshd` with root login, and `chronyd` (without the time, the device trusts no certificate) |
| host, with `HOST_METRICS=on` | PCP, `metrics-keeper.service` and `fleet-pcp2opentelemetry` |
| QM | the app agent's container `localhost/fleet-app-agent`, run by the quadlet `app-agent.container`, which mounts QM's `/etc/resolv.conf` instead of letting Podman copy it: at boot the container can start before the host has written the file into QM, and a copy taken then stays empty |
| QM | PCP, stopped, and `fleet-pcp2opentelemetry` |
| QM | of the host's files, only `/run/hostlink` and the seed (read-only at `/etc/fleet/seed`) |

The image carries no workload: QM runs only the app agent until a release
gives the device apps. It ships no `/etc/machine-id`, so each copy of the
disk gets its own at first boot, and that is the device's DID. The bootc
image stays in Podman's storage as `localhost/fleet-device-<type>:latest`,
labelled `device.type=<type>`. SELinux is enforcing unless
`SELINUX=permissive`. QM's policy would deny the app agent the host agent's
socket and QM the seed; the fleet's policy module gives them types of
their own, `fleet_hostlink_t` for `/run/hostlink` and `fleet_seed_t` for
`/var/lib/fleet/seed`, and lets QM's domain `qm_t` reach them and connect
to the host agent. The policy cannot be changed on a running device
(`secure_mode_policyload` is on): the module is built into the image's
policy by the package's install
([ADR 38](adr/38-make-qm-images-enforcing-with-a-policy-module-of-the-fleet.md)).

| Refusal | stderr |
|---|---|
| `DEVICE_TYPE` not given | `DEVICE_TYPE is not set: ...` |
| `DEVICE_TYPE` cannot be part of an image name (over 63 characters, or not `a-z0-9` parts joined by `.`, `_`, `__` or `-`) | `DEVICE_TYPE "<type>" cannot be part of the name of a container image: ...` |
| `HOST_METRICS` is not `on` or `off` | `HOST_METRICS is "<value>": it is on or off` |
| `QM` is not `on` or `off` | `QM is "<value>": it is on or off` |
| `HOST_METRICS=on` with `QM=off` | `HOST_METRICS=on with QM=off: an image without QM has one Performance Co-Pilot, the app agent's` |
| `SELINUX` is not `enforcing` or `permissive` | `SELINUX is "<value>": it is enforcing or permissive` |
| `FLEET_RPMS` is not `pull` or `build` | `FLEET_RPMS is "<value>": it is pull or build` |
| the image of `FLEET_RPMS_IMAGE` (or the one built) holds no `repodata/repomd.xml` | `<image> holds no RPM repository` |
| `podman` is not on `PATH` | `podman is not on PATH: ...` |
| `HOST_PROGRAMS_IMAGE` cannot be pulled, or is missing with `PULL=never` | what Podman printed |
| Podman is rootless, or its machine is not running | `Podman is rootless: the image builder needs rootful Podman (podman machine set --rootful)` |
| run inside a container | `This script is not to be run from within a container` |
| a build step fails | the builder's output |

`device/bin/auto-image-builder.sh` and `device/bin/air` are copied unchanged
from
[github.com/rhadp-examples/autosd-example](https://github.com/rhadp-examples/autosd-example)
at commit 77bc8fd.

### An image without QM

```sh
make image DEVICE_TYPE=example-noqm QM=off
```

`QM=off` builds `device/manifests/device-noqm.aib.yml`: the same host, with
no QM partition. What QM holds on the other images, the host holds here:

| Where | What |
|---|---|
| host | the app agent's container `localhost/fleet-app-agent`, run by the host's Podman from the quadlet `app-agent-host.container`, in the SELinux domain `fleet_app_agent_t` |
| host | PCP, stopped, which the app agent starts and stops as QM's ([Metrics](#metrics)); its metrics are labelled `partition` `host` |
| host | `/usr/lib/fleet/qm` with `off`, and `/usr/lib/fleet/host-metrics` with `off` |

Everything else works as on an image with QM. The apps are the host's
quadlet units and containers; the host agent reports `qm` as `absent` and
its check after an OS update's reboot leaves QM out
([ADR 37](adr/37-tell-qm-absent-on-an-image-the-qm-file-says-has-none.md)).
The app agent's recording is reported where QM's is, as `metrics.qm`; it is
the only one, and `metrics.host` stays `inactive`. Since there is one PCP,
`HOST_METRICS=on` is refused with `QM=off`. A no-QM device is a device type
of its own: its OS images do not mix with those of a type with QM.

Two things the build does differently for it
([ADR 39](adr/39-build-an-image-without-qm-whose-host-runs-the-app-agent.md)):

- The image builder turns a bootc image's host quadlets into units once,
  while it builds, and masks Podman's generator. The apps' units the app
  agent writes would never become services, so `QM=off` passes
  `--define pregenerate_quadlets=false`: the generator runs at every boot
  and every `daemon-reload`, as QM's does.
- The app agent runs in a container domain of the fleet's own,
  `fleet_app_agent_t` (`device/selinux/fleet.cil`), at level `s0`. It may
  reach the host agent's socket, the seed, its state in `/var/lib/app-agent`
  (type `fleet_app_agent_var_t`, which the apps' containers may read: their
  config files are there), Podman's and systemd's sockets,
  `/etc/containers/systemd` and the recording's directory, and start, stop
  and ask about units; the image installs `fleet-selinux` without
  `fleet-selinux-qm`. The image has no audit daemon: denials are in the
  journal (`journalctl | grep 'avc:  denied'`), and systemd's own refusals
  only in the error of the call, such as `Access denied` from `systemctl`.

The host's `/etc` does not keep what the app agent writes there over a
restart of the device either: the agent puts the apps' units back, as in QM
([The apps](#the-apps)).

## The images a release names

A release names an OS image by repository and digest. Build one and push it
with the cluster's build service:

```sh
make device-image DEVICE_TYPE=demo-a TAG=1   # REGISTRY=ghcr.io, NAMESPACE=rhadp-examples unless set; HOST_METRICS=on|off
```

It builds the same manifest as `make image` with `caib`, for your machine's
architecture, and pushes the bootc image as `<registry>/<ns>/<type>-os:<tag>`
and its disk as `<registry>/<ns>/<type>-os-disk:<tag>` (`TAG` defaults to
the short commit id). It then labels the OS image `device.type=<type>`,
`org.opencontainers.image.version=<tag>` and `version=<tag>`, pushes it
again, and prints one JSON object on stdout:

```json
{"device_type": "demo-a", "os_image": {"repository": "ghcr.io/<ns>/demo-a-os", "digest": "sha256:<64 hex>"}, "disk": "ghcr.io/<ns>/demo-a-os-disk:1"}
```

Use `os_image.repository` as the device type's `os_image_repository` and
`os_image.digest` as the release's `os_image_digest` ([cli.md](cli.md)). The
host agent stages the image only if `device.type` matches, and reports the
booted version as bootc reports it, from the label
`org.opencontainers.image.version`; apps compare it with their
`min_os_version`. The image builder sets that label to `unversioned`, which
is what a device booted from a `make image` disk reports. The image carries no app. What the command needs and
refuses is in [devspace-build.md](devspace-build.md).

## Devices in QEMU

```sh
ADMIN_EMAIL=you@example.com make cloud-up
make image DEVICE_TYPE=demo-a
FLEETCTL_API_KEY=$(cat .fleetd/admin-token) make vm-run DEVICE_TYPE=demo-a
FLEETCTL_API_KEY=$(cat .fleetd/admin-token) make vm-run DEVICE_TYPE=demo-a VM=2 SSH_PORT=2223   # in another terminal
```

`make vm-run` boots one device from `images/<type>-<arch>.qcow2` in QEMU, in
the foreground: the terminal is the serial console, and Ctrl-A X ends the
device. It needs `qemu-system-<arch>` on `PATH` and, for a first run, the
local fleet service (`make cloud-up`) on port 8443.

At a device's first run it copies the disk to `.vms/<VM>/disk.qcow2` (`VM`
is `1` unless set) and writes a seed beside it: the endpoint
`https://10.0.2.2:8443` (QEMU's address for your machine), the local CA
certificate, and a one-time token made with `fleetctl enrollment token
create` and your credential, which needs `enrollments:write`. Later runs
boot from the same disk and seed. Run more devices side by side, each with
its own `VM` and `SSH_PORT`. `make clean` deletes `.vms/`.

The seed reaches the device as a shared directory on Linux, elsewhere as a
read-only drive labelled `FLEETSEED` (the device waits up to 10 s for it).
`fleet-seed.service` copies it to `/var/lib/fleet/seed` at first boot, and
QM sees it read-only at `/etc/fleet/seed`.

The device then enrolls: approve it with `fleetctl enrollment list --state
pending` and `fleetctl enrollment approve <did>` ([cli.md](cli.md#enrollment)).
Its DID is the machine id that the console shows as `fleet-device did=…` at
every boot.

| Refusal of `make vm-run` | stderr |
|---|---|
| `DEVICE_TYPE` not given | `DEVICE_TYPE is not set: ...` |
| no disk for the device type | `there is no images/<type>-<arch>.qcow2: build it with make image DEVICE_TYPE=<type>` |
| no `qemu-system-<arch>` on `PATH` | `qemu-system-<arch> is not on PATH: ...` |
| no token yet, and no local fleet service state | `there is no <state dir>/ca.crt: start the local fleet service with make cloud-up` |
| no token was made (no `enrollments:write`, or no fleet service) | what `fleetctl` printed, then `fleetctl enrollment token create made no token: the credential needs the permission enrollments:write` |

## Logging in and troubleshooting

The device image is a development image: `root` logs in on the serial
console and over SSH with the password `password`. The manifests hold it as
the hash `auth.root_password`:

```yaml
auth:
  root_password: $6$xoLqEUz0cGGJRx01$H3H/bFm0myJPULNMtbSsOFd/2BnHqHkMD92Sfxd.EKM9hXTWSmELG8cf205l6dktomuTcgKGGtGDgtvHVXSWU.
```

A QEMU device forwards SSH to `SSH_PORT` (`2222` unless set; `air` picks the
next free port when it is taken):

```sh
ssh -p 2222 root@localhost
```

On the device:

| To see | Run |
|---|---|
| the host agent's log, with `program-failed` and bootc's stderr | `journalctl -b -o cat -u host-agent` |
| the log of the boot before, such as one that rolled back | `journalctl -b -1 -o cat -u host-agent` |
| the app agent's log | `qmc exec -- journalctl -b -o cat -u app-agent` |
| the OS images: booted, staged, rollback | `bootc status` |
| the device's signals | `device-state get` |
| the apps in QM | `qmc exec -- podman ps`, `qmc exec -- podman logs <app>`, `qmc exec -- systemctl status <app>` |
| the host's metrics logger | `journalctl -b -o cat -u pmlogger -u pmcd -u metrics-keeper` |

`qmc exec -- <command>` runs a command in QM. Log lines are JSON, so
`grep '"event":"<name>"'` finds an event from the tables above. From the
cloud side, `fleetctl device show <did>` shows the last inventory as
`actual`.

| Symptom | Look for |
|---|---|
| the device never shows up as a pending enrollment | `not-enrolled` or `fleet-service-unreachable` in the app agent's log |
| enrolled, but never online | `broker-unreachable`, `broker-refused` or `broker-unknown` |
| an OS update ends `failed`, `pull-failed` | `program-failed` for `bootc switch` in the host agent's log; its `stderr` says why |
| an update ends `failed`, `registry-…` | the registry front refused the device a credential: `registry-not-enrolled` for a device the fleet does not know, `registry-expired` or `registry-untrusted` for its certificate ([registry.md](registry.md#the-pull-credential)) |
| pulls through the front fail and the agent logs `registry-credential-not-given` | the device does not reach `registry_credential_url`, or the front is not ready; `reason` says which |
| an OS update ends `rolled-back` | `failed_checks` in `os_update`, and `post-boot-check-failed` in the boot before |
| a change stays `awaiting-approval` | the change's `reason` in `changes`: `device-not-safe` means `safe-to-update` is not `true` |
| metrics `failed` | `metrics.qm.reason`, and `metrics-failed` with its `output` |

## Developing the device programs

The device programs are one Cargo workspace: `Cargo.toml` at the root and
one crate per directory under `crates/`. Besides the four programs,
`hostlink` is the link between the agents, `logline` the log format and
`testkit` what the tests share. The example workloads are a workspace of
their own under `examples/` ([examples/README.md](../examples/README.md)).

- `cargo build` builds them; `make build` builds them with `--release` into
  `target/release/`.
- `make check` runs `cargo fmt --all --check`, `cargo clippy --workspace
  --all-targets -- -D warnings` and `cargo test --workspace` beside the Go
  checks ([ADR 25](adr/25-run-the-go-tests-and-the-rust-checks-of-make-check-at-the-same-time.md));
  `make rust-fmt-check`, `make rust-clippy` and `make rust-test` run each
  alone.
- Where Rust comes from rustup, a run with another `HOME` must set
  `RUSTUP_HOME` and `CARGO_HOME`.

To run the programs by hand, point their paths at a scratch directory, and
keep socket paths short (about 100 characters at most):

```sh
make build
mkdir -p /tmp/dev && printf '0123456789abcdef0123456789abcdef\n' > /tmp/dev/machine-id

target/release/device-state serve --socket /tmp/dev/state.sock &
target/release/host-agent --socket /tmp/dev/link.sock \
    --device-state-socket /tmp/dev/state.sock --machine-id-file /tmp/dev/machine-id \
    --device-type-file /tmp/dev/device-type &
target/release/device-state set safe-to-update=true accessory=connected --socket /tmp/dev/state.sock
target/release/app-agent --socket /tmp/dev/link.sock --seed-dir /tmp/dev/seed --state-dir /tmp/dev/state
```

Without a device type in `/tmp/dev/device-type` and a seed in
`/tmp/dev/seed`, the app agent does not enroll.

`go run ./internal/evidencetests <identifier>...` runs tests by identifier
and prints one JSON line each, `{"test": <identifier>, "status": "pass" |
"fail" | "error" | "missing" | "skipped"}`. `cargo:<crate>:<target>:<test>`
is a Rust test (`<target>` is `lib`, `bin` or a file under `tests/`);
anything else is a Go test, `<package>:<Test>[/<subtest>]`.

The checks under `test/e2e` that boot devices (device, apps, features,
metrics, OS image) are unlinked for now: they build only with `-tags
booted`, nothing runs them, and they move to an examples repository
([ADR 32](adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)).
The OpenShift checks there still run with `make e2e-openshift`
([openshift.md](openshift.md)).
