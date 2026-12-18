# 44. Tell a broker's refusal from a failure on the device by the client's code

Status: accepted (2026-12-18). Changes the copy of
[ADR 13](13-build-the-mqtt-transport-from-a-copy-that-checks-the-brokers-name.md).

## Context

The app agent takes a connection the broker refused for a sign that the
device is no longer enrolled, or that a renewal's new certificate is not
taken: it looks at its seed for a new token, or gives the new certificate up
([ADR 23](23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)).
It knew a refusal by the error `paho-mqtt` gave it, `Failure`. The client
gives that error for two different things:

- an MQTT 5 CONNACK that refuses the connection, whatever its reason code
  (Not authorized, 135; Server busy, 137): the crate knows only the MQTT 3.1
  return codes 1 to 5 by name;
- an attempt that failed on the device before any broker answered: the
  broker's name could not be looked up, or the socket could not be made or
  connected at once. The C client returns -1 for these, which the crate
  turns into `Failure` as well.

On devices whose agent started before it had a name server, every attempt
failed so, and the agent logged `broker-refused` for 10 minutes and more
while the broker logged nothing at all. The troubleshooting steps then sent
the reader to a refusal that had never happened. During a renewal, the same
failure would have made the device give up a certificate that it was never
refused.

The crate gives the C client's code to the failure callback of
`AsyncClient::connect_with_callbacks`, and not in the error: the CONNACK's
reason code for a refusal, positive, and -1 for a failure of the client's
own. The transport `up-transport-mqtt5` calls `connect`, and gives its
caller the error as text only.

## Decision

- The workspace's copy of the transport connects with
  `connect_with_callbacks` and keeps the code its failure callback is given.
  A `Failure` with a positive code is given as `Refused(<code>)`; any other
  error as before, by its name. That is the copy's second change from the
  crate as published.
- The app agent takes `Refused(<code>)` alone for a refusal, and logs
  `broker-refused` with the reason code in `reason_code`. Every other failure
  of an attempt, `Failure` among them, is `broker-unreachable` with the
  reason `connect`.

## Consequences

- A broker that was not reached is never taken for one that refused: the
  device does not look at its seed for that, and a renewal does not give up
  its new certificate for it.
- `broker-refused` now always has a `refused` line in the broker's log
  beside it, at the broker the device reached.
- The copy goes when a release of the crate does both what ADR 13 needs and
  this: gives the reason code of a refusing CONNACK, or the failure
  callback's code, to its caller. The test of a name that cannot be looked
  up says whether a release does the second.
