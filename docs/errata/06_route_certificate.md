# 06_fleet_service_openshift: the route's certificate

The package's PRD, decision 24, says the edge route reads the server
certificate from cert-manager's Secret, and its external API section lists
`Route.spec.tls.externalCertificate` with the right the router needs on that
Secret. The code does not do this.

What the code does: the Route `fleetd` carries `cert-manager.io/issuer-name:
fleetd-ca`, cert-manager's `openshift-routes` controller writes the
certificate and its key into the route, and the manifests hold neither a
`Certificate` `fleetd-tls` nor the Role `fleetd-route-certificate`. The
`openshift-routes` controller is a prerequisite of the deployment.

Why: OpenShift refuses a route whose `externalCertificate` Secret does not
exist yet, so the first `oc apply -k` could fail on the route alone, against
the package's intent of one apply
(`docs/adr/09-ask-cert-managers-route-controller-for-the-routes-certificate.md`).

Everything else decision 24 says holds: TLS ends at an edge route, and route
to pod is plain HTTP inside the cluster.
