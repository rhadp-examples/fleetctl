# The MQTT broker

Enrolled devices and the fleet service meet at an MQTT 5 broker, which
`fleetd broker` runs ([cli.md](cli.md#fleetd)). `fleetd local up` starts it
beside the local fleet service on port 8883; on OpenShift it is part of the
manifests, reached by the fleet service through a Service and by devices
through a passthrough route ([openshift.md](openshift.md)). This version
sets the connection up and decides who may use it; no message of the fleet
is sent over it yet.

## Who is admitted

A client is who its TLS client certificate says it is. The certificate must
be valid under a CA of the file `FLEETD_CA_CERT_FILE` names, which the broker
reads anew for each connection, or under a CA the fleet service named in its
last list (`cas`, below), and its common name is the client's name:

- `fleet-service` is the fleet service. It may publish and subscribe
  everywhere.
- Any other common name is the DID of a device. A device is admitted only
  while its DID is in the list of enrolled devices the fleet service last
  published (below). Before the first list no device is admitted.

Only MQTT 5 clients are admitted. A connection that is not admitted is
refused in one of two ways, and logged with its reason:

| Reason | The client | What the client sees |
|---|---|---|
| `no-certificate` | showed no certificate | the TLS session fails |
| `untrusted` | showed a certificate that is under none of the CAs | CONNACK with the reason Not authorized (0x87) |
| `expired` | showed a certificate under one of the CAs that is not valid now | CONNACK with the reason Not authorized (0x87) |
| `no-device-list` | is a device, and the fleet service has published no list yet | CONNACK with the reason Not authorized (0x87) |
| `not-enrolled` | is a device whose DID is not in the list | CONNACK with the reason Not authorized (0x87) |
| `too-many-clients` | is a device, and 10 000 clients are connected | CONNACK with the reason Server busy (0x89) |

With TLS 1.3 a client learns of a failed session at its first read, not
from the handshake. A certificate is verified at the CONNECT, not in the TLS
handshake, so that a device learns that it was refused and not merely that
the connection failed
([ADR 23](adr/23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)):
whoever shows some certificate completes the handshake and is refused at its
first packet. When the CA file cannot be read at a CONNECT, no certificate
can be verified: the broker logs `ca-unreadable` and ends the connection
without a CONNACK. A client sees a connection that failed, not a refusal: a
CONNACK that does not admit it, whatever its reason, reads to the QM agent
as a refusal of its certificate.

The broker reads its server certificate and key from their files for each
connection: a certificate issued anew is shown without a restart. Files
that cannot be used leave the certificate last read, logged
`certificate-unreadable`.

## Topics

A message goes from a source to a sink and is published on
`<source>/<sink>`, as uProtocol's MQTT 5 transport does for a connection
that leaves the device. A device's name is its DID and the fleet service's
is `fleet`:

| Who | May publish on | May subscribe to |
|---|---|---|
| the device `<did>` | `<did>/fleet` | `fleet/<did>` |
| the fleet service | every topic | every filter |

Anything else a device tries is refused, logged with the reason
`not-your-topic`, and changes nothing else: a publication reaches no
subscriber and, sent with QoS 1, is answered with Not authorized; a
subscription is answered with Not authorized and delivers nothing; the device
stays connected. A device's will on another topic is dropped when it
connects.

## Limits

An enrolled device is admitted, not trusted, so what a client can make the
broker hold has an end:

- A packet may be 1 MiB at most, which the CONNACK tells (Maximum Packet
  Size). The connection of a client that sends a larger one is closed
  before the packet is read, and logged as `disconnected` with the reason
  `packet-too-large`. The list of enrolled devices is one packet: about
  29 000 DIDs fit.
- The session of a client that disconnected is kept for an hour at most,
  and only when the client asked for it; a client that asks for longer is
  told the hour in the CONNACK.
- 10 000 clients may be connected at once. A device beyond that is refused
  until another client has left; the fleet service is always admitted, so
  that it can take a device off the list.

## The list of enrolled devices

The fleet service publishes the DIDs of all devices it holds, and the CA
certificates clients are admitted under, on `fleet/broker`, retained, with
QoS 1:

```json
{"devices": ["0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"],
 "cas": "-----BEGIN CERTIFICATE-----\n…-----END CERTIFICATE-----\n"}
```

The DIDs are in ascending order: exactly the devices `fleetctl device list`
prints. `cas` is PEM: every CA the fleet service trusts, which during an
overlap is the new CA and the old one
([enrollment.md](enrollment.md#replacing-the-ca)), and the CA it recorded as
current until it has seen that its file holds another. The broker admits a
certificate under a CA of its file or of `cas`; a list without `cas`, or
with an empty one, leaves the file alone. When a list arrives, the broker
compares the CAs of its file, as it is then, together with those of the list
with what the two were when the list before arrived. When they differ, it
verifies every connected device again and closes the connection of each
whose certificate is under none that are left (`disconnected`, reason
`untrusted` or `expired`); such a device is refused from then on, and keeps
its session, since it is enrolled still. So a changed file has the
connections verified at the next list too, and the first list after a start
always does. A CA file that cannot be read when a list arrives is logged as
`ca-unreadable`; nobody is verified for that list, and the next list
verifies whatever its CAs are. The
fleet service's own connection is not closed for its CA. The
broker takes the list from the fleet service only, admits the devices it
names, and disconnects a connected device that is no longer in it, with the
reason Not authorized, within 2 s. That is how a deleted device loses its
connection: `fleetctl device delete <did> --confirm` removes the device, the
fleet service publishes the list without it, and the broker drops it and
refuses it from then on. With its place in the list a device loses what it
had at the broker: its sessions, with their subscriptions and the messages
kept for them, and the message retained on `<did>/fleet`. A payload that is
not such a list, or whose `cas` is not PEM certificates alone, is refused
(reason `invalid-device-list`) and the list before it stays.

The broker keeps the list in memory. After a restart it admits no device
until the fleet service has connected again and published. During an overlap
the broker's file then holds the new CA alone, the fleet service's client
certificate is still under the old one, and the fleet service is refused. A
fleet service that asks cert-manager then has that certificate issued anew
and is admitted with it
([openshift.md](openshift.md#replacing-the-ca),
[ADR 24](adr/24-issue-the-fleet-services-client-certificate-anew-when-the-broker-refuses-it-in-an-overlap.md));
without cert-manager nobody replaces the CA.

## The fleet service's side

`fleetd serve` connects to the broker when `FLEETD_BROKER_URL` names it
(`tls://host:port`), with the client certificate of
`FLEETD_BROKER_CLIENT_CERT_FILE` and `FLEETD_BROKER_CLIENT_KEY_FILE`, and
verifies the broker under every CA it trusts: those of `FLEETD_CA_CERT_FILE`
and, during an overlap, the old one. It publishes the list whenever it
connects, within 5 s of an approval or a deletion, and when the CAs it
trusts change; a change made while it is not connected is in the list of the
next connection.

On every connection it subscribes to `+/fleet`, before it publishes the
list (until it has, the status says `unreachable` and no nudge is sent), and takes the uProtocol messages the devices send there: a device's
inventory, a device's request for its desired state, and a device's response
to a nudge ([device.md](device.md#the-inventory),
[desired-state.md](desired-state.md#delivering-it-to-the-device)). It writes
and reads them as `up-transport-mqtt5` 0.4.0 does in its off-vehicle mode
(`internal/uplink`). A publication that is none of these is dropped: nothing
is stored, nothing is answered, and the device's next message is taken as
any other.

The fleet service does not depend on the broker. While the broker cannot be
reached it answers its REST API, the MCP server and `/readyz` as always, and
tries again after 1 s, 2 s, 4 s and so on, at most every 60 s. Its log says
what happens, as JSON lines with the field `event` and the broker's address
in `broker`:

| Event | Level | Meaning |
|---|---|---|
| `broker-connected` | info | the connection is up |
| `broker-unreachable` | warning | an attempt failed or the connection was lost; `error` says why |
| `broker-list-published` | info | the list was published; `devices` is how many it names |
| `broker-list-not-published` | warning | the list could not be published and is tried again; `error` says why |
| `broker-not-subscribed` | warning | the subscription to `+/fleet` failed; `error` says why |
| `message-dropped` | warning | a publication was dropped; `topic` is where it arrived, `reason` why, and `error` what was wrong |
| `message-not-sent` | warning | a message to a device could not be published; `topic` and `error` say which and why |

The reasons of `message-dropped`:

| `reason` | The publication |
|---|---|
| `not-uprotocol` | has no user property `uP` = `1` |
| `invalid-id`, `invalid-type`, `invalid-source`, `invalid-sink`, `invalid-attributes` | lacks that attribute, or holds one that is malformed or that its message type does not allow |
| `source-mismatch`, `sink-mismatch` | names a source or a sink authority other than the one its topic names |
| `unknown-sink` | is for an entity or a version of `fleet` that the fleet service is not |
| `unexpected-type` | is of a type its sink does not take, is for a resource the fleet service does not have, or is a response nothing waits for, as one to a nudge that expired |
| `unknown-source` | is from a resource of the device that does not send such a message |
| `too-large` | is an inventory of more than 256 KiB |
| `not-an-object` | is an inventory that is no JSON object, or is not UTF-8 |
| `did-mismatch` | is an inventory whose `did` is not the DID it was sent under |
| `unknown-device` | is an inventory of a DID no device has |
| `not-stored`, `not-read` | could not be worked in: the database did not take the inventory, or did not give the desired state |

`FLEETD_BROKER_PUBLIC_URL` is the broker's address as devices reach it. The
fleet service tells it to a device in the approved outcome of its enrollment
request, as `broker_url` ([enrollment.md](enrollment.md)).

## The device's side

The QM agent connects with the certificate it was issued, once it has one
([device.md](device.md#the-connection-to-the-broker)). It publishes its
inventory, its requests for the desired state, for a feature and for a new
certificate, and its responses to nudges on `<did>/fleet`, and subscribes to
`fleet/<did>` for the fleet service's answers, its nudges and its word to
renew.

## The log

The broker writes one JSON object per line to stderr, each with `time`,
`level` and `event`:

| Event | Fields | Meaning |
|---|---|---|
| `listening` | `address` | the broker accepts connections |
| `connected` | `common_name`, `remote`, and `did` for a device | a client was admitted |
| `refused` | `common_name` where there is one, `reason`; for a topic also `did`, `action` (`publish`, `subscribe` or `will`) and `topic` | a connection, a publication, a subscription or a list was refused |
| `disconnected` | `common_name`, `remote`, `did` for a device, and a `reason` when the broker ended the connection: `not-enrolled`, `untrusted`, `expired` or `packet-too-large` | a client's connection ended; with `not-enrolled`, a device was dropped because it left the list; with `untrusted` or `expired`, because its certificate is under no CA that is left |
| `device-list` | `devices`, `cas` | a list arrived from the fleet service, with so many devices and CA certificates |
| `ca-unreadable` | `error`, and `remote` for a connection | the CA file could not be read: for a client's CONNECT, whose connection is ended without a CONNACK, or when a list arrived, whose connections are verified at the next list |
| `certificate-unreadable` | `error` | the server certificate's files could not be used for a connection; the one last read is shown |
| `stopped` | | the broker ended |
