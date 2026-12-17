# Documentation

fleetctl manages fleets of AutoSD devices. Operators group devices into
fleets and tell each fleet which release to run: an OS image and a set of
apps, pinned by digest. The fleet service, `fleetd`, works out what every
device should run and delivers it over an MQTT broker. On each device, two
agents apply it: the app agent brings the apps in the QM partition up to
date, and the host agent updates the OS image with bootc. Each device
reports back what it actually runs. People, scripts and AI agents drive the
fleet service through the same API: with the `fleetctl` CLI, over REST, or
through the MCP server.

```mermaid
sequenceDiagram
    actor Op as Operator (fleetctl, API or MCP)
    participant FS as Fleet service (fleetd)
    participant B as MQTT broker
    participant D as Device (app-agent, host-agent)

    Op->>FS: enroll devices, define releases and fleets
    FS->>FS: work out each device's desired state
    FS->>B: nudge the devices that changed
    B->>D: nudge
    D->>FS: ask for the desired state (via the broker)
    D->>D: update apps and OS image, check, roll back on failure
    D->>FS: report the actual state (via the broker)
    FS-->>Op: devices, their state and progress
```

Read [architecture.md](architecture.md) first: it explains the programs,
the model and the main flows, with diagrams. Then pick the document for
what you want to do.

## Understand the system

- [architecture.md](architecture.md): the big picture. The components,
  where they run, the model (device types, releases, fleets, desired and
  actual state), identity and trust, and how enrollment, roll-outs, OS
  updates and approvals work.
- [desired-state.md](desired-state.md): how fleet membership and each
  device's desired state are worked out, how they reach the device, and how
  change numbers tell you when a device has caught up.
- [state.md](state.md): how the fleet service keeps its state. The one SQLite
  database, every table and column, what is stored and what is worked out,
  change numbers, and backup.
- [adr/](adr/): the decisions behind the design, one record each.

## Run the fleet service

- [../README.md](../README.md): build the project and run everything
  locally.
- [../examples/README.md](../examples/README.md): example scenarios, end to
  end, locally or on OpenShift: a fleet from scratch, an update of the full
  OS, an update of one container in QM, and a feature on demand.
- [openshift.md](openshift.md): deploy the fleet service and its broker on
  OpenShift, with cert-manager for the certificates.
- [broker.md](broker.md): the MQTT broker. Who it admits, the topics, and
  what to check when a device does not connect.
- [registry.md](registry.md): the registry front, `fleetreg`. How devices
  pull private images through it without holding a registry's credentials,
  its settings, its answers and its log.
- [enrollment.md](enrollment.md): how devices join the fleet with a token
  and an operator's approval, how certificates are renewed, and how to
  replace the CA.

## Manage a fleet

- [cli.md](cli.md): `fleetctl` and `fleetd`. How to point the CLI at a
  fleet service, and every command, by task.
- [api.md](api.md): the REST API. Credentials and permissions, errors, the
  audit log, and the workflows; [../api/openapi.yaml](../api/openapi.yaml)
  has every endpoint and schema.
- [mcp.md](mcp.md): the MCP server, for AI agents that manage the fleet.

## Build and run devices

- [device.md](device.md): what runs on a device and why, how OS and app
  updates, approvals, features and metrics work there, the device image, and
  how to run and troubleshoot devices in QEMU.
- [hostlink.md](hostlink.md): the host link between the app agent and the
  host agent. The socket, the protocol, the six requests, and what to check
  when the app agent cannot reach the host.
- [uplink.md](uplink.md): the app agent's conversation with the fleet
  service over the broker. The connection, the messages and their wire
  format, reconnecting, and what to check when a device does not take its
  desired state.
- [devspace-build.md](devspace-build.md): build the OS image a release
  rolls out, on OpenShift with caib.
