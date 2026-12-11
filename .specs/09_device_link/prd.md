---
spec_id: "09"
spec_name: "device_link"
title: "Connect enrolled devices to the fleet service through an MQTT broker"
status: "active"
created_at: "2026-12-11T18:18:29Z"
intent_hash: "b5f8be0384ac1fc27762e465a0c873887ea4c9b977e096313bc4fb72f380726f"
contract_hash:
  requirements.json: "95c510c936ab5a768234879dc1ff2b8c08c53d2f1ca1baf45aa4f63ae5c9fb07"
  tasks.json: "08b47ef4ce25bfdc4b01efd02a35cba40aff2b3b64e6fe8ea11e2d603bc3f951"
schema_version: 3
source: ".specs/prd/02-device-ota.md"
---

# Connect enrolled devices to the fleet service through an MQTT broker

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Connect an enrolled device to the fleet service. An MQTT 5 broker in the cloud side admits a client only with a certificate under the fleet service's CA and limits each device to messages under its own DID. The QM agent enrolls with the token it was given at first boot, waits for the operator's decision, and from the approval on holds the device's one connection to the broker. A deleted device is refused by the broker within 60 s.

## Goals

- `make cloud-up` starts the broker next to the fleet service with a server certificate under the same CA; on OpenShift it is part of the same Kustomize manifests, reached by devices through a passthrough route.
- A device with a seed and no certificate asks to enroll, and its request is `Pending` at the fleet service; within 30 s of the operator's approval it is connected to the broker with its certificate.
- A message a device sends under another DID is refused and logged; a client without a certificate under the CA is not admitted.
- `fleetctl device delete <did> --confirm` makes the broker drop that device's connection and refuse it within 60 s.
- While the fleet service or the broker cannot be reached, the QM agent retries with a back-off capped at 5 min and keeps running; the fleet service's REST API keeps answering without the broker.
- A QEMU device started by `make vm-up` is `Pending` within 180 s of `vm-up` returning.

## Non-goals

- Any message over the connection: inventory, desired state, the nudge and `fleetctl status` are `device_reconcile`.
- Renewing a device certificate and replacing the CA: `certificate_renewal`. Here the broker trusts the CA certificates of one file as they are when a client connects.
- Revoking a certificate. A deleted device is refused by its DID.
- The fleet service's side of enrollment (tokens, approval, the outcome endpoint), which `04_enrollment` built; this package adds the broker's address to its answer.
- Registry credentials, updates, approval, features.

## Background

- `04_enrollment` serves `POST /enroll/requests` (token, DID, device type, architecture, certificate request) and `GET /enroll/requests/<did>`, which a device signs with its key in the headers `X-Fleet-Timestamp` and `X-Fleet-Signature`; an approved request's answer carries the certificate, whose common name is the DID, and the CA certificates.
- `07_device_components` built the QM agent and the host agent, whose read status answers the DID and the architecture; `08_device_image` gives a device its seed under `/etc/fleet/seed` in QM and the device type in `/usr/lib/fleet/device-type` on the host.
- `fleetd` has the subcommands `serve`, `bootstrap`, `proxy` and `local`; `fleetd local up` keeps a CA, a server certificate, process ids and logs in its state directory.
- `06_fleet_service_openshift` deploys the fleet service with Kustomize under `deploy/openshift/`, with cert-manager certificates and a route.

## Requirements

The requirements are in `requirements.json`: the broker's admission and limits, running it locally and on OpenShift, what the fleet service tells the broker and the device, the device type in read status, enrolling, and the connection.

## Design Decisions

1. **Which broker?** One of this repository: `fleetd broker`, built on github.com/mochi-mqtt/server/v2. Why: admission by certificate, a limit per common name and refusing a DID without a restart are a few lines of hooks there; the same image runs it on OpenShift under `restricted-v2`; and the tests of `make check` start it in their own process. The PRD's assumption of Mosquitto was never tried.
2. **Which topics?** uProtocol's MQTT 5 mapping for a connection that leaves the device (`up-transport-mqtt5` in its off-vehicle mode): a message is published on `<source authority>/<sink authority>`. A device's authority is its DID and the fleet service's is `fleet`, so a device publishes on `<did>/fleet` and subscribes to `fleet/<did>`, and nothing else. Why: the device's side comes from the library, so the Go side follows it.
3. **Who is the fleet service to the broker?** The client whose certificate's common name is `fleet-service`, issued under the same CA; it may publish and subscribe everywhere. Why: one rule of admission for every client.
4. **How does the broker know which DIDs to admit?** The fleet service publishes the list of enrolled DIDs, retained, on `fleet/broker` whenever it connects and whenever the list changes; the broker admits a device only when its DID is listed, drops a connected device that leaves the list, and admits no device before the first list. Why: it needs no call from the broker to the fleet service and fails closed.
5. **How does a device learn the broker's address?** The approved outcome carries `broker_url`, which the fleet service takes from `FLEETD_BROKER_PUBLIC_URL`. Why: PRD decision 20.
6. **Where does the QM agent keep its key and certificate?** In its state directory, `/var/lib/qm-agent` unless `--state-dir` says otherwise: `device.key`, `device.crt`, `ca.crt`, `broker` and `token.sha256`, each with mode 0600. Why: QM's writable state survives an OS update.
7. **When does a device enroll again?** When its seed holds a token other than the one it last sent. Why: a deleted device is started again with a new token.
8. **How are the waits tested?** The QM agent takes `--outcome-interval-seconds` (10), `--rejected-interval-seconds` (300) and `--retry-cap-seconds` (300); the defaults are the PRD's. Why: a test of the 5 min wait must not take 5 min, which the first package's test cost showed.
9. **Where are the tests that need both sides?** In the Go package `test/device`, which starts the fleet service and the broker in its own process and the device programs as `cargo build --workspace` built them. Why: `cargo test` must not need Go, while a Go test may skip without Cargo, as `test/check` does.
10. **What does a device without a device type do?** It does not enroll and logs `device-type-unknown`. Why: the fleet service refuses a request without one, and a guess would enroll the device under the wrong type.

## Dependencies

- `01_fleet_service_core`, `03_fleets_and_devices`, `04_enrollment`, `06_fleet_service_openshift`, `07_device_components`, `08_device_image`.
- github.com/mochi-mqtt/server/v2 v2.7.9, github.com/eclipse/paho.golang v0.24.0, and the crate up-transport-mqtt5 0.4.0, which builds the Paho C client with a vendored OpenSSL and therefore needs a C compiler, CMake and Perl where the workspace is built.

## Glossary

- **broker**: The MQTT 5 broker `fleetd broker` runs.
- **enrolled DIDs**: The DIDs of the devices the fleet service holds; the list the broker admits.
- **seed**: The files `endpoint`, `ca.crt` and `token` a device is given for its first boot.
