# 23. Renew over the one connection and refuse certificates at the CONNECT

Status: accepted (2026-12-13, package `15_certificate_renewal`)

## Context

A device now replaces its certificate by itself over its connection to the
broker, and the fleet service runs an overlap of 30 days when cert-manager
replaces the CA: both CAs count, every device is told to renew, and at the
end the old CA is dropped everywhere. The package says what happens. How it
fits the one connection a device has
([ADR 12](12-reconnect-to-the-broker-in-the-qm-agent-not-in-the-mqtt-transport.md),
[ADR 14](14-report-and-reconcile-over-the-devices-one-topic-pair.md),
[ADR 15](15-replace-a-connection-the-qm-agent-could-not-listen-on-in-time.md)),
the broker's way of refusing, the manifests as they are
([ADR 09](09-ask-cert-managers-route-controller-for-the-routes-certificate.md))
and the clocks of the tests was decided while it was built, in one point
against its text.

## Decision

**The broker verifies a certificate at the CONNECT, not in the TLS
handshake.** The QM agent tells a refusal from an unreachable broker by the
CONNACK alone (ADR 12), and only a refused device looks at its seed for a
new token. A certificate refused in the handshake reached the agent as
`broker-unreachable` (`TcpConnectCompletionFailure`), so an expired device
and one left under an old CA could never come back. The broker now ends the
handshake only for a client with no certificate; an `untrusted` or `expired`
certificate is verified in the hook's `OnConnect`, logged `refused` with its
reason and answered Not authorized (0x87). The agent does not read TLS
error texts. The price: whoever holds some certificate reaches the broker's
CONNECT parser before being refused. A CA file that cannot be read at the
CONNECT is no finding against a certificate: it is logged `ca-unreadable`
and the connection is ended without a CONNACK, which the agent sees as a
broker it cannot reach, as it did when the handshake failed for it.

**A renewal uses the listener and the connection the agent has.** The
request to `//fleet/1/1/3` and the notification from `//fleet/1/1/8002` go
through the one listener `desired.rs` owns; requests are matched by their
id, so the renewal's wait of 60 s does not hold the reconciler. No second
subscription is made. `broker::hold` stays the one owner of the connection:
the renewal asks it to switch, and it retires the connection and opens one
from the new files. There are never two connections under the DID.

**The new key, certificate and CAs wait beside the old ones.** They are
written as `device.key.next`, `ca.crt.next` and `device.crt.next`, renamed
over the old files once the broker admitted the device with them, and
removed when it refused. A broker that gives the new files no answer says
nothing about the certificate, and it may be the new CAs that keep the
device from it: the old files are tried next. When the broker admits those,
the new ones are removed and the renewal failed
(`broker-unreachable-with-new`); when it answers neither, both are kept and
tried in turn. A device is never left offline with a pair that works. Before
every attempt to connect the agent finishes a rename that had begun, so key
and certificate are always a pair. An agent that starts with the three new
files whole, a key and a certificate for it and the DID, connects with
them: the fleet service recorded that certificate when it issued it. Other
new files are removed.

**A renewal has a floor of an hour.** After a renewal the agent looks at
the expiry next at the hourly look, not at the next connection, which the
renewal itself causes: a certificate that is due the moment it is issued (a
signer with a short validity, a device clock ahead) is not renewed in a
loop. Being told to renew still renews at once.

**The request's limit is an option; the 30 days are not.**
`--renewal-limit-seconds` (default 60) is a wait flag like the others, which
the device tests shorten. The 30 days before expiry and the hourly look are
constants.

**The fleet service signs a renewal beside its reader.** The uplink reads
one message after the other with 10 s for each; a signer may take 60 s. A
renewal is signed in a routine of its own, at most one per device at a time
(a second request is answered UNAVAILABLE `renewal-in-flight`), with
`Options.RenewalSignTimeout`, and answered through the outbox. The wait
ends with the request's time to live, counted from when the fleet service
read it: a certificate the signer issues later is neither recorded nor
audited nor answered, since the agent, whose limit is the same 60 s, has
thrown its key away. Its audit
entry `device.certificate.renew` is written as a device's own entries are
([ADR 21](21-hold-disruptive-changes-on-the-devices-word-and-the-operators-stored-decision.md)).

**A device's certificate is recorded with the device.** The expiry and the
CA's fingerprint are columns of `devices`; the CA is found by checking the
issued certificate against the trusted CA certificates, since a signer
returns the certificate alone. A certificate under none of them is given to
nobody: the fleet service first looks at its CA file at once, which starts
the overlap when the file holds a new CA, and if the certificate is under
none of the trusted CAs still, a renewal is answered UNAVAILABLE and an
approval 503, as for a signer that failed. Only the fill at start may
record a certificate under no CA. The fill from the stored enrollment
certificates runs from the enrollment store, which may import the fleets
store and not the reverse
([ADR 05](05-keep-one-enrollment-request-per-did-and-remove-it-with-its-device.md)).

