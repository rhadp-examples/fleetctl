# 15_certificate_renewal: where the code differs from the package's text

The package's requirements and what the code does differ in these points.
[ADR 23](../adr/23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)
records the decisions.

**The three Certificates.** The package has the fleet service ask
cert-manager for three Certificates at the overlap's end, `fleetd-tls` among
them. The manifests hold no such Certificate: the route's certificate is
written by cert-manager's openshift-routes controller, from a Certificate
`fleetd-cert` that controller keeps. The fleet service asks for
`fleetd-broker` and `fleetd-broker-client` (`FLEETD_SERVER_CERTIFICATES`) and
for `fleetd-cert` (the route's name, `FLEETD_ROUTE`, and `-cert`), then
empties the route's certificate for the controller to fill it anew
([ADR 43](../adr/43-empty-the-route-for-its-certificate-to-be-filled-anew-when-an-overlap-ends.md)).

**Where a certificate is refused.** The broker refuses an untrusted or
expired certificate with a CONNACK (0x87), not in the TLS handshake; the
log's `refused` line and its reasons are as the package names them.

**The tests of the commands.** They are in `cmd/fleetctl`, not in
`internal/cli`.

**The request's limit and the overlap's length.** The QM agent has the
option `--renewal-limit-seconds`, and the fleet service the setting
`FLEETD_CA_OVERLAP`; the package fixes both (60 s, 30 days), which are the
defaults.

**Who is told to renew when an overlap starts.** The package says every
connected device. The fleet service sees no connections: it tells the
devices that reported within the last 180 s, and every other one with its
next inventory.

**An expired device's way back.** The package's check brings such a device
back with a new token alone. The fleet service answers a new enrollment of a
DID it still holds with 409: the operator deletes the device first, as the
package's own non-goals say.

**The actor of the told renewal.** The criterion names the fleet service;
it is the QM agent that renews.

**The fleet service's own certificate during an overlap.** The package keeps
it under the old CA for the whole overlap. It stays there unless the broker
refuses the fleet service during the overlap, as a broker does that was
started again and reads the new CA alone from its file: the fleet service
then asks cert-manager for `fleetd-broker-client` anew
([ADR 24](../adr/24-issue-the-fleet-services-client-certificate-anew-when-the-broker-refuses-it-in-an-overlap.md)).
The broker's own certificate stays under the old CA until the end.

**Messages beside a status.** `wrong-device`, `signer-unavailable` and
`renewal-in-flight` are the payload `{"message": …}` of the response, as
`not-entitled` is.
