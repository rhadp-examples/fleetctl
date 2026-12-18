# The MQTT broker

Devices and the fleet service never talk to each other directly. Both connect
to an MQTT 5 broker, `fleetd broker`, and exchange uProtocol messages through
it: the device's inventory, its requests for its desired state, a feature or
a new certificate, and the fleet service's answers and nudges. This document
explains why the broker is there, whom it admits and why, how the topics pair
up per device, and what to check when a device does not connect. It is for
operators running the fleet service and for device developers. For the
overall picture, see [architecture.md](architecture.md).

`fleetd local up` starts the broker beside the local fleet service on port
8883 ([cli.md](cli.md#fleetd)). On OpenShift it is its own Deployment,
`fleetd-broker`, which the fleet service reaches through a Service and
devices through a passthrough route ([openshift.md](openshift.md)).

## Contents

- [Why a broker, and why mutual TLS](#why-a-broker-and-why-mutual-tls): the
  design in brief.
- [Who is admitted](#who-is-admitted): how a connection is checked, and the
  reasons it is refused.
- [Topics](#topics): the two topics of each device.
- [Limits](#limits): packet size, sessions and clients.
- [The list of enrolled devices](#the-list-of-enrolled-devices): how the
  fleet service tells the broker whom to admit.
- [The registry front and the devices' images](#the-registry-front-and-the-devices-images):
  the second client the broker always admits, and what it is told.
- [The fleet service's side](#the-fleet-services-side): its connection,
  settings and log.
- [The device's side](#the-devices-side): what the app agent sends and
  receives.
- [When a device does not connect](#when-a-device-does-not-connect): a
  checklist for operators.
- [The log](#the-log): the broker's log events.

## Why a broker, and why mutual TLS

Vehicles are often unreachable from outside: they sit behind mobile networks
and NAT. A broker lets every device open **one outbound
connection** and keep it, and lets the fleet service reach any connected
device by publishing to it. The fleet service does not depend on the broker:
its REST API and MCP server keep working while the broker is down, and
devices catch up when they reconnect.

The broker trusts nothing a client says about itself. A client **is** the
common name of its TLS client certificate: `fleet-service` for the fleet
service, the device's DID for a device. Those certificates come from
[enrollment](enrollment.md), and a device's certificate is admitted only while
the fleet service lists the device as enrolled. Because each device may only
publish on a topic named after its own DID, the fleet service knows that a
message on `<did>/fleet` really came from that device. That is why a device
can ask for "my desired state" or "my new certificate" without naming itself
in the payload.

## Who is admitted

A client must show a certificate that is valid under a CA of the file
`FLEETD_CA_CERT_FILE` names (read anew for each connection) or under a CA the
fleet service named in its last list (`cas`, [below](#the-list-of-enrolled-devices)).
Its common name decides the rest:

- `fleet-service` is the fleet service. It may publish and subscribe
  everywhere, and is admitted even when the broker is full.
- Any other common name is a device's DID. It is admitted only while that DID
  is in the list of enrolled devices the fleet service last published. Before
  the first list, no device is admitted.

Only MQTT 5 clients are admitted.

```mermaid
sequenceDiagram
    participant Q as app-agent (device)
    participant B as MQTT broker
    Q->>B: TLS handshake with client certificate
    Note over B: handshake completes for any certificate
    Q->>B: CONNECT
    Note over B: certificate under a trusted CA and valid now?<br/>common name in the list of enrolled devices?<br/>fewer than 10 000 clients?
    alt admitted
        B-->>Q: CONNACK success
        Q->>B: SUBSCRIBE fleet/DID
    else refused
        B-->>Q: CONNACK Not authorized (0x87) or Server busy (0x89)
    end
```

The certificate is checked at the CONNECT, not in the TLS handshake, so a
refused device learns that it was refused, not merely that the connection
failed ([ADR 23](adr/23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)).
The broker logs every refusal with its reason:

| Reason | The client | What the client sees |
|---|---|---|
| `no-certificate` | showed no certificate | the TLS session fails (with TLS 1.3, at the client's first read) |
| `untrusted` | showed a certificate under none of the CAs | CONNACK Not authorized (0x87) |
| `expired` | showed a certificate under one of the CAs that is not valid now | CONNACK Not authorized (0x87) |
| `no-device-list` | is a device, and the fleet service has published no list yet | CONNACK Not authorized (0x87) |
| `not-enrolled` | is a device whose DID is not in the list | CONNACK Not authorized (0x87) |
| `too-many-clients` | is a device, and 10 000 clients are connected | CONNACK Server busy (0x89) |

The app agent does not see the reason: any CONNACK that does not admit it is
`broker-refused` in its log, with the CONNACK's reason code in `reason_code`
(135 for Not authorized, 137 for Server busy). An attempt that fails on the
device before any broker answers, such as one whose broker name cannot be
looked up, is `broker-unreachable`, never `broker-refused`
([ADR 44](adr/44-tell-a-brokers-refusal-from-a-failure-on-the-device-by-the-clients-code.md)). When the broker cannot read its CA file at a
CONNECT, it logs `ca-unreadable` and closes the connection without a CONNACK,
so the client sees a failed connection, not a refusal.

The broker also reads its own server certificate and key for each connection,
so a reissued certificate is used without a restart. Files that cannot be
used leave the last good certificate in place, logged `certificate-unreadable`.

## Topics

A message goes from a source to a sink and is published on
`<source>/<sink>`, as uProtocol's MQTT 5 transport does for a connection that
leaves the device. A device's name is its DID and the fleet service's is
`fleet`. So each device has exactly one pair of topics:

| Who | May publish on | May subscribe to |
|---|---|---|
| the device `<did>` | `<did>/fleet` | `fleet/<did>` |
| the fleet service | every topic | every filter |

The fleet service subscribes to `+/fleet` and so hears every device on one
subscription. Everything for one device, whether answers, nudges or the word
to renew, goes on that device's `fleet/<did>`
([ADR 14](adr/14-report-and-reconcile-over-the-devices-one-topic-pair.md)).

```mermaid
sequenceDiagram
    participant Q as app-agent (DID)
    participant B as MQTT broker
    participant F as fleetd
    F->>B: SUBSCRIBE +/fleet
    Q->>B: SUBSCRIBE fleet/DID
    Q->>B: PUBLISH DID/fleet (inventory, request)
    B->>F: DID/fleet
    F->>B: PUBLISH fleet/DID (answer, nudge, renew)
    B->>Q: fleet/DID
```

Anything else a device tries is refused, logged with the reason
`not-your-topic`, and changes nothing else. A publication reaches no
subscriber (and, at QoS 1, is answered Not authorized); a subscription is
answered Not authorized and delivers nothing; the device stays connected. A
device's will on another topic is dropped when it connects.

## Limits

An enrolled device is admitted, not trusted, so what a client can make the
broker hold is bounded:

| Limit | Value | When exceeded |
|---|---|---|
| packet size | 1 MiB, announced in the CONNACK (Maximum Packet Size) | the connection is closed before the packet is read, logged `disconnected` with the reason `packet-too-large` |
| session kept after a disconnect | one hour at most, and only when the client asked for it | a client that asks for longer is told one hour in the CONNACK |
| connected clients | 10 000 | a device is refused (`too-many-clients`) until another leaves; the fleet service is always admitted, so it can still take a device off the list |

The list of enrolled devices is one packet, so about 29 000 DIDs fit.

## The list of enrolled devices

The broker has no database. The fleet service tells it whom to admit by
publishing the DIDs of all its devices, and the CA certificates clients are
admitted under, on `fleet/broker`, retained, with QoS 1:

```json
{"devices": ["0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"],
 "cas": "-----BEGIN CERTIFICATE-----\n…-----END CERTIFICATE-----\n"}
```

- `devices` are the DIDs in ascending order: exactly the devices
  `fleetctl device list` prints.
- `cas` is PEM: every CA the fleet service trusts. During a CA overlap that is
  the new and the old CA ([enrollment.md](enrollment.md#replacing-the-ca)).
  The broker admits a certificate under a CA of its file or of `cas`; a list
  without `cas`, or with an empty one, leaves the file alone.

The broker takes the list from the fleet service only. A payload that is not
such a list, or whose `cas` is not PEM certificates alone, is refused (reason
`invalid-device-list`) and the previous list stays.

**What a new list changes.**

- A connected device that is no longer in the list is disconnected with Not
  authorized within 2 s and refused from then on. It also loses what it had at
  the broker: its sessions, with their subscriptions and queued messages, and
  the message retained on `<did>/fleet`. That is how a deleted device loses its
  connection: `fleetctl device delete <did> --confirm` removes it, the fleet
  service publishes the list without it, and the broker drops it.
- When the CAs (of the file plus those of the list) differ from those at the
  previous list, the broker verifies every connected device again and closes
  the connection of each whose certificate is under none that are left
  (`disconnected`, reason `untrusted` or `expired`). Such a device is refused
  from then on but keeps its session, since it is still enrolled. The first
  list after a start always triggers this check. The fleet service's own
  connection is not closed for its CA. When the CA file cannot be read as a
  list arrives, the broker logs `ca-unreadable`, verifies nobody, and checks
  at the next list.

**After a broker restart** the list is gone (it is kept in memory), and no
device is admitted until the fleet service has reconnected and published
again. If this happens during a CA overlap, the broker's file holds the new CA
alone while the fleet service's client certificate is still under the old
one, so the fleet service is refused. A fleet service that uses cert-manager
then has its client certificate issued anew and is admitted with it
([openshift.md](openshift.md#replacing-the-ca),
[ADR 24](adr/24-issue-the-fleet-services-client-certificate-anew-when-the-broker-refuses-it-in-an-overlap.md));
without cert-manager nobody replaces the CA.

## The registry front and the devices' images

A second client is admitted beside the fleet service whatever the list says:
the registry front, whose certificate has the common name `fleet-registry`.
It is not counted against the limit on clients, no list closes its connection,
and any number of fronts are connected at once, each with a client id of its
own. It publishes nothing, a will included, and may subscribe to three
filters only: `fleet/broker`, `registry/images/#` and
`registry/images/<shard>`. A device may subscribe to none of them. A refusal
is logged as `refused` with the reason `not-your-topic`.

The fleet service tells the front what each device may pull on 4096 retained
topics, `registry/images/000` to `registry/images/fff`. A device's shard is
the first three characters of its DID, and a shard's payload names every
device of it:

```json
{"devices": {"abc0…": ["ghcr.io/acme/app@sha256:…", "ghcr.io/acme/os@sha256:…"]}}
```

- The images are those of the device's desired state: its OS image, the image
  of each app and of each feature, each as `<host>/<path>@sha256:<hex>`,
  without duplicates, in ascending order, and `[]` for a device whose desired
  state names none.
- A tag a release names beside the digest is left out. A reference without a
  registry host is written with `docker.io/`, and one of a single part with
  `docker.io/library/`.
- An image that is no reference in the grammar of a release's image (a device
  type's OS image repository is not checked when it is created) is left out,
  and logged by the fleet service as `unpublishable-image` with the device and
  the image.
- A shard without devices is published with an empty payload, which removes
  what the broker retained there.

There are shards instead of one message for each device because the broker
sends a new subscriber at most 8192 retained messages.

The fleet service publishes every shard on each connection, the shard of a
device whose desired state changed, and after each list the shards that would
now say something else than they last did. That is how a deleted device leaves
its shard, also one deleted while the broker could not be reached. The shards
are published beside the list, not before it, and whether or not devices are
nudged. A shard that could not be published is logged as
`broker-images-not-published` and tried again.

## The fleet service's side

`fleetd serve` connects to the broker when these are set:

| Variable | Meaning |
|---|---|
| `FLEETD_BROKER_URL` | the broker as the fleet service reaches it, `tls://host:port` |
| `FLEETD_BROKER_CLIENT_CERT_FILE`, `FLEETD_BROKER_CLIENT_KEY_FILE` | its client certificate (common name `fleet-service`) and key |
| `FLEETD_CA_CERT_FILE` | the CAs it verifies the broker under (plus the old CA during an overlap) |
| `FLEETD_BROKER_PUBLIC_URL` | the broker as devices reach it; told to a device in the approved outcome of its enrollment, as `broker_url` ([enrollment.md](enrollment.md)) |

On every connection it subscribes to `+/fleet` and then publishes the list.
Until it has subscribed, `fleetctl status` says the broker is `unreachable`
and no nudge is sent. It publishes the list again within 5 s of an approval or
a deletion, and whenever the CAs it trusts change; a change made while it is
disconnected goes out with the next connection.

On `+/fleet` it takes a device's inventory, its request for its desired state,
and its response to a nudge ([device.md](device.md#the-inventory),
[desired-state.md](desired-state.md#delivering-it-to-the-device)), as well as
requests for a feature and for a new certificate
([enrollment.md](enrollment.md#renewing-a-certificate)). It speaks the wire
format of `up-transport-mqtt5` 0.4.0 in its off-vehicle mode. A publication
that is none of these is dropped: nothing is stored or answered, and the
device's next message is taken as any other.

While the broker cannot be reached, the fleet service answers its REST API,
the MCP server and `/readyz` as always, and tries again after 1 s, 2 s, 4 s
and so on, at most every 60 s. Its log is JSON lines with `event`, and the
broker's address in `broker`:

| Event | Level | Meaning |
|---|---|---|
| `broker-connected` | info | the connection is up |
| `broker-unreachable` | warning | an attempt failed or the connection was lost; `error` says why |
| `broker-list-published` | info | the list was published; `devices` is how many it names |
| `broker-list-not-published` | warning | the list could not be published and is tried again; `error` says why |
| `broker-not-subscribed` | warning | the subscription to `+/fleet` failed; `error` says why |
| `message-dropped` | warning | a publication was dropped; `topic` is where it arrived, `reason` why, `error` what was wrong |
| `message-not-sent` | warning | a message to a device could not be published; `topic` and `error` say which and why |

The reasons of `message-dropped`:

| `reason` | The publication |
|---|---|
| `not-uprotocol` | has no user property `uP` = `1` |
| `invalid-id`, `invalid-type`, `invalid-source`, `invalid-sink`, `invalid-attributes` | lacks that attribute, or holds one that is malformed or not allowed for its message type |
| `source-mismatch`, `sink-mismatch` | names a source or sink authority other than its topic does |
| `unknown-sink` | is for an entity or version of `fleet` that the fleet service is not |
| `unexpected-type` | is of a type its sink does not take, for a resource the fleet service does not have, or a response nothing waits for (such as one to an expired nudge) |
| `unknown-source` | is from a resource of the device that does not send such a message |
| `too-large` | is an inventory over 256 KiB |
| `not-an-object` | is an inventory that is not a JSON object, or not UTF-8 |
| `did-mismatch` | is an inventory whose `did` is not the DID it was sent under |
| `unknown-device` | is an inventory from a DID no device has |
| `no-feature` | is a request for a feature whose payload is not `{"feature": <name>}`; it is answered INVALID_ARGUMENT |
| `not-stored`, `not-read` | could not be worked in: the database did not take the inventory, or did not give the desired state or the device's features |

## The device's side

The app agent connects with the certificate enrollment gave it, to the
`broker_url` it was told, trusting only the CA certificates it was given
([device.md](device.md#the-connection-to-the-broker)). It subscribes to
`fleet/<did>` for the fleet service's answers, its nudges and its word to
renew, and publishes on `<did>/fleet` its inventory, its requests for the
desired state, for a feature and for a new certificate, and its responses to
nudges. When the connection drops, it reconnects with back-off. The
messages, their payloads and time limits, the wire format and a
connection's life are in [uplink.md](uplink.md).

## When a device does not connect

Work from the fleet service outwards to the device. The broker's log is in
`.fleetd/broker.log` locally, or `oc logs deploy/fleetd-broker -n <namespace>`
on OpenShift; the fleet service's is `.fleetd/fleetd.log` or
`oc logs deploy/fleetd -n <namespace>`.

1. **Is the fleet service connected?** `fleetctl status` should say
   `"broker": "connected"`. If it says `unreachable`, look for
   `broker-unreachable` in the fleet service's log. While it is not connected,
   a restarted broker has no list and refuses every device with
   `no-device-list`.
2. **Is the device enrolled?** `fleetctl device show <did>` must find it. A
   device whose enrollment is still pending, or that was deleted, is not in the
   list and is refused with `not-enrolled`
   ([enrollment.md](enrollment.md#admitting-a-device)).
3. **What does the broker say?** Search its log for the DID: a `refused` line
   with the device's `common_name` gives the reason.

   | Reason | What to do |
   |---|---|
   | `not-enrolled` | approve the device, or check that the fleet service published a list after the approval (`broker-list-published`) |
   | `no-device-list` | get the fleet service connected (step 1) |
   | `untrusted`, `expired` | the certificate is under a CA no longer trusted, or expired: compare `certificate` in `fleetctl device show <did>` with `fleetctl ca show`; delete the device and enroll it again with a new token and the current CA in its seed ([enrollment.md](enrollment.md#replacing-the-ca)) |
   | `too-many-clients` | the broker is full; wait, or remove devices |
   | `no-certificate` | the client did not present a certificate: it is not an enrolled app agent |
   | `ca-unreadable` (no `refused` line) | the broker cannot read `FLEETD_CA_CERT_FILE`: fix the file or its mount |

4. **No line for the device at all?** Its connection never reached the
   broker. In the app agent's log on the device
   ([device.md](device.md#the-connection-to-the-broker)):
   - `broker-unreachable` with reason `connect`: the address in `broker_url`
     (from `FLEETD_BROKER_PUBLIC_URL`) is wrong or unreachable from the
     device, the device cannot look up the broker's name, or the broker's
     certificate is not under the device's CA or does not name that host
     ([ADR 13](adr/13-build-the-mqtt-transport-from-a-copy-that-checks-the-brokers-name.md)).
     An `error` of `Failure` means the attempt failed on the device itself,
     most often at the name: on a device with QM, see whether
     `qmc exec -- podman exec app-agent getent hosts <broker host>` finds it;
   - `broker-unknown`: the device's approval named no broker, because
     `FLEETD_BROKER_PUBLIC_URL` was not set then. Set it, delete the device and
     enroll it again;
   - `broker-refused`: a broker answered and refused it, with the CONNACK's
     `reason_code`. The broker it reached logged a `refused` line: if the
     broker whose log you read has none, compare `broker` in the line with
     `broker_url`, then go back to step 3.

## The log

The broker writes one JSON object per line to stderr, each with `time`,
`level` and `event`:

| Event | Fields | Meaning |
|---|---|---|
| `listening` | `address` | the broker accepts connections |
| `connected` | `common_name`, `remote`, and `did` for a device | a client was admitted |
| `refused` | `common_name` where there is one, `reason`; for a topic also `did`, `action` (`publish`, `subscribe` or `will`) and `topic` | a connection, a publication, a subscription or a list was refused |
| `disconnected` | `common_name`, `remote`, `did` for a device, and a `reason` when the broker ended the connection: `not-enrolled`, `untrusted`, `expired` or `packet-too-large` | a client's connection ended; with `not-enrolled` because the device left the list, with `untrusted` or `expired` because its certificate is under no CA that is left |
| `device-list` | `devices`, `cas` | a list arrived from the fleet service, with so many devices and CA certificates |
| `ca-unreadable` | `error`, and `remote` for a connection | the CA file could not be read: at a client's CONNECT (the connection is closed without a CONNACK) or when a list arrived (connections are verified at the next list) |
| `certificate-unreadable` | `error` | the server certificate's files could not be used; the one last read is shown |
| `stopped` | | the broker ended |
