# 24. Issue the fleet service's client certificate anew when the broker refuses it in an overlap

Status: accepted (2026-12-13, repair of issue 47, package
`15_certificate_renewal`)

## Context

During an overlap the broker's CA file holds the new CA alone, and the
broker knows the old one only from the fleet service's list, which it keeps
in memory. The fleet service's client certificate stays under the old CA
for the whole overlap
([ADR 23](23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)).
A broker that is started again during an overlap therefore refuses the
fleet service (`untrusted`), gets no list, and admits no device under either
CA, until someone runs `cmctl renew fleetd-broker-client`. The package does
not cover the case.

Three ways out were named when the gap was found: the broker keeps the CAs
it was told across a restart; the CA file keeps the old CA during an
overlap; the fleet service's client certificate is issued anew when the
overlap starts.

## Decision

**The fleet service asks for its own client certificate when the broker
refuses it during an overlap, and not before.** A CONNACK Not authorized
(0x87) for the fleet service's CONNECT has the fleet service look at its CA
file at once, since the broker may have read a new CA before it did, and,
while an overlap runs, ask cert-manager to issue the Certificate
`fleetd-broker-client` (`FLEETD_BROKER_CLIENT_CERTIFICATE`) anew, exactly
as it asks at the overlap's end. It asks at most once a minute, and not for
a Certificate that was issued since the new CA already. The connection's own
attempts go on with their back-off; the client certificate is read for each,
so the attempt after the Secret reached the pod is admitted, and the list
with both CAs follows.

**The broker's server certificate is not asked for.** A device that has not
renewed verifies the broker under the old CA alone. Only the broker
verifies the fleet service's client certificate, and the broker's file
always holds the new CA, so a client certificate under the new CA locks
nobody out.

Why not the others:

- The broker holds no state and has a read-only file system; keeping the
  CAs across a restart gives it a volume and a file whose content decides
  whom it trusts.
- cert-manager writes the Secret the CA file is; the fleet service has no
  right to it and should not get one.
- Issuing the client certificate at every overlap's start goes against the
  package for every overlap. Asking on a refusal goes against it only in
  the case it does not cover, and heals the broker's restart whenever it
  happens.

## Consequences

- After a refusal during an overlap the fleet service's client certificate
  is under the new CA while the broker's own is under the old one. This is a
  deviation from the package's text, which keeps both under the old CA
  ([errata](../errata/15_certificate_renewal.md)). At the overlap's end the
  client certificate counts as issued since the new CA and is not asked for
  again.
- From the broker's restart until cert-manager issued and the Secret
  reached the fleet service's pod, no device is admitted: a minute or two,
  the kubelet's delay included, in place of until an operator acts.
- A fleet service without cert-manager asks nobody. Locally nobody replaces
  the CA.
- A fleet service refused for another fault of its certificate during an
  overlap, an expired one, asks as well, which is the cure for that too.
  Outside an overlap a refusal asks nothing.
- A connection of the fleet service that drops after the overlap's end and
  before its certificate was issued anew is refused until the asking of ADR
  23, once a minute, has it issued: that was so before and stays.
- Like the asking at the overlap's end, this has not run on a cluster.
