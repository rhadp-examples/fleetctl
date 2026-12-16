---
spec_id: "22"
spec_name: "front_image_paths"
title: "Name an image at the registry front by its path alone"
status: "active"
created_at: "2026-12-16T21:06:01Z"
intent_hash: "a723e2791b5dabb5358e17e6f1ba5b93309f02dff5f915494997e3851be8cab1"
contract_hash:
  requirements.json: "41b110792ddc08c8d6b5d9ac1d607df87e65bed95d026319facf49566609ca10"
  tasks.json: "71d7a5fd62ba6d73bca87c063805dbd4c045389821569ace3bfafb6e86fa2d89"
schema_version: 3
source: ".specs/prd/05-front-image-paths.prd.json"
---

# Name an image at the registry front by its path alone

## Intent

A device pulls every image through the registry front as `<front host>/<path>@<digest>`, with no upstream registry in the reference. The front works out from the requesting device's own desired state which upstream registry a path is in. Images in a registry whose address carries a port, such as OpenShift's internal registry at `image-registry.openshift-image-registry.svc:5000`, become pullable through the front, and a device no longer learns where its images are kept.

## Goals

- With the front configured, every `os_image` and `image` of the desired state a device is given is `<front host>/<path>@sha256:…`, where `<path>` is the reference's repository path without its registry host; no delivered reference names an upstream registry.
- A release whose app, feature or OS image is in a registry with a port (`host:5000/acme/app@sha256:…`) reaches a device with the front configured, and the device installs it and reports it as it would any other image; the condition `upstream-port` is no longer given.
- The front serves a manifest or blob request for `<path>` from the upstream registry that the requesting device's own image set names for that path, and from no other.
- Revisions, the stored desired state, what `fleetctl` prints, what the fleet service publishes for the front, the agents and the host link are unchanged: no app is pulled again or restarted because of this change.

## Non-goals

- Aliases or address maps for upstream registries in the front's settings. Not needed once the path alone names an image.
- Serving the form `<front host>/<upstream host>/<path>` beside the new one. No agent that pulls through the front is in the field yet, so nothing has to be migrated.
- Any change on the device: the app agent, the host agent and the host link. They treat an image under `registry_host` as one to pull with a credential, which the new form still is.
- Caching, CDNs and pushing through the front, as in PRD 04.
- Creating the internal registry's credential for the front (the service account, its role, its token) in the manifests, and further upstream CAs beside the service CA on OpenShift. The operator does both; the docs say how.

## Background

- Today the fleet service rewrites each image reference a device is given to `<front host>/<upstream host>/<path>@<digest>` (`through` in `internal/fleets/desired.go`; Docker Hub references get `docker.io` and `docker.io/library`). The front reads the first part of a requested repository as the upstream registry and the rest as the path (`parseV2`, `own` and `mayFetch` in `internal/registry`). Decided in ADR 41.
- A repository name cannot hold a colon, so an upstream registry with a port has no name in that form. With the front configured, a change that would give a device such an image is held back: the device keeps its previous desired state and carries the condition `upstream-port` (`ConditionUpstreamPort`, `internal/fleets/membership.go`). This rules out OpenShift's internal registry, whose service address is `image-registry.openshift-image-registry.svc:5000`, which only the front, running in the cluster, could reach.
- The front already holds each device's image set: the fleet service publishes, per device, every image of its desired state as `<host>/<path>@sha256:…` (`PublishedImage`, `ImageSets`), with the port where the host has one, and the front authorizes every request against the requesting device's set. Fetching from an upstream with a port works today (`internal/registry/upstream.go`); only the device-side name is missing.
- The agents compare an OS image by its digest and an app by its revision, which is worked out from the upstream reference before the rewrite; an app whose delivered reference alone changed keeps what it holds (ADR 41). So a new delivered form pulls nothing again.

## Requirements

### Deliver references without the upstream host

With `FLEETD_REGISTRY_PUBLIC_URL` and `FLEETD_REGISTRY_CREDENTIAL_URL` set, the fleet service gives a device each `os_image`, app `image` and feature `image` as `<front host>/<path>@<digest>`: `ghcr.io/acme/app@sha256:…` becomes `<front host>/acme/app@sha256:…`, `registry.example.com:5000/acme/app@sha256:…` becomes `<front host>/acme/app@sha256:…`, `acme/app@sha256:…` (Docker Hub) becomes `<front host>/acme/app@sha256:…`, and `app@sha256:…` becomes `<front host>/library/app@sha256:…`. A tag the reference names besides its digest is kept after the path, as today. An app without an image keeps none, and what is no reference in the grammar of a release's image stays as it is. `registry_host`, `registry_credential_url` and every `revision` are as today. Without the two settings nothing changes.

### Give images of a registry with a port

The condition `upstream-port` is no longer given: a change that names an image in a registry with a port reaches the device like any other change, with or without the front. A device that carries the condition when the fleet service first starts with this change gets nothing special: it keeps its desired state and the condition until its desired state is next worked out, for a change of any kind, which then gives it the held-back change and drops the condition.

### Resolve a path through the device's image set

