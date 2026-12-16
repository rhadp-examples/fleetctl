# The host link: how the app agent and the host agent talk

The app agent runs in QM, isolated from the host. The host agent runs on the
host and owns the OS image. The host link is the one path between them:
a local socket, a fixed list of requests, and nothing else. Everything the
app agent knows about the host (the device's DID and device type, the OS
images, whether QM runs, the device's signals) comes over this link, and
every OS update goes over it.

Read this page if you troubleshoot a device whose app agent reports the host
as unreachable, if you change either agent, or if you want to know exactly
what QM can ask of the host. What each request does to the OS image is in
[device.md](device.md#the-os-update); this page is about how the request
gets there and back.

## Contents

- [At a glance](#at-a-glance)
- [The socket](#the-socket): where it is and how QM sees it.
- [The protocol](#the-protocol): uProtocol over Zenoh, addresses, payloads
  and refusals.
- [The requests](#the-requests): the six operations.
- [How the app agent uses the link](#how-the-app-agent-uses-the-link): the
  first status, the polling rounds, reconnecting.
- [What the host agent learns from the requests](#what-the-host-agent-learns-from-the-requests):
  the app agent's sign of life and its platform-bound apps.
- [Activate: answer first, then reboot](#activate-answer-first-then-reboot)
- [What the link does not allow](#what-the-link-does-not-allow)
- [Troubleshooting the link](#troubleshooting-the-link)

## At a glance

```mermaid
flowchart LR
    subgraph QM["QM partition"]
        subgraph C["container app-agent"]
            QA["app-agent<br/>uProtocol //qm/2/1<br/>Zenoh client"]
        end
    end
    subgraph Host["Host"]
        HA["host-agent<br/>uProtocol //host/1/1<br/>Zenoh peer, listening"]
        DS["device-state"]
        T["bootc, systemctl, skopeo"]
    end
    S[("/run/hostlink/hostlink.sock")]
    QA -- "requests" --> S
    S --> HA
    HA -- "answers" --> S
    S --> QA
    HA --> DS
    HA --> T
```

- **One socket**, `/run/hostlink/hostlink.sock`, on the host and shown to
  QM. No network address, no discovery.
- **The app agent always asks; the host agent only answers.** The host agent
  never sends anything first, and the app agent listens on nothing.
- **Request and answer**: uProtocol RPC messages carried by Zenoh, with JSON
  payloads.
- **Six requests**: read status, read signals, stage, activate, roll back
  and drop. Any other request is refused.
- **Polling**: the app agent reads the status and the signals every 2 s,
  and sends at most one OS request per round.

## The socket

The socket is `/run/hostlink/hostlink.sock` unless `--socket` or the
variable `HOSTLINK_SOCKET` names another path. Both agents use the same
rule, flag first, then the variable, then the default.

It reaches the app agent through three layers:

| Layer | What makes the directory visible | Unit |
|---|---|---|
| host | systemd creates `/run/hostlink` before the host agent starts (`RuntimeDirectory=hostlink`) | `host-agent.service` |
| QM | QM's container mounts the host's `/run/hostlink` at the same path | `qm-fleet.conf`, a drop-in for QM |
| the app agent's container | QM's Podman mounts QM's `/run/hostlink` at the same path | `app-agent.container` |

`/run/hostlink` is the only directory of the host's `/run` that QM sees.

The **directory** is mounted, not the socket file. The host agent creates
the socket when it starts and removes it, with the `.lock` file Zenoh keeps
beside it, when SIGTERM or SIGINT ends it. A restarted host agent creates a
new socket file. A mount of the old file would still point at the old one;
a mount of the directory shows the new one. For the same reason:

- systemd keeps `/run/hostlink` when the host agent stops
  (`RuntimeDirectoryPreserve=yes`). A directory created anew would not be
  the one QM mounted.
- The host agent starts before QM (`Before=qm.service`), so the directory
  exists when QM mounts it.

## The protocol

The agents speak [uProtocol](https://github.com/eclipse-uprotocol) RPC,
with Zenoh as the transport.

**Zenoh.** Both sessions are configured to use the socket and nothing else:

| | Host agent | App agent |
|---|---|---|
| mode | peer | client |
| listens on | `unixsock-stream/<socket>` | nothing |
| connects to | nothing | `unixsock-stream/<socket>` |
| multicast and gossip scouting | off | off |

With scouting off, neither side can find or be found by a peer that its
configuration does not name. The link is unreachable from the network
and from any other program that does not have access to the socket.

**Addresses.** Each agent is a uProtocol entity with a fixed URI:

| Entity | Authority | Entity id | Version |
|---|---|---|---|
| host agent | `host` | 1 | 1 |
| App agent | `qm` | 2 | 1 |

Each request is sent to a resource of the host agent,
`//host/1/1/<resource id>`, where the resource id names the operation
([The requests](#the-requests)). The host agent registers one listener
for every resource of its own: it answers the six it knows and refuses the
rest.

**Payloads.** Requests and answers carry JSON
(`UPAYLOAD_FORMAT_JSON`), or no payload where a request needs none. A
successful answer is a response message with the JSON answer as payload.

**Refusals.** A refused request comes back as a response whose
communication status is the refusal's code, with a uProtocol `UStatus` as
payload whose message is a short reason, such as `not-pinned` or `busy`.
The host agent keeps the code it chose: `busy`, for example, arrives as
`ABORTED`, not `UNKNOWN`. The codes and reasons are in
[device.md](device.md#the-os-update) (Refusals) and in the table below.

**Time limits.** The app agent waits 5 s for each answer. It waits up to
`--answer-limit-seconds` (5 s) to connect, trying again every 250 ms while
the socket is missing or does not accept the connection: a host agent that
is not listening yet counts as one that has not answered yet.

## The requests

| Resource id | Request | Payload | Answer | Refusals specific to it |
|---|---|---|---|---|
| 1 | read status | none, or `{"platform_apps": [{"name": "<app>", "healthy": true}]}` | the status: `did`, `architecture`, `device_type`, `os`, `qm`, `os_update`, `rolled_back_digest`, `metrics` | none |
| 2 | stage | `{"image": "<repository>@sha256:<64 hex>"}`, and for an image of the registry front also `"credential": {"username": "…", "password": "…"}` | the OS update, usually `staging` | `not-pinned`, `bad-credential`, `rolled-back`, `busy` |
| 3 | activate | `{"digest": "sha256:<64 hex>"}` | the OS update, `activating`; the host reboots after answering | `not-staged`, `bootc-unavailable`, `state-not-written`, `busy` |
| 4 | roll back | none | the OS update to the rollback image, `ready-to-activate` | `no-rollback-image`, `rolled-back`, `bootc-unavailable`, `busy` |
| 5 | read signals | none | `{"signals": {"<name>": "<value>", ...}}` | `device-state-unavailable` (`UNAVAILABLE`) when the device-state service does not answer within 2 s |
| 6 | drop | none | `{"digest": "sha256:..."}` of what was queued for the next boot, or `{"digest": null}` | `no-rollback-image`, `drop-failed`, `bootc-unavailable`, `busy` |
| any other | | | | `operation-not-allowed` (`PERMISSION_DENIED`) |

A stage request's `credential` is what the host agent pulls the image
with: it writes it into its auth file for the registry host of `image` (the
part before the first `/`), for that stage alone, and deletes the file when
the stage ends ([device.md](device.md#the-os-update)). A `credential` that
is no object of a `username` and a `password`, both non-empty strings
without a line break, the user name without `:`, is refused with
`bad-credential`
(`INVALID_ARGUMENT`) before anything runs. A request without the key is
staged without a credential. The host agent never logs the credential.

A status, as read status answers it:

```json
{"did": "0123456789abcdef0123456789abcdef", "architecture": "aarch64", "device_type": "demo-a",
 "os": {"booted":   {"image": "ghcr.io/ns/demo-a-os:2", "digest": "sha256:22…", "version": "2.0"},
        "staged":   null,
        "rollback": {"image": "ghcr.io/ns/demo-a-os:1", "digest": "sha256:11…", "version": null}},
 "qm": "running", "os_update": null, "rolled_back_digest": null, "metrics": {"state": "inactive"}}
```

What each field means is in [device.md](device.md#the-host-agent); `qm`
is `running`, `stopped`, `absent` on an image without QM, or `unknown`. A field
that an older host agent does not send has a safe default: `os` is
`{"state": "unknown", "reason": "not-reported"}`, `qm` is `unknown`,
`metrics` is `inactive`, and the rest are `null`.

## How the app agent uses the link

**The first status comes before everything else.** The device's DID is the
host's machine id, and the app agent learns it only from the host agent. So
the app agent does nothing with the cloud (no enrollment, no broker
connection, no inventory) until the host agent has answered read status
once. Until then it only tries again.

**Rounds.** From then on the app agent works in rounds:

```mermaid
sequenceDiagram
    participant QA as app-agent
    participant HA as host-agent
    loop every 2 s while the host agent answers
        QA->>HA: read status, with the platform-bound apps and their health
        HA-->>QA: status
        QA->>HA: read signals
        HA-->>QA: signals (or UNAVAILABLE: signals unknown, status still counts)
        opt the desired OS image needs a step
            QA->>HA: stage, roll back, activate or drop (one at most)
            HA-->>QA: OS update, or a refusal
        end
    end
```

1. Read status, telling the host agent QM's platform-bound apps and whether
   each is healthy.
2. Read signals. When the device-state service is unavailable, only the
   signals are unknown; the round still counts as answered.
3. Compare the desired state's OS image with the status, and send at most
   one OS request ([device.md](device.md#the-os-image) says which). The
   approval in update mode `safe` uses the signals of the same round.
4. Wait `--poll-interval-seconds` (2 s). A desired state that arrives
   meanwhile starts the next round at once.

What the round read becomes the host part of the inventory: the OS images,
QM's state, the signals and the host's metrics.

**When the host agent does not answer.** A failed connection, a request
with no answer in 5 s, or an error other than `UNAVAILABLE` from read
signals makes the round silent. The app agent:

- logs `host-agent-unreachable` with the reason;
- drops the connection, since one that carried no answer carries none
  later;
- reports the OS images, QM's state, the signals and the metrics as
  `{"state": "unknown", "reason": "host-agent-unreachable"}`;
- waits `--ask-again-seconds` (10 s) and connects again.

The app agent keeps running throughout, and a desired state that arrives
meanwhile is reported as far as it can be without the host.

**Enrollment asks again.** A host without a device type cannot be enrolled:
the app agent would have to guess it. While the device type is unknown, each
enrollment attempt asks the host agent for its status once more, over a
connection of its own, since a host agent started again since may know it
now.

## What the host agent learns from the requests

The host agent reads two things from the app agent's requests, and uses them
only for the check after a reboot into a new OS image
([device.md](device.md#the-os-update)):

- **That the app agent is there.** Every request counts as a sign of life.
  After the reboot, the check fails with `app-agent-not-connected` when the
  app agent has sent nothing since the host agent started. The app agent's
  regular polling is what passes this check; nothing else is needed.
- **The platform-bound apps.** Every read status request names QM's
  platform-bound apps and whether each is healthy. The check fails with
  `app-unhealthy:<name>` for an app the latest request reports as unhealthy. A
  request without the list names no app.

The host agent answers a read status request with the state from before
the request counted, so that the request that lets the check pass is still
answered with the update as `activating`. The check runs every 2 s, and the
first status after it passed tells `updated`.

## Activate: answer first, then reboot

An activate request ends with a reboot, which ends the host agent. The
order is fixed so that the app agent always gets its answer, and so that
nothing is lost if it does not:

1. The host agent records the image it is about to boot, the booted image,
   and the current boot id in `os-update.json` in its state directory. If
   it cannot, it refuses with `state-not-written` and does not reboot.
2. It sends the answer, `activating`.
3. Only then it runs `systemctl reboot`. An answer that could not be sent
   does not stop the reboot: what matters is already recorded.

After the reboot, the app agent connects again like after any silence, and
the next status tells how the update ended. The boot id lets a host agent
that is restarted in the same boot tell that no reboot happened.

## What the link does not allow

- **No other requests.** The six operations are the whole list. A request
  for any other resource is refused and logged as `refused`.
- **No commands from QM.** Whatever a payload says, the host agent runs only
  its own `bootc`, `systemctl` and `skopeo` with arguments it built itself.
  The only value from a payload that reaches a command line is the image
  of a stage request, and only once the host agent has checked that it is
  pinned by digest: a repository of letters, digits, `.`, `_`, `-`, `/`
  and `:` that starts with a letter or digit, then `@sha256:` and 64
  lowercase hex characters. Such a reference cannot be mistaken for an
  option or for two arguments.
- **No files from QM.** The only file the host agent writes is its own
  `os-update.json`.
- **No trust in QM's checks.** The app agent checks that an image is pinned
  before it sends it; the host agent checks again, and checks the image's
  `device.type` label against the booted one. It alone decides what is
  staged ([ADR 20](adr/20-update-the-os-image-through-the-host-agents-own-checks-and-state.md)).
- **No network.** Neither side listens on or connects to a network address,
  and neither discovers peers.

## Troubleshooting the link

| Symptom | Look for |
|---|---|
| the device never enrolls and the app agent logs `host-agent-unreachable` | the host agent is not running or not listening: `systemctl status host-agent` and `journalctl -b -o cat -u host-agent` on the host; a start failure (bad machine id or device type) exits 1 |
| the host agent runs, but the app agent cannot reach it | the socket is not visible in QM: compare `ls -l /run/hostlink` on the host with `qmc exec -- ls -l /run/hostlink`, and check that the container mounts it with `qmc exec -- podman inspect app-agent --format '{{json .Mounts}}'` (the container's image holds no shell or `ls`) |
| the app agent logs `not-enrolled` with `device-type-unknown` | the host has no `/usr/lib/fleet/device-type`, so the status has `"device_type": null` |
| signals are unknown, everything else is known | the device-state service does not answer the host agent: `signals-unavailable` in the app agent's log, `device-state-unavailable` in the host agent's |
| an OS update reboots, then rolls back with `app-agent-not-connected` | the app agent did not reach the host agent within 300 s of its start: see the app agent's log of that boot (`qmc exec -- journalctl -b -1 -o cat -u app-agent`) |

**Log events** about the link:

| Program | Event | Level | When |
|---|---|---|---|
| host agent | `started` | info | it listens; with `socket`, `did`, `device_type`, `state_dir` |
| host agent | `stopped` | info | SIGTERM or SIGINT ended it; the socket was removed |
| host agent | `refused` | warn | a request was refused; with the resource id or operation and the reason |
| host agent | `answer-not-sent`, `answer-not-built` | warn | an answer could not be built or sent back; with `resource_id` and `reason` |
| App agent | `host-agent-unreachable` | warn | a round got no answer; with `reason` |
| App agent | `host-status`, `signals` | info | the status or the signals changed |
| App agent | `signals-unavailable` | warn | the host agent answered read signals with `device-state-unavailable` |

To run both agents by hand on one machine, give them the same `--socket`
([device.md](device.md#developing-the-device-programs)). Keep the path
short: a Unix socket path is limited to about 100 characters.