**One trusted set.** `enrollment.Store.TrustedCAs` is the file's
certificates and, during an overlap, the old CA: `GET /api/v1/ca`, an
enrollment's and a renewal's `ca_certificates` and the fleet service's check
of the broker's certificate read it. The broker is told `AdmittedCAs`, which
adds the CA recorded as current until the fleet service has seen that its
file holds another: otherwise a list published between the file's
replacement and the next look at it would name the new CA alone, and the
broker would cut every device.

**A device is told to renew by what the fleet service can see.** It sees no
connections. A device under the old CA is told when the overlap starts and
whenever the fleet service's connection to the broker is subscribed during
it, if it reported within the last 180 s, and with each inventory; in each
case unless it was told within the last 60 s. The first look at the CA file
is part of the start, before the broker is reached: an overlap found there
tells its devices at that subscription. Who was told is kept in memory.
`NoNudges` does not silence it. The agent ignores the word while a renewal
is under way.

**The overlap's length and the look at the file are settings.**
`FLEETD_CA_OVERLAP` (default `720h`) and `Options.CAPollInterval` (60 s):
`cmd/fleetd` has no clock to move, and the cluster check and the device
tests have to reach an overlap's end. The fleet service's clock in a test
moves the fleet service alone; the broker, TLS and the agents go by the
machine's.

**The server certificates are two, asked for as `cmctl renew` asks.** The
package names three Certificates, `fleetd-tls` among them. There is none:
the route's certificate is written by cert-manager's openshift-routes
controller from the Route's annotations (ADR 09). At the overlap's end the
fleet service reads the Certificates `fleetd-broker` and
`fleetd-broker-client` (`FLEETD_SERVER_CERTIFICATES`) and updates each one's
status with the condition `Issuing`, `True`, reason `ManuallyTriggered`,
which is what `cmctl renew` does (its `pkg/renew/renew.go`). Its Role allows
that on those two by name. A Certificate counts as issued under the new CA
when its `status.notBefore` is not before the new CA's own; the fleet
service reads no Secret. It asks every minute until then, and what is left
to ask is kept in the database. That mark is cleared when a new overlap
starts, and nothing is asked while one runs: the server certificates stay
under the old CA during an overlap, and its end marks them again. Where no
cert-manager is configured the mark is cleared at the end at once. Nothing
issues the route's certificate anew; [ADR 43](43-empty-the-route-for-its-certificate-to-be-filled-anew-when-an-overlap-ends.md)
changes that.

**The broker reads its server certificate for each connection,** so one
issued anew is shown without a restart. When the CAs of its file and of a
list together differ from what they were at the list before, it verifies
every connected device again and closes those under no CA that is left,
with the reason `untrusted`; it does not close the fleet service's own
connection for its CA. A list that arrives while the file cannot be read
verifies nobody, is logged, and has the next list verify.

**The command tests are in `cmd/fleetctl`.** The package names
`internal/cli/device_test.go` and `internal/cli/ca_test.go`; as for every
package before, the checks run the built `fleetctl`.

## Consequences

- The route's certificate stays under the old CA after an overlap until the
  openshift-routes controller issues it again. This is a deviation from the
  package, tracked as an open item;
  [ADR 43](43-empty-the-route-for-its-certificate-to-be-filled-anew-when-an-overlap-ends.md)
  closes it.
- After a restart of the broker during an overlap, its file holds the new CA
  alone, the fleet service's client certificate is under the old one, and
  the fleet service is refused: no list, no device admitted, until
  `fleetd-broker-client` is issued anew. The package does not cover this
  case;
  [ADR 24](24-issue-the-fleet-services-client-certificate-anew-when-the-broker-refuses-it-in-an-overlap.md)
  has the fleet service ask for that.
- From the file's replacement until the fleet service saw it, issuing a
  certificate has the file looked at at once, and so has answering an
  approved device its enrollment's outcome while the file's first
  certificate is not the CA recorded as current. A renewal, an approval and
  the outcome of a device approved before the replacement are answered both
  CAs, and the overlap starts with that look, not up to a minute later.
- From the overlap's end until `fleetd-broker` was issued anew, a device
  that enrolls or renews is answered the new CA alone and cannot verify the
  broker. One that renews falls back to its old certificate and asks again
  with its back-off; one that enrolls retries the broker.
- While cert-manager signs with a new CA that the fleet service's mounted
  file does not show yet, no device certificate is issued: renewals are
  answered UNAVAILABLE and approvals 503 until the file shows it.
- A renewal the signer answers after the request's 60 s is issued by the
  signer and used by nobody.
- A CA replaced a second time during an overlap leaves the devices under
  the CA in between untrusted and untold, as the package says.
- The `notBefore` rule, the status update against a real cert-manager and
  cert-manager's replacement of the CA's key were read from its
  documentation and `cmctl`'s source and have not run on a cluster.
- A fleet service and a broker of different versions do not work together
  across this change: an older broker ignores `cas`.
