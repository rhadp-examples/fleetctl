# 13. Build the MQTT transport from a copy that checks the broker's name

Status: accepted (2026-12-12, repair of issue #17, package `09_device_link`)

## Context

[ADR 12](12-reconnect-to-the-broker-in-the-qm-agent-not-in-the-mqtt-transport.md)
left the device with a broker it knew by its CA only: a server with any
certificate for server authentication under the fleet's CA was taken for the
broker, at any address. A device whose stored address named such a server
finished the TLS session with it and sent its MQTT CONNECT, the DID in it.

The Paho client compares a certificate's names with the address it connects
to when its `verify` option is set, and `paho-mqtt` has a setter for it.
`up-transport-mqtt5` 0.4.0 builds the client's TLS options by itself, sets
`enable_server_cert_auth` from its own `enable_hostname_verification` and
never `verify`, and gives its caller no other way in. The crate's repository
does the same at the time of this decision, so no release and no revision
can be depended on instead.

The client has a weakness of its own there. It compares the names with what
stands before the last colon of the address, and for an IPv6 address in
brackets that includes the opening bracket, which no certificate names.

## Decision

- The workspace builds `up-transport-mqtt5` from
  `third_party/up-transport-mqtt5`, the crate as published, 0.4.0, with one
  change: where it sets `enable_server_cert_auth`, it sets `verify` to the
  same value. A `[patch.crates-io]` entry in the root `Cargo.toml` puts the
  copy in the published crate's place. The directory is no member of the
  workspace: `make check` builds it and does not format, lint or test it.
- The QM agent refuses a broker whose certificate does not name the host or
  the address it connects to, as it refuses one under another CA: the TLS
  session ends before anything of MQTT is sent, and the agent logs
  `broker-unreachable` with the reason `connect`.
- The agent names an IPv6 address with a port to the client without its
  brackets (`tls://[fd00::2]:8883` as `ssl://fd00::2:8883`). The client takes
  what follows the last colon for the port either way.

## Consequences

- A broker's certificate must name the address the fleet service tells the
  devices. `fleetd local up` and the OpenShift manifests already issue it
  so: the first for the device address, the second for the host of the
  broker's route.
- The copy goes when a release of the crate sets `verify`, or lets its
  caller set it: the `[patch.crates-io]` entry and the directory are removed
  together, and the test of the refusal says whether the release does it.
  Changed by
  [ADR 44](44-tell-a-brokers-refusal-from-a-failure-on-the-device-by-the-clients-code.md):
  the copy also gives a refusing CONNACK's reason code, and goes only when a
  release does that as well.
- A newer version of the crate is taken by replacing the copy and making the
  change again; the comment at the change says what it is.
- The device image's build copies `third_party` beside `crates`
  (`device/Containerfile`).
- The copy holds the crate's sources, examples, build script and licence
  files, and not its `up-spec` directory, which nothing of the build reads.
- An IPv6 address without a port, in brackets, is still compared with its
  bracket and refused. The fleet service names the broker with its port.
