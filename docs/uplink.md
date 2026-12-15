# The uplink: how the app agent talks to the fleet service

Once a device is enrolled, everything between it and the fleet service goes
over one connection: the app agent's MQTT 5 connection to the broker. The
device reports its inventory and asks for its desired state, a feature or a
new certificate. The fleet service answers, nudges the device when its
desired state changes, and tells it to renew its certificate. All of it is
uProtocol messages, carried as MQTT publications on the device's one pair
of topics.

Read this page if you troubleshoot a device that is enrolled but does not
take its desired state, if you change the app agent or the fleet service's
side of the conversation, or if you want to know exactly what goes over the
wire. Whom the broker admits and why, and the fleet service's side of the
connection, are in [broker.md](broker.md). What the device does with what it
receives is in [device.md](device.md#the-app-agent). Before enrollment the
app agent talks to the fleet service over HTTPS instead
([enrollment.md](enrollment.md)). The link between the app agent and the
host agent is in [hostlink.md](hostlink.md).

## Contents

- [At a glance](#at-a-glance)
- [The connection](#the-connection): address, identity, TLS and MQTT
  settings.
- [Topics and addresses](#topics-and-addresses): the topic pair and the
  uProtocol URIs.
- [The messages](#the-messages): the six kinds of message, with payloads
  and time limits.
- [The wire format](#the-wire-format): how a uProtocol message becomes an
  MQTT publication.
- [A connection's life](#a-connections-life): connect, listen, catch up,
  reconnect.
- [Requests and answers](#requests-and-answers): how the agent matches
  answers and answers nudges.
- [Renewing the certificate](#renewing-the-certificate): switching the
  connection to new files.
- [While the device is offline](#while-the-device-is-offline)
- [Troubleshooting the uplink](#troubleshooting-the-uplink)

## At a glance

```mermaid
sequenceDiagram
    participant Q as app-agent (DID)
    participant B as MQTT broker
    participant F as fleetd
    Q->>B: CONNECT (client id DID, client certificate)
    B-->>Q: CONNACK
    Q->>B: SUBSCRIBE fleet/DID
    Q->>F: request: desired state (on DID/fleet)
    F-->>Q: response: the desired state (on fleet/DID)
    Q->>F: notification: inventory
    Note over Q,F: then, as things happen
    F->>Q: request: nudge (reconcile)
    Q-->>F: response: empty, at once
    Q->>F: request: desired state
    F-->>Q: response: the desired state
    Q->>F: notification: inventory (on change, at least every 60 s)
```

- **One outbound connection** from the device, which it keeps. The device
  listens on nothing.
- **One pair of topics**: the device publishes on `<did>/fleet` and
  subscribes to `fleet/<did>`.
- **uProtocol messages**: notifications, requests and responses, with JSON
  payloads.
- **Either side asks.** The device asks for its desired state, a feature or
  a certificate. The fleet service asks the device to reconcile (a nudge).
- **The device catches up on every connection.** Nothing is queued for it
  while it is away; it asks for its desired state and sends its inventory
  each time it connects.

## The connection

| Setting | Value |
|---|---|
| broker address | `broker_url` from the device's approval ([enrollment.md](enrollment.md)), stored in the file `broker` of the state directory; `tls://`, `ssl://` or `mqtts://` with a host and port |
| protocol | MQTT 5, through uProtocol's MQTT 5 transport (`up-transport-mqtt5` 0.4.0) in its off-vehicle mode |
| client id | the device's DID |
| client certificate | `device.crt` and `device.key` of the state directory (`/var/lib/app-agent`); its common name is the DID |
| trusted CAs | `ca.crt` of the state directory and nothing else, not even the system's CAs |
| broker name | the broker's certificate must name the host of `broker_url` ([ADR 13](adr/13-build-the-mqtt-transport-from-a-copy-that-checks-the-brokers-name.md)) |
| clean start | on: nothing of an earlier session is kept |
| QoS | 1 for every publication, so the agent knows whether the broker took it |

The broker identifies the device by its certificate alone: the common name
is the DID, and the DID decides which topics the device may use
([broker.md](broker.md#who-is-admitted)). That is why no message the device
sends names the device in its payload to prove who it is.

Each connection is a new transport, with its own runtime, and ends with
everything that transport started. The agent, not the transport, decides
when to connect again
([ADR 12](adr/12-reconnect-to-the-broker-in-the-app-agent-not-in-the-mqtt-transport.md)).

## Topics and addresses

A message is published on `<source authority>/<sink authority>`. The
device's authority is its DID; the fleet service's is `fleet`. So a device
uses two topics:

| Direction | Topic |
|---|---|
| device to fleet service | `<did>/fleet` |
| fleet service to device | `fleet/<did>` |

The broker refuses any other topic for a device
([broker.md](broker.md#topics), [ADR 14](adr/14-report-and-reconcile-over-the-devices-one-topic-pair.md)).

Each end is a uProtocol entity, version 1:

| Entity | Authority | Entity id | Resources |
|---|---|---|---|
| fleet service | `fleet` | 1 | `0` takes inventories and responses; methods `1` desired state, `2` feature, `3` renewal; `0x8002` sends the word to renew |
| App agent | the DID | 2 (the same entity as on the [host link](hostlink.md)) | `0` sends requests and takes responses; method `1` reconcile; `0x8001` sends the inventory |

A URI is written `//<authority>/<entity>/<version>/<resource>` in hex, so
the device's inventory comes from
`//0123456789abcdef0123456789abcdef/2/1/8001`, and a request for the
desired state goes to `//fleet/1/1/1`.

## The messages

| Message | Type | From | To | Payload | Answer | Time limit |
|---|---|---|---|---|---|---|
| inventory | notification | device `0x8001` | fleet `0` | the inventory, a JSON object ([device.md](device.md#the-inventory)), at most 256 KiB | none | none |
| desired state | request | device `0` | fleet method `1` | none | the desired state ([desired-state.md](desired-state.md)) | 5 s |
| feature | request | device `0` | fleet method `2` | `{"feature": "<name>"}` | `{"state": "granted"}`, or `PERMISSION_DENIED` for a feature the desired state does not name | 5 s |
| renewal | request | device `0` | fleet method `3` | `{"csr": "<PEM>"}`, a certificate request for a new key that names the DID | `{"certificate": "<PEM>", "ca_certificates": "<PEM>"}` | `--renewal-limit-seconds`, 60 s |
| nudge | request | fleet `0` | device method `1` | none | an empty response, at once | 300 s, or what `fleetctl device update --now` asks for |
| renew | notification | fleet `0x8002` | device `0` | `{"renew": true}` | none | none |

A failed request is answered with a response whose status is the error's
code, such as `PERMISSION_DENIED` or `INTERNAL`. The app agent logs it as
`status-<CODE>` in the event of the request that failed.

When each message is sent:

- **Inventory:** when a connection begins, whenever its content differs
  from the last one sent over that connection, and at least every
  `--inventory-interval-seconds` (60 s).
- **Desired state:** when a connection begins, when a nudge arrives, after
  a feature is granted, and when none was asked for in
  `--reconcile-interval-seconds` (900 s).
- **Feature:** when a feature's signal turns on and the device does not
  have the feature ([device.md](device.md#features)).
- **Renewal:** when fewer than 30 days are left on the certificate (checked
  at each connection and hourly), and at once on the word to renew.
- **Nudge:** when a device's desired state gets a new change number, when
  an operator decides on a change the device holds back, and on
  `fleetctl device update <did> --now` ([desired-state.md](desired-state.md#delivering-it-to-the-device)).
- **Renew:** when the fleet service wants the device on a new certificate,
  such as during a CA replacement ([enrollment.md](enrollment.md#renewing-a-certificate)).

## The wire format

The fleet service writes and reads publications exactly as the device's
transport does. A uProtocol message becomes one MQTT 5 publication:

| uProtocol | MQTT 5 |
|---|---|
| version | user property `uP` = `1`; a publication without it is not uProtocol |
| message id | user property `1`, a UUID of version 7 |
| type | user property `2`: `up-not.v1`, `up-req.v1` or `up-res.v1` |
| source, sink | user properties `3` and `4`, each a URI as above |
| priority | user property `5`; requests and responses are at least `CS4` |
| time to live | Message Expiry Interval, in seconds rounded up; user property `6` in ms when it is not whole seconds |
| the request a response answers | Correlation Data, the request's 16-byte id |
| status of a failed response | user property `8`, with a payload that may say why |
| payload format | Content Type, `3` for JSON |
| payload | the payload |

The fleet service drops a publication on `+/fleet` that is not such a
message, or whose source does not match its topic; the reasons are in
[broker.md](broker.md#the-fleet-services-side).

## A connection's life

```mermaid
stateDiagram-v2
    state "connecting" as connecting
    state "subscribing to fleet/DID" as listening
    state "connected" as up
    state "waiting (back-off)" as waiting
    state "refused: not enrolled" as refused
    [*] --> connecting
    connecting --> listening: CONNACK success
    connecting --> waiting: unreachable, TLS fails
    connecting --> refused: CONNACK refuses
    listening --> up: SUBACK within 5 s
    listening --> waiting: no SUBACK in 5 s (not-listening)
    up --> waiting: connection lost
    waiting --> connecting: after 1 s, 2 s, 4 s ... up to 300 s
    refused --> connecting: keeps trying with back-off
    refused --> [*]: the seed holds a new token: enroll anew
```

1. **Connect.** The agent connects with its stored files. It logs
   `connected` when the broker admits it.
2. **Listen.** It subscribes to `fleet/<did>` with one listener for
   everything the fleet service sends. The broker has 5 s to acknowledge
   the subscription. If it does not, the agent gives up the connection and
   connects again 1 s later, logged `broker-unreachable` with
   `not-listening`: on that connection a second subscription could be
   silently skipped
   ([ADR 15](adr/15-replace-a-connection-the-app-agent-could-not-listen-on-in-time.md)).
   A subscription the broker refuses is tried again 5 s later on the same
   connection.
3. **Catch up.** Once it listens, the agent asks for its desired state
   (logged with `why` `connected`) and checks its certificate. The
   inventory goes out as soon as the connection begins.
4. **Run.** From then on, messages flow as [above](#the-messages).
5. **Reconnect.** When the connection is lost or cannot be made, the agent
   logs `broker-unreachable` and tries again after 1 s, 2 s, 4 s and so on,
   up to `--retry-cap-seconds` (300 s). Every connection repeats steps 2
   and 3.

**When the broker refuses the device** with a CONNACK, the device counts as
not enrolled: the operator deleted it, or its certificate is under a CA the
broker no longer trusts. The agent logs `broker-refused`, keeps its key and
certificate, keeps trying with back-off, and looks at its seed every 10 s. A
seed with a new token ends the connection loop, and the device enrolls
anew.

## Requests and answers

Everything the fleet service sends arrives at the one listener, which sorts
it:

- **A response** is matched to the request that waits for it by the
  request's id. Only one request for the desired state or for a feature
  waits at a time; a renewal request waits beside it.
- **A nudge**, a request to the device's method `1`, is answered at once
  with an empty response, before the agent asks for anything. That response
  is how the fleet service knows the device heard it. The agent logs
  `nudged`, then asks for its desired state.
- **The word to renew**, a notification from the fleet service's
  `0x8002` with `{"renew": true}`, starts a renewal.
- **Anything else**, a response nothing waits for included, is dropped
  and logged as `message-dropped` with `unexpected-message`.

The broker has 5 s to take each message the agent sends. The 5 s limit on
an answer counts from when the broker took the request. A request that
fails or gets no answer is logged (`desired-state-unavailable`, for
example) and is not repeated at once: the next nudge, connection or
interval asks again.

## Renewing the certificate

A renewal changes the files the connection is made with, so it changes the
connection:

```mermaid
sequenceDiagram
    participant Q as app-agent
    participant B as broker
    participant F as fleetd
    Q->>F: renewal request {"csr": ...} (old connection)
    F-->>Q: {"certificate", "ca_certificates"}
    Note over Q: write device.key.next, device.crt.next, ca.crt.next
    Q->>B: disconnect, connect with the new files
    alt the broker admits the new certificate
        Note over Q: the new files replace the old ones
    else refused, or no answer
        Q->>B: connect with the old files
        Note over Q: the new files are removed; try again later
    end
```

The agent keeps the new files only once the broker admits them, so a device
is never left with a certificate the broker refuses. From then on it trusts
exactly the CAs of the answer. Details, events and failure reasons are in
[device.md](device.md#renewing-the-certificate) and
[enrollment.md](enrollment.md#renewing-a-certificate)
([ADR 23](adr/23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)).

## While the device is offline

- **Nothing waits for the device.** The agent connects with clean start
  and keeps no session at the broker, so a message for it while it is away
  reaches nobody. A nudge has a time to live (`--ttl`, 300 s by default),
  but a nudge sent while the device is offline is lost; the fleet service
  sends none at all while it is itself not connected to the broker.
- **The device catches up instead.** Each connection begins with a request
  for the desired state and an inventory, so a device that was away gets
  whatever changed and reports where it stands.
- **The device keeps working.** It applies the desired state it last took
  in, stored in `desired.json`, until the fleet service answers again
  ([device.md](device.md#the-desired-state)).
- **Nothing is sent while there is no connection.** An inventory is not
  queued: the next connection sends a fresh one. A request without a
  connection fails at once with `not-connected`.

## Troubleshooting the uplink

Start with the broker side ([broker.md](broker.md#when-a-device-does-not-connect))
when the device never connects. Once it does connect:

| Symptom | Look for |
|---|---|
| connects again every few seconds | `broker-unreachable` with `connection-lost` or `not-listening` in the app agent's log; `disconnected` with a reason in the broker's |
| online, but does not take a new desired state | `desired-state-unavailable` in the app agent's log: `no-answer` (the fleet service did not answer in 5 s), `status-<CODE>` (it refused), `not-connected`; in the fleet service's log `message-dropped` for the device's topic |
| `fleetctl device update <did> --now` does not report the nudge as `acknowledged` | `nudged` missing in the app agent's log: the device is not subscribed (see `not-listening`) or not connected; `nudge-not-acknowledged` if it could not send its response |
| the inventory is stale | `message-dropped` in the fleet service's log with `too-large`, `not-an-object` or `did-mismatch` |
| a feature is not installed | `PERMISSION_DENIED` for the feature request: the device's desired state does not name it |
| the certificate is not renewed | `renewal-failed` and its `reason` ([device.md](device.md#renewing-the-certificate)) |

On the device, the app agent's log is
`qmc exec -- journalctl -b -o cat -u app-agent`; its events for the
connection, the desired state and renewal are listed in
[device.md](device.md#the-connection-to-the-broker).
