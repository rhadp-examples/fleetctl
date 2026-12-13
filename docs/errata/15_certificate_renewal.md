# 15_certificate_renewal: where the code differs from the package's text

The package's requirements and what the code does differ in these points.
[ADR 23](../adr/23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)
records the decisions.

**The three Certificates.** The package has the fleet service ask
cert-manager for three Certificates at the overlap's end, `fleetd-tls` among
them. The manifests hold no such Certificate: the route's certificate is
written by cert-manager's openshift-routes controller. The fleet service
asks for `fleetd-broker` and `fleetd-broker-client`
(`FLEETD_SERVER_CERTIFICATES`), and nothing issues the route's certificate
anew.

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

**Messages beside a status.** `wrong-device`, `signer-unavailable` and
`renewal-in-flight` are the payload `{"message": …}` of the response, as
`not-entitled` is.
