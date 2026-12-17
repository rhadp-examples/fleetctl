# 43. Empty the route for its certificate to be filled anew when an overlap ends

Status: accepted (2026-12-17). Changes the route's part of
[ADR 23](23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md).

## Context

When an overlap ends, the fleet service has cert-manager issue the broker's
certificate and its own as the broker's client anew (ADR 23). The route's
certificate was left out: no Certificate of the manifests holds it, because
cert-manager's `openshift-routes` controller writes it from the route's
annotations (ADR 09). After a CA replacement the route kept presenting a
certificate under the old CA, which `fleetctl` with the new CA refuses
(issue #45).

On a cluster, with `openshift-routes` v0.12.0:

- For a route `<route>` the controller keeps a Certificate `<route>-cert`,
  owned by the route, which cert-manager writes into the Secret
  `<route>-tls`. For the fleet service's route these are `fleetd-cert` and
  `fleetd-tls`.
- The controller writes a certificate into a route only when the route holds
  none it counts as valid: one that is missing, cannot be parsed, has no or
  another key, names another host, is due for renewal or is past two thirds
  of its life. It never looks at the CA. A certificate under the old CA is
  valid to it, and it checks the route again only after about 60 days. A
  renewed Secret and a touched route do not change that.
- A route updated without `spec.tls.certificate` and `spec.tls.key` is filled
  from the Secret at once, without a new CertificateRequest, and the router
  presents the new certificate within seconds.

## Decision

**The route's Certificate is asked for with the others.** At the overlap's
end the fleet service sets `Issuing` on `<route>-cert` as on the Certificates
of `FLEETD_SERVER_CERTIFICATES`, whatever those are. The route is `fleetd`,
or `FLEETD_ROUTE` (`Options.Route`).

**Then the route is emptied, once its Certificate is issued.** When every
Certificate is under the new CA, the fleet service reads the route. If its
certificate is not signed by the new CA, it writes the route back as it read
it, without the certificate and the key, and logs
`route-certificate-emptied`. The update carries the resource version it
read, so a change made in between is refused and tried again a minute
later. Emptying it before the Certificate is issued would have the
controller fill it from the old Secret, under the old CA.

**It is done when the route is under the new CA.** The fleet service looks
again a minute later; only a route whose certificate is signed by the new
CA has it record the renewal and log `server-certificates-renewed`. A route
with no certificate yet is logged as `server-certificates-not-renewed` with
`reason` `not-filled`, and an API error with `not-asked`, and the fleet
service looks again a minute later.

**The Role allows exactly that.** `get` on `fleetd-cert` and `update` on its
`status`, beside the two Certificates, and `get` and `update` on the route
`fleetd` by name. No `patch`: the update is the whole object at the version
read.

## Consequences

- The fleet service needs the `openshift-routes` controller, which the
  deployment needs anyway for the route's first certificate. Without it the
  emptied route stays empty, the router presents its default certificate,
  and the fleet service logs `not-filled` every minute.
- From the moment the route is filled anew, clients need the new CA. An
  operator adds it during the overlap, from `fleetctl ca show` or the
  Secret `fleetd-ca`.
- A route renamed in the overlay needs `FLEETD_ROUTE` and the Role's names
  changed with it.
- The route is updated by the fleet service as well as by `oc apply`. The
  manifests set neither the certificate nor the key, so an apply keeps what
  the controller wrote.
