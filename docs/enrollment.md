# Enrolling a device

A new device has no identity the fleet service knows. Enrollment gives it one:
the device proves that an operator expected it (with a one-time token), an
operator approves it, and the fleet service issues it a client certificate
with the device's DID as its name. From then on the device uses that
certificate to connect to the MQTT broker, where it is trusted as that DID and
nothing else. Nobody copies keys onto a device, and no device joins without a
person saying yes.

This document is for operators who admit devices, for device developers who
need to know what the device sends, and for anyone running the fleet service
on OpenShift with cert-manager. The operator endpoints are in
[api.md](api.md#enrollment), the commands in [cli.md](cli.md#enrollment), and
the device's side in [device.md](device.md#the-app-agent). For the overall
picture, see [architecture.md](architecture.md).

## Contents

- [How enrollment works](#how-enrollment-works): the seed, the token, the
  request and the approval, in one diagram.
- [Admitting a device](#admitting-a-device): the commands you run.
- [The device's endpoints](#the-devices-endpoints): what the device sends and
  what it gets back.
- [Tokens and requests](#tokens-and-requests): their states.
- [Approval and the signer](#approval-and-the-signer): what approving checks
  and who signs the certificate.
- [Renewing a certificate](#renewing-a-certificate): how a device gets a new
  certificate without enrolling again.
- [Replacing the CA](#replacing-the-ca): how devices move to a new CA without
  losing their connection.

## How enrollment works

A device starts with a **seed**: three files in `/etc/fleet/seed` that say
where the fleet service is (`endpoint`), which CA to trust it by (`ca.crt`),
and a one-time enrollment **token** (`token`). With a seed and no certificate,
the app agent on the device makes a new key and sends an **enrollment
request**: the token, its DID, its device type, its architecture, and a
certificate signing request (CSR) for its key. The token is used up, and the
request waits as `pending`.

An operator then approves the request (optionally with labels) or denies it.
Meanwhile the device asks for the outcome every 10 s, signing each question
with its key, so that nobody else can collect its certificate. Once the request
is approved, the answer holds the device's certificate, the CA certificates
and the address of the MQTT broker. The device connects to the broker with
that certificate.

```mermaid
sequenceDiagram
    actor Op as Operator
    participant F as fleetd
    participant Q as app-agent (device)
    participant B as MQTT broker

    Op->>F: fleetctl enrollment token create
    F-->>Op: token fet_… (shown once)
    Note over Q: token goes into the device's seed
    Q->>F: POST /enroll/requests (token, DID, type, arch, CSR)
    F-->>Q: 202 state: pending (token used up)
    loop every 10 s
        Q->>F: GET /enroll/requests/DID (signed with the device key)
        F-->>Q: state: pending
    end
    Op->>F: fleetctl enrollment approve DID --label region=eu
    Note over F: signer issues the certificate,<br/>device added (state enrolled),<br/>desired state worked out
    F->>B: list of enrolled devices now includes DID
    Q->>F: GET /enroll/requests/DID (signed)
    F-->>Q: state: approved, certificate,<br/>ca_certificates, broker_url
    Q->>B: connect with the new certificate (mutual TLS)
    B-->>Q: admitted
```

The approved device appears in `fleetctl device list` in state `enrolled`
with the request's device type and the approval's labels, and its desired
state is worked out at once ([desired-state.md](desired-state.md)). It turns
`online` when its first inventory arrives.

## Admitting a device

```
fleetctl enrollment token create            # give items[0].token to the device's seed
fleetctl enrollment list --state pending    # see who is waiting
fleetctl enrollment approve <did> --label region=eu
```

Other tasks:

| You want to | Run |
|---|---|
| make several tokens, or tokens that last longer | `fleetctl enrollment token create --count 10 --ttl 7d` (default 1 token for 24h; at most 100 tokens and 7 days) |
| see which tokens were used and by whom | `fleetctl enrollment token list` |
| withdraw a token nobody used yet | `fleetctl enrollment token revoke <id>` |
| turn a device away | `fleetctl enrollment deny <did> --reason "not one of ours"` |
| change your mind about a denied device | `fleetctl enrollment reopen <did>`, then approve it |
| let a device enroll again (new key, new token) | `fleetctl device delete <did> --confirm`, then a new token in its seed |

The token is printed once, when it is created; the fleet service stores only
its SHA-256. For a device in QEMU on your machine, `make vm-run` writes the
seed for you ([device.md](device.md)).

## The device's endpoints

The device talks to two endpoints, `POST /enroll/requests` and
`GET /enroll/requests/<did>`. They live outside `/api/v1`: they take **no
operator credential**, and neither is ever recorded in the audit log. The
token and the device's own key are what protect them. Every refusal is the
error envelope with an `error_type` ([api.md](api.md#errors)).

### `POST /enroll/requests`

```json
{
  "token": "fet_…",
  "did": "0123456789abcdef0123456789abcdef",
  "device_type": "demo-a",
  "architecture": "aarch64",
  "csr": "-----BEGIN CERTIFICATE REQUEST-----\n…"
}
```

| Field | Rule |
|---|---|
| `token` | an enrollment token: `fet_` and 43 more characters |
| `did` | 32 lowercase hexadecimal characters |
| `device_type` | not empty; whether it exists is checked at approval |
| `architecture` | `aarch64` or `x86_64` |
| `csr` | one PEM `CERTIFICATE REQUEST` for an ECDSA P-256 key, with the DID as common name and a signature that verifies with its own key |

The answer is 202 `{"did": "…", "state": "pending"}`. The checks run in this
order; a refusal stores nothing and leaves the token unused:

| Check fails | Answer |
|---|---|
| the body is over 16 KiB | 413 `too-large` |
| the body is not one JSON object, has an unknown, missing or invalid field, or the CSR does not parse, is for another key type, names another common name or does not verify | 400 `invalid-request`, naming the field (`invalid csr: common name "other" is not the did`) |
| the token is missing, unknown, expired, revoked or used by another request | 401 `invalid-enrollment-token` |
| the DID already has an enrollment request or a device | 409 `did-in-use` |
| 1000 requests are already `pending` | 429 `too-many-pending` |

**Repeats are safe.** A request with the same token, DID and CSR as one
already accepted is answered 202 with that request's current state and changes
nothing. So a device whose first answer was lost is not locked out by its own
used token. The same token with another DID or another CSR is 401
`invalid-enrollment-token`, and two requests racing for one token admit only
one.

### `GET /enroll/requests/<did>`

The device signs each question for the outcome with the key of its CSR:

| Header | Value |
|---|---|
| `X-Fleet-Timestamp` | an RFC 3339 time, within 300 s of the fleet service's clock either way |
| `X-Fleet-Signature` | the standard base64 of the ASN.1 ECDSA signature over the SHA-256 of `GET /enroll/requests/<did>`, a line feed, and the timestamp exactly as sent |

The answer is 200 with one of:

```json
{"did": "…", "state": "pending"}
{"did": "…", "state": "rejected", "reason": "not one of ours"}
{"did": "…", "state": "approved", "certificate": "-----BEGIN CERTIFICATE-----…", "ca_certificates": "-----BEGIN CERTIFICATE-----…", "broker_url": "tls://broker.example:8883"}
```

- `broker_url` is `FLEETD_BROKER_PUBLIC_URL`, the broker's address as devices
  reach it. It is left out when that is not set ([broker.md](broker.md)).
- `ca_certificates` is every CA certificate the fleet service trusts: those of
  `FLEETD_CA_CERT_FILE`, and during a CA overlap the old CA's too
  ([Replacing the CA](#replacing-the-ca)). If the file cannot be read, the
  answer is 503 `unavailable`.

A missing header, a bad or stale timestamp, a signature that does not verify,
and a DID with no enrollment request all get the same 401 `unauthenticated`
answer, which does not name the DID. An unknown DID takes as long to refuse
as a wrong signature, so the endpoint does not reveal which DIDs exist.

## Tokens and requests

A **token** is `unused`, `used` (by the DID in `used_by`), `revoked` or
`expired`. A used or revoked token stays so after its expiry. Only an unused
token can be revoked.

An **enrollment request** is `pending`, `approved` or `rejected`:

```mermaid
stateDiagram-v2
    [*] --> pending: POST /enroll/requests (token used up)
    pending --> approved: approve (certificate issued, device added)
    pending --> rejected: deny with a reason
    rejected --> pending: reopen (reason cleared, no new token)
    approved --> [*]: device deleted (request removed with it)
```

Approve and deny need a `pending` request; reopen needs a `rejected` one. A
failed approval leaves the request `pending`. A rejected device keeps asking
for its outcome every 300 s, so a reopened and approved request still reaches
it.

There is one request per DID. Deleting a device
(`fleetctl device delete <did> --confirm`) removes the enrollment request of
its DID in the same transaction, so the device can enroll again with a new
token and a new key
([ADR 05](adr/05-keep-one-enrollment-request-per-did-and-remove-it-with-its-device.md)).

## Approval and the signer

Approving (`POST /api/v1/enrollments/<did>/approve`, optionally with
`{"labels": {…}}`) checks, in order:

| Check fails | Answer |
|---|---|
| the body is not one JSON object with at most `labels`, an object of strings | 400 `invalid-request` |
| the request is not `pending` | 409 `wrong-state` |
| a label key or value is not 1 to 63 characters | 400 `invalid-request` |
| the device type does not exist (the signer is not asked) | 404 `unknown-device-type` |
| the signer does not issue the certificate | 503 `unavailable` |
| the DID has a device by then | 409 `did-in-use` |

When every check passes, one transaction adds the device and marks the
request `approved` with its certificate. Every refusal leaves the request
`pending`, with no device and no certificate, so you can simply try again.

**The certificate** is for the key in the CSR, with the DID as common name, a
random 128-bit serial number, valid from 30 s before the approval for 365
days, with key usage digital signature and extended key usage client
authentication only.

**The signer** is chosen by `FLEETD_SIGNER`:

| `FLEETD_SIGNER` | Who holds the CA key | Use it for |
|---|---|---|
| `local` (also when unset) | the fleet service: it reads the CA key from `FLEETD_CA_KEY_FILE` (PKCS#8 PEM, ECDSA) and the certificate from `FLEETD_CA_CERT_FILE` at each approval, so a replaced file is used without a restart | a fleet service on your machine; `fleetd local up` passes `ca.key` and `ca.crt` of its state directory |
| `cert-manager` | cert-manager, through an `Issuer` | OpenShift ([below](#the-cert-manager-signer)) |

Any other value stops `fleetd serve` at start with
`FLEETD_SIGNER="<value>" names no signer; the signers are "local" and "cert-manager"`.

An approval waits at most 30 s for the signer. A key or certificate file that
is not set or cannot be read, a signer that does not answer in time, or a
certificate under none of the CAs the fleet service trusts
([Renewing a certificate](#renewing-a-certificate)) gives 503 `unavailable`:
`the device certificate could not be issued: the signer is not configured, cannot read the CA or did not answer in time; the request stays pending, try again later`.

### The cert-manager signer

On OpenShift the fleet service does not hold the CA's key; it asks
cert-manager for each certificate ([openshift.md](openshift.md)). Set:

| Variable | Value |
|---|---|
| `FLEETD_SIGNER` | `cert-manager` |
| `FLEETD_SIGNER_ISSUER` | the name of the CA's cert-manager `Issuer` in the fleet service's namespace; without it `fleetd serve` stops at start with `FLEETD_SIGNER=cert-manager needs FLEETD_SIGNER_ISSUER, the name of the CA's cert-manager Issuer` |
| `FLEETD_CA_CERT_FILE` | still the CA certificates served by `GET /api/v1/ca` and in the device's outcome; `FLEETD_CA_KEY_FILE` is not read |

On each approval the fleet service creates a `CertificateRequest`
(`cert-manager.io/v1`) named `fleetd-<did>-…` in its namespace, with the
device's CSR, `duration: 8760h`, the usages `client auth` and
`digital signature`, and the issuer. It checks the request once a second
until it is `Ready` with a certificate, or refused (`Denied`,
`InvalidRequest`, or `Ready` false with reason `Denied` or `Failed`), and
always deletes it afterwards. It reaches the Kubernetes API with the pod's
service account, which needs only `create`, `get` and `delete` on
`certificaterequests.cert-manager.io` in its namespace.

A refusal by cert-manager is 503 `unavailable` with cert-manager's reason:
`the device certificate could not be issued: cert-manager <denied|failed|found invalid> the CertificateRequest <namespace>/<name>: <reason>: <message>; the request stays pending, try again later`.
A certificate not issued within 30 s, an unreachable Kubernetes API, a refused
credential or unreadable service account files give the generic 503
`unavailable` message above. Every refusal leaves the request `pending`.

## Renewing a certificate

A device certificate lasts 365 days. The device replaces it by itself, over
its existing broker connection, with no enrollment and no operator: when less
than 30 days are left, and when the fleet service tells it to during a CA
overlap ([device.md](device.md#renewing-the-certificate)).

It sends a request to the fleet service's method `//fleet/1/1/3` with
`{"csr": "<PEM>"}`, a CSR for a **new** ECDSA P-256 key whose common name is
its DID. The broker ties the topic the request arrives on to the certificate
the device connected with, so the fleet service knows which DID is asking.

| The request | The answer |
|---|---|
| a CSR for the DID it came from | `{"certificate": "<PEM>", "ca_certificates": "<PEM>"}`: a certificate issued through the signer as at enrollment, valid for 365 days, and every CA certificate the fleet service trusts |
| a payload that is not `{"csr"}` alone with one PEM CSR, or a CSR whose signature does not verify | status INVALID_ARGUMENT (3) |
| a CSR whose common name is another DID | status PERMISSION_DENIED (7) with `{"message": "wrong-device"}` |
| from a DID no device has | status NOT_FOUND (5) |
| the signer refuses, does not issue within 60 s, or issues a certificate under no CA the fleet service trusts | status UNAVAILABLE (14) with `{"message": "signer-unavailable"}` |
| a second request while the first is still with the signer | status UNAVAILABLE (14) with `{"message": "renewal-in-flight"}` |
| the signer issues after the request's time to live (60 s) has passed | nothing: the device has given up and will try again with a new key |

An issued certificate is recorded as the device's `certificate`
([api.md](api.md#devices)) and written to the audit log as
`device.certificate.renew`. The fleet service logs each renewal:

| Event | Meaning | Fields |
|---|---|---|
| `renewal-issued` | a new certificate was issued and recorded | `did` |
| `renewal-refused` | the request was refused; nothing was issued | `did` (the connection's), `asked_for` (the CSR's common name), `reason` (`no-csr` or `wrong-device`), `error` |
| `renewal-not-issued` | the signer did not issue, or issued too late; the record stays as it was | `did`, `error`, and `reason` `request-expired` when too late |

A device never ends up with a certificate under a CA the fleet service does
not know. A signer such as cert-manager may sign under a new CA before the CA
file the fleet service reads shows it (a mounted Secret can lag). When a
certificate comes back under none of the trusted CAs, the fleet service
re-reads its CA file at once. If the file now holds the new CA, an overlap
starts and the device is answered both CAs. If not, the certificate is given
to nobody: a renewal gets `signer-unavailable` and the device retries with
back-off; an approval gets 503 `unavailable` and stays `pending`.

## Replacing the CA

Sooner or later you replace the CA that signs device certificates. Doing it
in one step would cut every device off at once. Instead the fleet service runs
an **overlap**: for 30 days it trusts both the old and the new CA, issues
every new certificate under the new one, and tells devices still under the old
one to renew. When the overlap ends, only the new CA counts.

An overlap starts when the first certificate of `FLEETD_CA_CERT_FILE`
changes. On OpenShift that happens when cert-manager renews the CA on its own
schedule; you do not start it yourself
([openshift.md](openshift.md#replacing-the-ca)). Locally nothing replaces the
CA ([ADR 04](adr/04-renew-the-local-server-certificate-under-the-same-ca.md)),
so no overlap starts by itself.

```mermaid
stateDiagram-v2
    [*] --> single: first start records the file's CA (ca-recorded)
    single --> overlap: file's first certificate is another CA (ca-overlap-started)
    overlap --> overlap: another CA during the overlap (ca-replaced-during-overlap)
    overlap --> single: end reached (ca-overlap-ended), old CA trusted nowhere
```

**How the fleet service notices.** It reads the CA file once a minute. It also
reads it at once when it was issued a certificate under a CA it has not seen,
and when it answers an approved device's outcome while the file's first
certificate differs from the recorded CA. So a device that renews, is
approved, or asks for its outcome after the file was replaced is answered both
CAs, never the new one alone.

**While an overlap runs:**

- every device certificate, at enrollment or renewal, is issued under the new
  CA, and every answer that carries CA certificates carries both;
- the broker is told both CAs with the list of enrolled devices
  ([broker.md](broker.md#the-list-of-enrolled-devices)) and admits
  certificates under either;
- every device whose recorded certificate is under the old CA is told to
  renew, with a notification from `//fleet/1/1/8002` carrying
  `{"renew": true}`: when the overlap starts and whenever the fleet service's
  broker connection is (re)subscribed (for devices that reported within the
  last 180 s), and with each inventory such a device sends; never more than
  once per 60 s per device;
- `fleetctl ca show` (`GET /api/v1/ca`) shows the overlap and how many devices
  are still under the old CA ([api.md](api.md#get-apiv1ca)).

The overlap lasts `FLEETD_CA_OVERLAP` (a duration, default `720h`; a value
that is not a duration above 0 stops `fleetd serve` at start). It is stored in
the database and survives a restart. A further replacement during an overlap
makes the newest CA current but keeps the old CA and the end date; devices
under the CA in between are no longer trusted.

**When the overlap ends** (within a minute of its end date), the old CA is
trusted nowhere. `GET /api/v1/ca`, renewals and enrollments answer the new CA
alone; the broker is told the new CA alone, closes the connection of every
device still under the old one and refuses it from then on. With cert-manager,
the fleet service then has its server certificates and its route's issued
anew under the new CA ([openshift.md](openshift.md#replacing-the-ca)). During the overlap they
stay under the old CA. The one exception is the fleet service's own client
certificate for the broker, which it has reissued as soon as the broker
refuses it during an overlap, as a restarted broker does
([broker.md](broker.md#the-list-of-enrolled-devices)).

Between the overlap's end and the reissue of the broker's certificate, a
device that enrolls or renews is answered the new CA alone and cannot verify
the broker yet. A renewing device falls back to the key and certificate it
had (which the broker still admits when they are under the new CA) and tries
again with back-off; an enrolling device keeps trying the broker until its
certificate verifies.

**A device that missed the overlap**, or whose certificate expired, cannot
renew: the broker refuses it (`refused`, reason `untrusted` or `expired`), and
it shows `offline` 180 s after its last report, with `certificate.ca` still
the old CA's. Bring it back as a new device: `fleetctl device delete <did>
--confirm`, then a new enrollment token and the new CA certificate in the
device's seed.

The fleet service logs the CA's life with these events:

| Event | Meaning |
|---|---|
| `ca-recorded` | the first start on a database recorded the CA of the file as current |
| `ca-overlap-started` | the file holds another CA; an overlap runs until `ends_at` |
| `ca-replaced-during-overlap` | the file holds yet another CA during an overlap |
| `ca-overlap-ended` | the old CA is trusted no more |
| `ca-not-read` | the CA file, or the recorded CA, could not be read |
