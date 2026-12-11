---
spec_id: "15"
spec_name: "certificate_renewal"
title: "Renew device certificates and replace the CA without enrolling again"
status: "active"
created_at: "2026-12-11T18:32:09Z"
intent_hash: "c6b4485fe411e92965e2c091ab32c6ad2fd2c7baf3230a239076f72ec6f9f10d"
contract_hash:
  requirements.json: "f6807cf3b8217e3a64ec1bd50a652418395b14b28b261b299bcf759544a5f13e"
  tasks.json: "96c40cb532d87ca6b93ae96aee4892119670def12173781ae6da47896df45a00"
schema_version: 3
source: ".specs/prd/02-device-ota.md"
---

# Renew device certificates and replace the CA without enrolling again

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Keep a device in its fleet when its certificate nears its end and when the CA changes, without enrolling it again. From 30 days before its certificate expires the QM agent asks the fleet service for a new one over its connection through the broker, and gets it with no operator involved. When cert-manager replaces the CA on OpenShift, the fleet service runs an overlap of 30 days in which it and the broker admit certificates under either CA, tells every device to renew, and at the end stops trusting the old CA.

## Goals

- A device whose certificate has less than 30 days left holds a new one, valid for 365 days, within 60 s of asking, and is connected with it within another 60 s, with no operator action.
- A renewal request for a DID other than the connection's is refused and logged, and no certificate is issued.
- `fleetctl device show <did>` shows when the device's certificate expires and which CA it is under.
- Within 5 min of a new CA existing, new device certificates are under it, both CAs are admitted, and every connected device is told to renew; every other device is told when it next connects.
- `fleetctl ca show` shows the overlap, its end and how many devices are still under the old CA.
- When the overlap ends, a device still under the old CA is refused at the broker, and the fleet service's and the broker's own certificates are under the new CA.

## Non-goals

- Replacing the CA of the local fleet service, and a command that starts a replacement: cert-manager does it on its schedule.
- Revoking a certificate. A deleted device is refused by its DID (`device_link`).
- Bringing back a device that missed the overlap or whose certificate expired: an operator deletes it and starts it again with a new token and the new CA certificate, as for any deleted device.
- Renewing the fleet service's own certificates before the overlap's end, which cert-manager does by itself.
- Hardware-backed keys on the device.

## Background

- `04_enrollment` issues a device certificate for 365 days through a signer (`internal/enrollment`): the local one under the CA of the state directory, the cert-manager one through a CertificateRequest to the issuer `fleetd-ca`. `GET /api/v1/ca` and `fleetctl ca show` answer the CA certificates of the file `FLEETD_CA_CERT_FILE` names and `replacing`, which is always false today.
- `06_fleet_service_openshift` has cert-manager keep the CA as the Certificate `fleetd-ca` (`deploy/openshift/base/certificates.yaml`) and issue the fleet service's server certificate from it; `device_link` added the broker's server certificate and the fleet service's client certificate the same way.
- `device_link` made the broker admit a client with a certificate under a CA of its file and a DID the fleet service listed on `fleet/broker`, and made the QM agent keep `device.key`, `device.crt` and `ca.crt` in its state directory. `device_reconcile` defined the uProtocol methods `//fleet/1/1/1` and, with `features_on_demand`, `//fleet/1/1/2`, and the fleet service sees a device's connection by its first inventory.

## Requirements

The requirements are in `requirements.json`: the device renewing, the fleet service issuing, the overlap while the CA is replaced, and the overlap's end.

## Design Decisions

1. **How does a device ask?** With a request to the method `//fleet/1/1/3` that carries a certificate request for a new key; the answer carries the certificate and every CA certificate the fleet service trusts. Why: the request arrives over a connection the broker admitted for that DID, which is the proof the PRD names.
2. **What proves the DID?** The request's source authority, which the broker ties to the certificate's common name, and the certificate request's common name, which must be the same. Why: either alone could be set by the sender.
3. **How does the device switch?** It writes the new key, certificate and CA certificates beside the old ones, connects with them, and deletes the old ones once that connection is up; if it is refused it keeps the old ones. Why: a device must never be left with neither.
4. **How does the fleet service notice a new CA?** It reads the first certificate of `FLEETD_CA_CERT_FILE` once a minute and compares it with the CA it recorded as current. Why: cert-manager writes the secret that file is mounted from; a minute keeps it well inside the PRD's 5 min.
5. **How do the fleet service and the broker trust two CAs?** The fleet service keeps the old CA's certificate in its database from the moment it sees the new one, and tells the broker every trusted CA with the list of enrolled DIDs on `fleet/broker`. Why: after the replacement the file holds the new CA alone.
6. **How is a device told to renew?** With a notification from `//fleet/1/1/8002`, sent to every device whose recorded certificate is under the old CA: at the overlap's start, and whenever such a device's inventory arrives after it connected. Why: no new state on the device, and a lost notification is sent again at the next connection.
7. **How do the server certificates move to the new CA at the overlap's end?** The fleet service asks cert-manager to issue the Certificates `fleetd-tls`, the broker's and its own client certificate anew, by setting their `Issuing` condition as `cmctl renew` does. Why: cert-manager reissues a certificate at its own renewal time, not when its CA changes.
8. **How long is the overlap?** 30 days from the moment the fleet service first saw the new CA, kept in the database. Why: PRD decision 30; the fleet service's sight of it is the only clock both replicas of a restart share.
9. **How is renewal tested without waiting 335 days?** A test's signer issues certificates with 20 days left, and the fleet service's clock is in the test's hand. The QM agent has no option for it.
10. **What does a device do with a notification it cannot act on?** It asks at once all the same; a failure follows the back-off of REQ-1.4. Why: one path for both triggers.

## Dependencies

- `09_device_link`, `10_device_reconcile`, `06_fleet_service_openshift`, `04_enrollment` and what they build on.
- cert-manager's replacement of a CA Certificate and its `Issuing` condition, which nobody tried here.

## Glossary

- **renewal**: A device getting a new certificate for its DID over its existing connection.
- **overlap**: The 30 days after a new CA exists in which certificates under the old and the new CA are both admitted.
- **old CA, new CA**: The CA device certificates were issued under before the replacement, and the one they are issued under since.
