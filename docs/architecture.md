# Architecture

fleetctl manages fleets of AutoSD devices from the cloud: it enrolls
devices, decides what each device should run, delivers that to the device,
and shows what the device actually runs. This document gives the big
picture: which programs exist, where they run, how they talk to each other,
and why it is built this way. The other documents go into each part in
depth; [the overview](README.md) lists them.

## Contents

- [The big picture](#the-big-picture): the programs and how they connect.
- [The model](#the-model): device types, releases, fleets, desired and actual
  state.
- [Identity and trust](#identity-and-trust): certificates, tokens, and who may
  talk to whom.
- [How a device enrolls](#how-a-device-enrolls): from first boot to an
  enrolled, connected device.
- [How a change reaches a device](#how-a-change-reaches-a-device): from
  `fleetctl fleet set` to a device that reports the release.
- [How a device updates its OS](#how-a-device-updates-its-os): staging,
  rebooting, and rolling back by itself.
- [Holding disruptive changes](#holding-disruptive-changes): update mode
  `safe` and approvals.
- [Design principles](#design-principles): the decisions that shape it all.
- [Where it runs](#where-it-runs): locally and on OpenShift.

## The big picture

```mermaid
flowchart LR
    subgraph People["Operators and AI agents"]
        CLI["fleetctl"]
        AI["MCP client"]
    end

    subgraph Cloud["Fleet service (fleetd)"]
        API["REST API /api/v1<br/>MCP server /mcp<br/>enrollment /enroll"]
        DB[("SQLite database")]
        Broker["MQTT broker<br/>(fleetd broker)"]
        API --- DB
    end

    Front["registry front<br/>(fleetreg)"]
    Registries[("image registries")]

    subgraph Device["AutoSD device"]
        subgraph Host["Host"]
            HostAgent["host-agent"]
            DeviceState["device-state"]
            Bootc["bootc"]
        end
        subgraph QM["QM partition"]
            AppAgent["app-agent"]
            Apps["apps and features<br/>(containers)"]
        end
    end

    CLI -- HTTPS --> API
    AI -- HTTPS --> API
    API -- "MQTT over mutual TLS" --> Broker
    AppAgent -- "HTTPS, only to enroll" --> API
    AppAgent -- "MQTT over mutual TLS" --> Broker
    Broker -- "enrolled devices, their images" --> Front
    AppAgent -- "HTTPS: credential, app images" --> Front
    Bootc -- "HTTPS: OS image" --> Front
    Front -- "HTTPS, the registries' credentials" --> Registries
    AppAgent -- "Unix socket" --> HostAgent
    HostAgent --> DeviceState
    HostAgent --> Bootc
    AppAgent --> Apps
```

**In the cloud** runs the fleet service, `fleetd`. It has two parts:

- `fleetd serve` holds the fleet's data in one SQLite database and offers
  it over HTTPS: the REST API under `/api/v1` for operators, the MCP server
  at `/mcp` for AI agents, and the two enrollment endpoints under `/enroll`
  for devices that are not enrolled yet. Every operator action needs an API
  key with the right permission and is written to an audit log.
- `fleetd broker` is an MQTT 5 broker. Enrolled devices connect to it, and
  so does the fleet service. It admits a client only with a certificate
  issued by the fleet's CA, and only devices the fleet service has listed as
  enrolled.

People use `fleetctl`, a CLI that prints JSON and never prompts, so that
scripts and AI agents can drive it as well as people. AI agents can also
connect to the MCP server directly. Both go through the same REST handlers,
with the same permissions and the same audit log.

Beside the fleet service runs the registry front, `fleetreg`, a program and
an image of its own. It is a registry that holds the credentials of the
registries the images are in, and serves a device the images of its own
desired state for a pull credential the device gets with its certificate.
It learns who is enrolled and what each device may pull from the broker,
where the fleet service publishes both. A fleet service that is given the
front's two addresses names every image of the desired state it gives a
device by the front's host and the image's path, in place of the registry
the image is in, which the front finds among the device's own images; the
device's agents pull through it:
the app agent asks the front for a credential, pulls app and feature images
with it, and hands it to the host agent to stage the OS image.
[registry.md](registry.md) describes it.

**On the device** run three programs, written in Rust. An AutoSD device is
split into the host, which owns the OS image, and the QM partition, which
runs the workloads in isolation from the host:

- `app-agent` runs in QM. It does everything that involves the network: it
  enrolls the device, holds the device's only connection to the cloud,
  reports the device's state, asks for the desired state, and brings the
  apps in QM to the revisions the desired state names.
- `host-agent` runs on the host. It answers a short, fixed list of requests
  from the app agent over a Unix socket (read status, read signals, stage an
  OS image, activate it, roll back, drop) and refuses everything else. It
  changes the OS image with `bootc` and checks every new image after the
  reboot. [hostlink.md](hostlink.md) describes the link between the two
  agents.
- `device-state` runs on the host and holds the device's signals,
  `name=value` pairs such as `safe-to-update=true`, that the vehicle's own
  software sets and that the fleet's rules read.

An image built with host metrics also runs `metrics-keeper` on the host,
which keeps the host's metrics recording within its limits.

See [device.md](device.md) for the device side and [broker.md](broker.md)
for the broker. [uplink.md](uplink.md) describes what the app agent and the
fleet service say to each other through the broker.

## The model

The fleet service stores what operators decide. From that it works out what
each device should run, and it keeps what each device last reported.

| Concept | What it is |
|---|---|
| **Device type** | A kind of device, such as `demo-a`: its architecture and the repository its OS images are pushed to. A device belongs to exactly one type, and only images built for that type are ever installed on it. |
| **Release** | A version of the software for one device type: one OS image pinned by digest, plus the apps that run in QM, each an image pinned by digest with its config files. Releases are immutable. |
| **App class** | `platform-bound` apps come with the OS image; `independent` apps are containers the release names; `feature-on-demand` apps are features that run only where they are switched on. |
| **Device** | One enrolled device, identified by its DID (its machine id), with labels an operator gives it. |
| **Fleet** | A set of devices of one type, selected by labels (`site=lab`), with the release they should run, an update mode (`automatic` or `safe`) and config values. |
| **Desired state** | What one device should run now: release, OS image, apps, features, metrics settings and approvals. The fleet service works it out from the fleets, the device's labels and override, the device type's default release, features and entitlements. |
| **Actual state** | The device's last report, its *inventory*: the booted OS image, the state of each app and update, features, metrics, and changes waiting for approval. |
| **Change number** | Every change that can alter a desired state takes a number from one counter that only grows. A device's desired state carries the number of the last change worked into it, and its report says which number it has taken in. Comparing the two tells you when a device has caught up. |

The desired state is a function of what the fleet service stores, worked
out again within the same database transaction as every change that can
affect it. A device that matches two fleets, or whose fleet is of another
device type, gets no new desired state and shows a condition instead
(`fleet-conflict`, `type-mismatch`). See
[desired-state.md](desired-state.md).

## Identity and trust

All trust starts from the fleet's certificate authority (CA), which the
fleet service holds (or cert-manager holds for it on OpenShift).

- **Operators** authenticate with a bearer credential: the admin token the
  first start creates, an API key from a login, or a personal access token
  that carries only the permissions it was given (`fleets:write`,
  `approvals:force`, ...).
- **A device that is not enrolled** has only its *seed*: the fleet
  service's URL, the CA certificate, and a one-time enrollment token. The
  token admits exactly one enrollment request, and only its hash is stored.
- **An enrolled device** has a client certificate from the fleet's CA, with
  its DID as the common name. It uses it for its only connection, to the
  broker, and renews it over that connection before it expires.
- **The broker** admits a device only while its DID is in the list of
  enrolled devices the fleet service publishes. Deleting a device drops its
  connection within seconds. A device may publish only on its own topic and
  subscribe only to its own topic, so it can neither read nor impersonate
  another device.
- **The registry front** gives a device a pull credential, valid for 24
  hours, only for its device certificate, and serves it only the images of
  its desired state. A deleted device's credential is refused within seconds,
  before it expires.
- **Inside the device**, the app agent cannot touch the host. It can only ask
  the host agent for the fixed set of operations above, and the host agent
  installs only OS images that are pinned by digest and labelled for the
  device's own type.

The CA can be replaced without re-enrolling devices: for a while both CAs
are trusted, and each device renews onto the new one. See
[enrollment.md](enrollment.md).

## How a device enrolls

An operator creates a token, the device asks to join, and the operator
approves it. Nothing about the device needs to be known in advance.

```mermaid
sequenceDiagram
    actor Op as Operator
    participant FS as Fleet service
    participant QA as app-agent
    participant HA as host-agent
    participant B as Broker

    Op->>FS: fleetctl enrollment token create
    FS-->>Op: token (shown once)
    Note over QA: the token goes into the device's seed<br/>(make vm-run does this for a local device)
    QA->>HA: read status (DID, device type, architecture)
    QA->>FS: POST /enroll/requests (token, DID, type, CSR)
    FS-->>QA: request stored as pending
    Op->>FS: fleetctl enrollment approve <did> --label site=lab
    loop until approved
        QA->>FS: GET /enroll/requests/<did> (signed)
    end
    FS-->>QA: certificate, CA certificates, broker address
    FS->>B: publish list of enrolled devices (now includes DID)
    QA->>B: connect with the device certificate
    QA->>FS: inventory (via broker)
    FS-->>Op: device shows as online
```

An operator can also reject a request, and later reopen it. After
approval the device appears in `fleetctl device list` as `enrolled`, its
labels put it in matching fleets, and its desired state is worked out at
once. See [enrollment.md](enrollment.md).

## How a change reaches a device

Devices ask for their desired state; the fleet service does not push it.
A device asks when it connects, every 15 minutes, and whenever the fleet
service *nudges* it. A device that is offline misses nothing: it asks when
it comes back.

```mermaid
sequenceDiagram
    actor Op as Operator
    participant FS as Fleet service
    participant B as Broker
    participant QA as app-agent
    participant HA as host-agent

    Op->>FS: fleetctl fleet set lab --release r2 --wait 1800
    FS->>FS: work out the desired state of every device that may be affected<br/>(same transaction, new change number)
    FS-->>Op: change number
    FS->>B: nudge each device whose desired state changed
    B->>QA: nudge
    QA->>B: ask for desired state
    B->>FS: request (from this DID only)
    FS-->>QA: desired state (release, OS image, apps, change number)
    par apps in QM
        QA->>QA: pull images, write units, start, wait for health
    and OS image on the host
        QA->>HA: stage OS image
    end
    loop every minute, and on every change
        QA->>FS: inventory (actual state, desired_change)
    end
    Note over Op,FS: --wait returns once every device of the fleet<br/>reports that change and nothing is still on its way
```

With a registry front, the desired state names every image by the front's
host and the image's path, and both pulls above go through it: the app agent asks the front for a pull
credential, pulls with it, and passes it on with the stage request
([registry.md](registry.md#how-devices-use-it)).

The same flow carries every kind of change: a new release, new config
values, a feature switched on, metrics collection switched on, or an
operator's approval. `fleetctl device update --now` and
`fleetctl fleet update --now` send the nudge on demand. See
[desired-state.md](desired-state.md) and [cli.md](cli.md).

## How a device updates its OS

The OS image is a bootc image. The host agent stages a new image beside
the booted one, reboots into it, and checks it. If the check fails, it goes
back to the previous image without asking anyone, so a bad image cannot
leave a device unreachable.

```mermaid
stateDiagram-v2
    [*] --> staging: stage request (image pinned by digest)
    staging --> failed: label is not this device type (type-mismatch)<br/>or pull/switch failed 3 times (pull-failed)
    staging --> ready_to_activate: bootc switch succeeded
    ready_to_activate --> activating: activate (at once, or after approval in safe mode)
    activating --> updated: after reboot, QM runs, the app agent connects<br/>and platform apps are healthy
    activating --> rolled_back: check failed within 5 minutes (health-check-failed)<br/>or the image did not boot (boot-failed)
    updated --> [*]
    rolled_back --> [*]
    failed --> [*]

    state "ready-to-activate" as ready_to_activate
    state "rolled-back" as rolled_back
```

What the host agent does in each step:

1. **Stage.** It reads the image's `device.type` label with `skopeo` and
   refuses an image built for another device type. Then it runs
   `bootc switch` to pull the image and queue it for the next boot. The
   booted image stays untouched. When the image is pulled through the
   registry front, both read the pull credential the stage request carried
   from a file that exists only while the stage runs.
2. **Activate.** It records what it is about to do in its state file, then
   reboots.
3. **Check.** After the reboot it checks, for up to 5 minutes, that QM
   runs, that the app agent has connected to it, and that every
   platform-bound app is healthy. If all of these hold, the update is
   `updated`. Otherwise it queues the previous image with `bootc rollback`,
   reboots again, and reports `rolled-back` with the failed checks. The
   bootloader also returns to the previous image by itself if the new one
   does not boot.

Apps in QM go through a similar cycle (pull, stage, activate, health check,
return to the previous revision on failure), run by the app agent. See
[device.md](device.md).

## Holding disruptive changes

A vehicle should not reboot or restart an app at the wrong moment. A fleet
in update mode `safe` holds back every *disruptive* change (a reboot into
a new OS image, an app restart, removing a running app) until both sides
agree:

- **the operator** approves the change (`fleetctl approval approve <did> <change>`), and
- **the device** says it is safe: the signal `safe-to-update` is `true`.

```mermaid
stateDiagram-v2
    state "awaiting-approval" as waiting
    [*] --> waiting: disruptive change staged (safe mode)
    waiting --> waiting: only one of the two approvals present
    waiting --> activated: operator approved AND safe-to-update=true
    waiting --> denied: operator denied
    denied --> waiting: operator approves after all
    activated --> [*]
    denied --> [*]: a new desired state replaces the change
```

The two approvals can arrive in either order. A change that disrupts
nothing, and a device's own return to the previous version after a failed
check, are never held. In update mode `automatic` nothing is held. With
the permission `approvals:force`, an operator can force the held changes
through without either approval (`fleetctl device update <did> --now
--force`); a change the operator denied stays denied. See
[api.md](api.md#approvals).

## Design principles

- **Devices pull, the cloud nudges.** Devices sit behind NAT and are often
  offline. They open the only connection, ask for their desired state, and
  report back; the fleet service only nudges. A lost nudge costs at most
  15 minutes. ([ADR 14](adr/14-report-and-reconcile-over-the-devices-one-topic-pair.md))
- **One connection per device.** Reports, desired state, nudges and
  certificate renewal all share one MQTT connection to the broker over
  mutual TLS.
  ([ADR 23](adr/23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md))
- **Desired state is computed, not edited.** Operators change fleets,
  releases and labels. The desired state of every affected device follows in
  the same transaction, and a change number makes progress observable.
- **Everything is pinned.** OS images and app images are referenced by
  digest, so a release means the same bytes on every device.
- **The device protects itself.** The host agent checks every new OS image
  after the reboot and rolls back on its own; the app agent does the same for
  apps. Neither needs the cloud to recover.
  ([ADR 20](adr/20-update-the-os-image-through-the-host-agents-own-checks-and-state.md))
- **Least privilege on the device.** The networked agent lives in QM, and
  the host agent answers a fixed set of operations and nothing more.
- **Disruption needs consent.** In `safe` mode, a reboot or an app restart
  needs both the operator and the device.
  ([ADR 21](adr/21-hold-disruptive-changes-on-the-devices-word-and-the-operators-stored-decision.md))
- **One API for people and agents.** The CLI and the MCP server use the
  same REST handlers, permissions and audit log.
  ([ADR 6](adr/06-serve-mcp-tools-through-the-rest-handlers.md))

The full list of decisions is in [adr/](adr/).

## Where it runs

| | Locally | On OpenShift |
|---|---|---|
| Fleet service | `make cloud-up`: `fleetd serve` on port 8080 behind a TLS proxy on 8443, and the broker on 8883 | the manifests in `deploy/openshift`, applied with `oc apply -k` |
| Registry front | not started; run `bin/fleetreg` by hand | two pods of the same manifests, with two Secrets the operator creates |
| CA and certificates | created by `fleetd local up` under `.fleetd/` | cert-manager |
| First start | on the first `make cloud-up`, with `ADMIN_EMAIL` | a `fleetd bootstrap` Job |
| Devices | QEMU virtual machines: `make image`, then `make vm-run` | real hardware, or the same QEMU images |
| OS images for releases | `make device-image`, built on OpenShift with caib | the same |

The [README](../README.md) walks through a complete local fleet;
[openshift.md](openshift.md) covers the cluster, and
[devspace-build.md](devspace-build.md) building OS images.
