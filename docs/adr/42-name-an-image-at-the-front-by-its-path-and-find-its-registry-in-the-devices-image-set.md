# 42. Name an image at the front by its path, and find its registry in the device's image set

Status: accepted (2026-12-16). Replaces the naming and the port parts of
[ADR 41](41-rewrite-image-references-for-the-front-when-a-device-is-given-its-desired-state.md).

## Context

ADR 41 gave a device every image as `<front host>/<upstream host>/<path>`,
and the front read the first part of a repository as the registry to ask.
A repository name cannot hold a colon, so a registry with a port had no
name at the front, and a change that named one was held back with the
condition `upstream-port`. OpenShift's internal registry,
`image-registry.openshift-image-registry.svc:5000`, is such a registry, and
the one an operator of the fleet service on OpenShift has at hand. The
form also told every device where its images are kept.

The front already knows, for each device, the upstream reference of every
image the device may pull: the fleet service publishes it on the broker.

## Decision

**A device is given `<front host>/<path>` and the image's tag and digest.**
The fleet service writes the front's host in place of the registry:
`ghcr.io/acme/app@sha256:…` and `registry.example.com:5000/acme/app@sha256:…`
are both `<front host>/acme/app@sha256:…`. A reference that names no
registry is Docker Hub's, and a path of one part gains `library/`
(`nginx@…` is `<front host>/library/nginx@…`), as the published image set
writes it. What the fleet service stores, prints and publishes keeps the
upstream references, and revisions are still worked out from them.

**The front reads a request's whole repository as the path, and finds the
registry in the requesting device's image set.** The repositories of the
set whose path is the requested one are the candidates. A manifest is
fetched from the first of them, in ascending byte order, whose set entry
names the digest or that holds an index of the set listing it; a blob from
the first that holds a manifest of the set, or one an index lists, naming
it. The manifest or blob is fetched from the first that qualifies and no
other: its failure is the answer, as any upstream failure is. A registry
whose manifests of the set cannot be read while the front looks for an
index is passed over, and its failure is the answer only when no other
qualifies, so that a registry that is down does not keep another from
serving what its own entry names. Two devices may name the same path in
different registries; each is served from its own set's. The old form,
`<upstream host>/<path>`, is a path no set names and is refused.

**A registry with a port is served like any other.** The fleet service no
longer holds back a change for one and gives no condition `upstream-port`.
A device that carries the condition from an earlier version keeps it, as
any stored condition, until its desired state is next worked out.

**The log names the registry.** A request line's `repository` is the
upstream repository the path resolved to, `<host>/<path>`, and the path as
the device asked for it when it resolved to none.

**On OpenShift the front trusts the cluster's service CA.** The base
manifests add a ConfigMap annotated
`service.beta.openshift.io/inject-cabundle: "true"`, whose key
`service-ca.crt` the front's pod mounts as `FLEETREG_UPSTREAM_CA_FILE`, so
that the internal registry's certificate verifies. The credential for it
(a service account's token with `system:image-puller`) stays the
operator's, in `fleetreg-upstream`.

## Consequences

- Any registry can be an upstream, the internal registry of OpenShift
  among them, and a device's references no longer say where its images are
  kept.
- One device whose desired state names the same path in two registries is
  served by digest from the registry that names it; when both name it,
  always from the same one.
- Before an index lists the digest asked for, the front may ask each
  candidate registry for the set's manifests of that path. A digest no set
  names is still refused without asking any upstream for it.
- There is no migration: no agent in the field has pulled through the
  front, so the old form is not served.
