# 12. Reconnect to the broker in the QM agent, not in the MQTT transport

Status: accepted (2026-12-12, package `09_device_link`); what it says of the
broker's name is replaced by
[ADR 13](13-build-the-mqtt-transport-from-a-copy-that-checks-the-brokers-name.md)

## Context

The QM agent holds the device's connection to the broker with
`up-transport-mqtt5` 0.4.0, which is the Paho MQTT C client under the Rust
crate `paho-mqtt` 0.13. The package asks three things of that connection that
the transport does not give:

- **Its own waits.** A broker that cannot be reached is tried again after
  1 s, 2 s, 4 s and so on, up to `--retry-cap-seconds`. The transport
  reconnects by itself the moment a connection is lost, in a task it spawns
  on the runtime it was made on, with waits of its own (0.5 s to 10 s, with
  jitter), for ever, and offers no way to stop that task or to turn it off.
- **Why an attempt failed.** A device the broker refuses as not authorized
  counts as not enrolled. The transport's reconnect logs its failures at
  debug level and tells nobody. `Mqtt5Transport::connect` returns the
  client's error as text, `Failed to connect to MQTT broker: <error>`, and
  `paho-mqtt` has no name for an MQTT 5 reason code in a CONNACK: it reads
  the code as an MQTT 3 return code, of which there are six, and calls
  everything else `Failure`. A broker that could not be reached is
  `TcpTlsConnectFailure`, `TcpConnectTimeout` or `SocketError(..)`.
- **That the broker is who the address says.** The transport's
  `SslOptions::enable_hostname_verification` sets the client's
  `enableServerCertAuth`, which verifies the certificate's chain. The
  client's check of the certificate's names against the address is another
  option (`verify`), which the transport does not set and does not let its
  caller set.

One more thing was found by a hang. The Paho client is freed with the last
reference to it. Each attempt to connect holds a reference until the client's
own thread has called back with the outcome, and a client freed on that
thread waits for a lock the thread holds: from then on no MQTT client of the
process connects again. A transport that is dropped while its own reconnect
is under way, or in the instant after a failed attempt was reported, can
leave that reference the last.

## Decision

- The QM agent owns the reconnect (`crates/qm-agent/src/broker.rs`). Every
  connection is a new `Mqtt5Transport` on a Tokio runtime of its own, with
  one worker thread. The agent looks every 250 ms at
  `Mqtt5Transport::is_connected`, and when the connection is lost it ends
  that runtime, and with it the transport's reconnect task, logs
  `broker-unreachable`, waits, and connects with a new transport.
- A transport is never dropped where it stops being used. It is retired
  (`Connection::retire`): its runtime is ended, and the transport is freed
  30 s later on a blocking thread, when no attempt of its own can still end.
  This holds for a lost connection and for a failed attempt alike.
- A failed `connect` whose error is `Failure` is a refusal by the broker and
  is logged as `broker-refused`; every other error is `broker-unreachable`
  with the error's text. Every reason a broker gives in a CONNACK counts as
  a refusal, not Not authorized alone.
- The broker's certificate is verified under the stored CA certificates
  only: with a trust store the client loads no other certificate. Its names
  are not compared with the broker's address.

## Consequences

- Whatever uses the transport later, to send or to listen, takes it from the
  connection the agent holds and must expect a new transport after every
  reconnect: listeners are registered again on each. It never drops a
  transport itself.
- The transport's own first attempt after a loss cannot be stopped. Should
  it connect while the agent's new connection is up, the broker closes the
  older of the two, the agent sees a lost connection and connects again; the
  retired transport is freed within 30 s.
- A lost connection is seen up to 250 ms late, and one that the transport
  restored within that time is not seen at all: nothing is logged, and the
  connection is the transport's.
- A broker that answers a CONNECT with a reason other than Not authorized,
  such as Server busy, is logged as `broker-refused` too, and the device
  then looks at its seed's token as a refused device does. A new token is
  the only thing that changes what it does.
- A server with a certificate for server authentication under the fleet's
  CA is taken for the broker whatever name the certificate holds. The CA
  issues such certificates to the fleet service and to the broker only; a
  device's certificate is for client authentication, and whether the client
  refuses one as a server's was not tried. Closing this needs a transport
  that sets the client's `verify`, or the Paho client used without the
  transport.
- The transport's build script asks a Docker daemon for the image
  `eclipse-mosquitto:2.0` wherever a Docker socket is found, and builds
  `testcontainers` for that. Without a socket it says so and goes on.
- Building the workspace needs a C compiler, CMake and Perl, for the Paho C
  client and the OpenSSL it is linked with (`device/Containerfile` installs
  them).