The front reads the whole repository of a request under `/v2/` as a path. For a manifest request, it serves `<path>@<digest>` when the requesting device's image set names `<host>/<path>@<digest>` for some host, or names an index there that lists the digest, and fetches it from that host. For a blob request, it serves the blob when a manifest of the device's set under `<path>` names it as its config or a layer, and fetches it from the host of that manifest. Each failure is answered as today: a path or digest the device's set does not name is 403 `DENIED` with reason `not-in-desired-state`, without asking any upstream; a device with no set yet is 503 `not-ready`; an upstream failure is 502 with reason `upstream`. A request in the old form, `<upstream host>/<path>`, is a path like any other and is refused with `not-in-desired-state` unless the device's set names that path. When one device's set names the same path under two hosts (`ghcr.io/acme/app@…` and `quay.io/acme/app@…`), the front resolves by content and no condition is given: a manifest is fetched from the host whose entry, or whose index, names its digest; a blob from the host of the manifest of the set that lists it. When two hosts qualify, the content is the same by its digest, and the front takes the first host in ascending byte order; that host's failure is answered as any upstream failure, without trying the other.

### Log what was resolved

Each `request` line the front writes names as its `repository` the upstream repository the path resolved to, `<host>/<path>` (`ghcr.io/acme/app`, `registry.example.com:5000/acme/app`), so an operator sees where the image came from. For a request that resolved to none, such as one refused with `not-in-desired-state`, it is the path as the device asked for it. The other fields are as today.

### Trust OpenShift's internal registry on OpenShift

The manifests in `deploy/openshift` give the front the cluster's service CA as its upstream CA file (`FLEETREG_UPSTREAM_CA_FILE`), from a ConfigMap that OpenShift's service CA operator fills (new), so the front trusts `image-registry.openshift-image-registry.svc:5000` with no file of the operator's. The credential stays the operator's: an entry for `image-registry.openshift-image-registry.svc:5000` in the `fleetreg-upstream` Secret, with a service account's long-lived token as its password. The ConfigMap is annotated `service.beta.openshift.io/inject-cabundle: "true"`, and the pod mounts its key `service-ca.crt`; until OpenShift has filled it, the pod waits, as it waits for its Secrets today. `docs/openshift.md` and `docs/registry.md` say how to let the front pull from the internal registry: the service account, its `system:image-puller` role in the namespace, its token Secret, and the credentials entry. A cluster check of `test/e2e` (`openshift_test.go`) pushes an app image to the internal registry, creates a release with its `…svc:5000` reference, and has a device pull it through the front.

### Flow: A device pulls an app from a registry with a port through the front

An operator creates a release whose app image is in a registry with a port, served only to the front with a credential, and sets it on a fleet. The fleet service gives the device `<front host>/<path>@<digest>`; the app agent asks the front for a credential and pulls; the front resolves the path through the device's image set, fetches from the registry with the port, and serves the image; the device reports the app `active healthy` and no condition. An OS image of a registry with a port is staged the same way through the host agent.

## Design Decisions

1. **What happens when one device's desired state names the same path in two registries?** The front resolves by content, and no condition is given: a manifest goes to the host whose entry or index names its digest, a blob to the host of the manifest that lists it; when two hosts qualify, the first in ascending byte order. Why: Content is identified by its digest, so two hosts that both qualify hold the same bytes; refusing would hold back a desired state that can be served.
2. **What happens to devices that already carry `upstream-port`?** Nothing special: a device that carries `upstream-port` keeps it and its desired state until its desired state is next worked out, for a change of any kind. Why: No front is in use with devices yet; a dedicated rework is not worth its code.
3. **Does this PRD also make OpenShift's internal registry work as an upstream out of the box?** Yes, in part: the OpenShift manifests give the front the cluster's service CA as its upstream CA file; the credential stays the operator's, documented. Why: The internal registry is the case that motivated this PRD, and trusting it is the part an operator cannot do without editing the manifests.
4. **What does the front log as a request's `repository`?** The upstream repository the path resolved to, `<host>/<path>`; the path as asked when it resolved to none. Why: An operator reading the log needs to know which registry an image came from.
5. **How is a Docker Hub image of a single name delivered?** As `<front host>/library/<name>`, the path the front is told for it. Why: The front's image set names it `docker.io/library/<name>`, and Podman does not add `library/` for a registry other than Docker Hub.
6. **Is the old form `<front host>/<upstream host>/<path>` still served?** No. There is no transition period. Why: No agent that pulls through the front is in the field yet (answered in the review of PRD 04).

## Dependencies

- 20 `registry_front_service` (active, every task done): the front whose repository naming this changes.
- 21 `pulls_through_registry_front` (active, every task done): the rewrite and the condition `upstream-port` this changes. This PRD supersedes their naming of the front's repositories and the condition; everything else of both stays.
- ADR 41: its decisions on the rewrite's form and on registries with a port are replaced; a new ADR records the new form.

## Verified External API

### OpenShift service CA injection

A ConfigMap annotated `service.beta.openshift.io/inject-cabundle: "true"` is filled by the service CA operator with the key `service-ca.crt`, the CA that signs the serving certificates of services such as `image-registry.openshift-image-registry.svc`. Not read in this repository or in OpenShift's documentation during this PRD; to be confirmed on a cluster.

Status: **unverified**

## Glossary

- **path**: The repository part of an image reference without its registry host: `acme/app` of `ghcr.io/acme/app@sha256:…`, `library/nginx` of Docker Hub's `nginx`.
- **image set**: The images of one device's desired state as the fleet service publishes them for the front, each `<host>/<path>@sha256:…`.
