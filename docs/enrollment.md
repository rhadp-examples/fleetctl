# Enrolling a device

A device joins the fleet only with a one-time enrollment token an operator
issued and after an operator approved it. Approval issues the device a client
certificate under the fleet service's CA, with its DID as common name, and
adds it as a device of the fleet. This document is the fleet service's side;
the operator endpoints are in [api.md](api.md#enrollment), the commands in
[cli.md](cli.md#enrollment).

An agent admits a device with two commands:

```
fleetctl enrollment token create            # give items[0].token to the device
fleetctl enrollment approve <did> --label region=eu
```

## The flow

1. An operator makes tokens: `POST /api/v1/enrollment-tokens`. Each token is
   answered once, as `fet_` and 43 more characters, and admits one enrollment
   request. Only its SHA-256 is stored.
2. The device sends `POST /enroll/requests` with the token, its DID, its
   device type, its architecture and a certificate signing request for its
   key. The request is stored as `Pending` and uses the token up.
3. An operator lists the pending requests (`GET /api/v1/enrollments?state=Pending`)
   and approves one (`POST /api/v1/enrollments/<did>/approve`, optionally with
   labels) or denies it with a reason. A denied request stays `Rejected` until
   an operator reopens it (`…/reopen`), which puts it back to `Pending` with no
   new token.
4. The device asks for the outcome with a signed `GET /enroll/requests/<did>`
   and, once approved, receives its certificate, the CA certificates and
   the address of the MQTT broker it connects to with that certificate
   ([broker.md](broker.md)).

The device's side of this flow is the QM agent's
([device.md](device.md#the-qm-agent)).

An approved device is listed by `GET /api/v1/devices` in state `Enrolled`,
with the request's device type and the approval's labels, and its desired
state is worked out at once ([desired-state.md](desired-state.md)).

## The device's endpoints

`POST /enroll/requests` and `GET /enroll/requests/<did>` are outside
`/api/v1`: they take no operator credential, and neither is ever recorded in
the audit log. Every refusal is the error envelope with an `error_type`.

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

- `did`: 32 lowercase hexadecimal characters.
- `device_type`: not empty; whether it exists is checked at approval.
- `architecture`: `aarch64` or `x86_64`.
- `csr`: one PEM `CERTIFICATE REQUEST` for an ECDSA P-256 key, whose common
  name is the DID and whose signature verifies with its own key.

The answer is 202 `{"did": "…", "state": "Pending"}`. The checks run in this
order, and every refusal stores nothing and leaves the token unused:

| Check | Refusal |
|---|---|
| a body over 16 KiB (16384 bytes) | 413 `too-large` (`the body is larger than 16384 bytes`), without reading the rest |
| not one JSON object, an unknown field, a missing or invalid field, a signing request that does not parse, is for another key, names another common name or does not verify | 400 `invalid-request` naming the field (`invalid did: "…" is not 32 lowercase hexadecimal characters`, `invalid csr: not for an ECDSA P-256 key`, `invalid csr: common name "other" is not the did`, …) |
| a token that is missing, unknown, expired, revoked or used by another request | 401 `invalid-enrollment-token` |
| a DID that has an enrollment request (`Pending`, `Rejected`, or `Approved` with its device) or a device | 409 `did-in-use` |
| 1000 requests `Pending` | 429 `too-many-pending` |

A request with the same token, DID and signing request as one already
accepted is a repeat: it is answered 202 with that request's current state
(`Pending`, `Rejected` or `Approved`) and changes nothing, so a device whose
first answer was lost is not locked out by its own used token. The same token
with another DID or another signing request is 401 `invalid-enrollment-token`.
Using the token and storing the request happen in one transaction: two
requests racing for one token admit one.

### `GET /enroll/requests/<did>`

The device signs each request for the outcome with the key of its signing
request:

- `X-Fleet-Timestamp`: an RFC 3339 time, within 300 s of the fleet service's
  clock either way.
- `X-Fleet-Signature`: the standard base64 of the ASN.1 ECDSA signature over
  the SHA-256 of `GET /enroll/requests/<did>`, a line feed, and the timestamp
  exactly as sent in the header.

The answer is 200 with one of:

```json
{"did": "…", "state": "Pending"}
{"did": "…", "state": "Rejected", "reason": "not one of ours"}
{"did": "…", "state": "Approved", "certificate": "-----BEGIN CERTIFICATE-----…", "ca_certificates": "-----BEGIN CERTIFICATE-----…", "broker_url": "tls://broker.example:8883"}
```

`broker_url` is the value of `FLEETD_BROKER_PUBLIC_URL`, read at each
request, and is left out when that is not set; only an `Approved` answer
carries it.

`ca_certificates` is every certificate of the file `FLEETD_CA_CERT_FILE`
names, read at each request; when it cannot be read the answer is 503
`unavailable`. A missing header, a timestamp that is not RFC 3339 or is more
than 300 s off, a signature that does not verify with the stored key, and a
DID with no enrollment request are all answered with one and the same 401
`unauthenticated` body, which does not name the DID. An unknown DID is checked
against a stand-in key, so it costs as much time as a wrong signature.

## Tokens and requests

A token is `unused`, `used` (by the DID in `used_by`), `revoked` or
`expired`, in that order of precedence: a used or revoked token stays so
after its expiry. Only an unused token can be revoked.

A request is `Pending`, `Approved` or `Rejected`. Approve and deny need a
`Pending` request, reopen a `Rejected` one. Reopening clears the reason. There
is one request per DID: deleting a device (`DELETE /api/v1/devices/<did>`)
removes the enrollment request of its DID in the same transaction, so the
device can enroll again with a new token and a new key ([ADR
05](adr/05-keep-one-enrollment-request-per-did-and-remove-it-with-its-device.md)).

## Approval and the signer

Approving checks, in order: the body is one JSON object with at most
`labels`, an object of strings (else 400 `invalid-request`), the request is
`Pending` (else 409 `wrong-state`), the labels are valid (keys and values 1 to 63 characters,
else 400 `invalid-request`), the device type exists (else 404
`unknown-device-type`, and the signer is not asked), and the signer issues the
certificate (else 503 `unavailable`). Then, in one transaction, it adds the
device and sets the request `Approved` with the certificate. A DID that has a
device by then is 409 `did-in-use`. Every refusal leaves the request
`Pending`, with no device and no certificate, and the approval can be repeated.

The signer is chosen by `FLEETD_SIGNER`: `local`, also when unset, or
`cert-manager`. Any other value stops `fleetd serve` at start with
`FLEETD_SIGNER="<value>" names no signer; the signers are "local" and "cert-manager"`. The
local signer reads the CA's private key from `FLEETD_CA_KEY_FILE` (PKCS#8 PEM,
ECDSA) and its certificate from `FLEETD_CA_CERT_FILE` at each approval, so a
replaced file is used without a restart. `fleetd local up` passes both,
`ca.key` and `ca.crt` of its state directory.

The device certificate is for the key of the signing request, with the DID
as common name, a random 128-bit serial number, valid from 30 s before the
approval for 365 days, with the key usage digital signature and the extended
key usage client authentication alone. An approval waits at most 30 s for
the signer; a key or certificate file that is not set or cannot be read, or a
signer that does not answer in time, is 503 `unavailable`, with the message
`the device certificate could not be issued: the signer is not configured, cannot read the CA or did not answer in time; the request stays Pending, try again later`.

### The cert-manager signer

On OpenShift the fleet service does not hold the CA's key: with
`FLEETD_SIGNER=cert-manager` it asks cert-manager for each certificate
([openshift.md](openshift.md)). `FLEETD_SIGNER_ISSUER` names the CA's
cert-manager `Issuer` in the fleet service's own namespace; without it
`fleetd serve` stops at start with
`FLEETD_SIGNER=cert-manager needs FLEETD_SIGNER_ISSUER, the name of the CA's cert-manager Issuer`.
`FLEETD_CA_CERT_FILE` still names the CA certificates `GET /api/v1/ca` and
the device's outcome answer; `FLEETD_CA_KEY_FILE` is not read.

On approval it creates a `CertificateRequest` (`cert-manager.io/v1`) in its
namespace, named `fleetd-<did>-` and a suffix the API adds, with the device's
signing request, `duration: 8760h`, the usages `client auth` and
`digital signature`, and the issuer (`kind: Issuer`, `group: cert-manager.io`).
It reads the request once a second: it is issued when its `Ready` condition is
`True` and `status.certificate` holds the certificate; it is refused when its
`Denied` or `InvalidRequest` condition is `True`, or `Ready` is `False` with
the reason `Denied` or `Failed`. It deletes the `CertificateRequest` in every
case, also when the approval ended first: the request that creates it is not
cut short by the approval, so its name is always learned. The Kubernetes API is reached with
the pod's service account, read at each approval; the one right it needs is
`create`, `get` and `delete` on `certificaterequests.cert-manager.io` in its
namespace.

A refusal by cert-manager is 503 `unavailable` with cert-manager's reason:
`the device certificate could not be issued: cert-manager <denied|failed|found invalid> the CertificateRequest <namespace>/<name>: <reason>: <message>; the request stays Pending, try again later`,
the reason and the message being the condition's own when it has them.
A certificate not issued within the approval's 30 s, a Kubernetes API that
cannot be reached or refuses the credential, and service account files that
cannot be read are 503 `unavailable` with the message above. Every refusal
leaves the request `Pending`.
