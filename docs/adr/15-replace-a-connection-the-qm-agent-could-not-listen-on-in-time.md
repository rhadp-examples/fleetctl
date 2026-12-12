# 15. Replace a connection the QM agent could not listen on in time

Status: accepted (2026-12-12, repair of issue #20, package
`10_device_reconcile`)

## Context

The QM agent registers its one listener, for `fleet/<did>`, on every
connection to the broker, and gives the broker 5 s to take the subscription
([ADR 14](14-report-and-reconcile-over-the-devices-one-topic-pair.md)). A
registration that failed was tried again 5 s later on the same connection.

`up-transport-mqtt5` 0.4.0 notes a listener in its registry before it awaits
the broker's SUBACK, and takes the note back only when the subscription
fails. A registration that is cut off while it waits leaves the note: the
next registration for the same topic filter finds it and returns without
sending a SUBSCRIBE. The Paho client does not send the first one again
either. A test with a broker that keeps the device's first SUBSCRIBE to
itself showed it: the second registration succeeded, nothing was subscribed,
the request for the desired state ended as `desired-state-unavailable` with
`no-answer`, and the device would have heard no nudge until something else
ended the connection.

## Decision

- A connection on which the registration of the listener was cut off at its
  limit is given up: the QM agent retires it as it retires a lost one
  ([ADR 12](12-reconnect-to-the-broker-in-the-qm-agent-not-in-the-mqtt-transport.md)),
  logs `broker-unreachable` with the reason `not-listening`, and connects
  anew 1 s later, as after a connection that was lost. The new connection
  is a new transport with an empty registry.
- A registration that failed for another reason (the broker refused the
  subscription, the client said it could not send) is still tried again
  after 5 s on the same connection: the transport took its note back.
- The copy of the transport in `third_party` is not changed for this
  ([ADR 13](13-build-the-mqtt-transport-from-a-copy-that-checks-the-brokers-name.md)
  keeps it to one change).

## Consequences

- The connection that is given up is still up when it is retired. Nothing
  of its transport runs any more, so it does not connect again; the broker
  closes it when the new connection arrives under the same client id, and
  the transport is freed 30 s later.
- A message that the broker did not take within its 5 s does not give the
  connection up: only the listener does. A send leaves nothing behind in
  the transport.
- A broker that takes connections and never acknowledges a subscription is
  connected to again about every 6 s, the 5 s of the limit and the 1 s
  after it: a connection that was made resets the waits. Each round logs
  `connected` and then `broker-unreachable` with `not-listening`.
