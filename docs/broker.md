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
reads anew for each connection, and its common name is the client's name:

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
| `untrusted` | showed a certificate that is not under the CA | the TLS session fails |
| `expired` | showed a certificate under the CA that is not valid now | the TLS session fails |
| `no-device-list` | is a device, and the fleet service has published no list yet | CONNACK with the reason Not authorized (0x87) |
| `not-enrolled` | is a device whose DID is not in the list | CONNACK with the reason Not authorized (0x87) |
| `too-many-clients` | is a device, and 10 000 clients are connected | CONNACK with the reason Server busy (0x89) |

With TLS 1.3 a client learns of a failed session at its first read, not
from the handshake.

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

The fleet service publishes the DIDs of all devices it holds on
`fleet/broker`, retained, with QoS 1:

```json
{"devices": ["0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"]}
```

in ascending order: exactly the devices `fleetctl device list` prints. The
broker takes the list from the fleet service only, admits the devices it
names, and disconnects a connected device that is no longer in it, with the
reason Not authorized, within 2 s. That is how a deleted device loses its
connection: `fleetctl device delete <did> --confirm` removes the device, the
fleet service publishes the list without it, and the broker drops it and
refuses it from then on. With its place in the list a device loses what it
had at the broker: its sessions, with their subscriptions and the messages
kept for them, and the message retained on `<did>/fleet`. A payload that is
not such a list is refused (reason `invalid-device-list`) and the list
before it stays.

The broker keeps the list in memory. After a restart it admits no device
until the fleet service has connected again and published.

## The fleet service's side

`fleetd serve` connects to the broker when `FLEETD_BROKER_URL` names it
(`tls://host:port`), with the client certificate of
`FLEETD_BROKER_CLIENT_CERT_FILE` and `FLEETD_BROKER_CLIENT_KEY_FILE`, and
verifies the broker under the CAs of `FLEETD_CA_CERT_FILE`. It publishes the
list whenever it connects and within 5 s of an approval or a deletion; a
change made while it is not connected is in the list of the next connection.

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

`FLEETD_BROKER_PUBLIC_URL` is the broker's address as devices reach it. The
fleet service tells it to a device in the approved outcome of its enrollment
request, as `broker_url` ([enrollment.md](enrollment.md)).

## The device's side

The QM agent connects with the certificate it was issued, once it has one
([device.md](device.md#the-connection-to-the-broker)).

## The log

The broker writes one JSON object per line to stderr, each with `time`,
`level` and `event`:

| Event | Fields | Meaning |
|---|---|---|
| `listening` | `address` | the broker accepts connections |
| `connected` | `common_name`, `remote`, and `did` for a device | a client was admitted |
| `refused` | `common_name` where there is one, `reason`; for a topic also `did`, `action` (`publish`, `subscribe` or `will`) and `topic` | a connection, a publication, a subscription or a list was refused |
| `disconnected` | `common_name`, `remote`, `did` for a device, and a `reason` when the broker ended the connection: `not-enrolled` or `packet-too-large` | a client's connection ended; with `not-enrolled`, a device was dropped because it left the list |
| `device-list` | `devices` | a list arrived from the fleet service |
| `ca-unreadable` | | the CA file could not be read for a connection |
| `stopped` | | the broker ended |
