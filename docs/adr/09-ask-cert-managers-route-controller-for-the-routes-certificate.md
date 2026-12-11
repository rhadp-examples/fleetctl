# 09. Ask cert-manager's route controller for the route's certificate

Status: accepted (2026-12-11, package `06_fleet_service_openshift`, issue 7)

## Context

On OpenShift TLS ends at an edge route, with a server certificate under the
fleet's CA that cert-manager makes and renews. The manifests first gave the
route that certificate by reference: a `Certificate` `fleetd-tls` wrote a
Secret, the route named it in `spec.tls.externalCertificate`, and a Role let
the router read it.

OpenShift validates such a route when it is created and refuses it while the
Secret does not exist (`spec.tls.externalCertificate: Not found`).
cert-manager creates the Secret after the `Certificate` is applied, so one
`oc apply -k` races it: on OpenShift 4.22 with cert-manager 1.21, 1 of 6
first applies to an empty namespace exited non-zero on the route alone. A
second apply succeeded, but the deployment is one apply with nothing to do by
hand afterwards.

A placeholder Secret in the manifests does not help: every later apply would
set its certificate back to the placeholder.

## Decision

- The route carries no reference to a Secret. Its annotations
  (`cert-manager.io/issuer-name: fleetd-ca`, `issuer-kind: Issuer`, an ECDSA
  P-256 key) ask cert-manager's `openshift-routes` controller for the
  certificate, and the controller writes it and its key into the route's
  `spec.tls` and renews them.
- The manifests hold no `Certificate` for the route and give the router no
  right in the namespace. The certificate is for the route's host, so an
  overlay sets the host in one place.
- Clients take the CA's certificate from the Secret `fleetd-ca` (`ca.crt`),
  which the manifests' own `Certificate` writes, not from the Secret the
  controller keeps.

## Consequences

- The first apply creates the route whenever the cluster accepts the
  manifests: nothing in it waits for cert-manager.
- The `openshift-routes` controller is a prerequisite beside cert-manager.
  Without it the route presents the router's default certificate, and clients
  that trust only the fleet's CA refuse it.
- The server certificate's private key is in the route object as well as in
  the controller's Secret, so whoever may read routes of the namespace may
  read it.
- This replaces decision 24 of the package's PRD, "an edge route that reads
  the server certificate from cert-manager's Secret"
  (`docs/errata/06_route_certificate.md`). TLS still ends at the edge route.
