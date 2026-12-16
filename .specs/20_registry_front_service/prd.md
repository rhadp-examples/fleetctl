---
spec_id: "20"
spec_name: "registry_front_service"
title: "Run a registry front that serves each enrolled device only the images of its desired state"
status: "active"
created_at: "2026-12-16T07:47:52Z"
intent_hash: "f596432a788e932c60b94aefddb1d3f607813bb64d2277f70ee430110ff7907e"
contract_hash:
  requirements.json: "fa267f4f62751a3ada2225682ab47ebc7a29a5f5927641cba3e46dccf97e3b4a"
  tasks.json: "f366fb855f5709b48e94f4ab1767605f5dad7afe50d05b906f232dbf71e4b3fc"
schema_version: 3
source: ".specs/prd/04-registry-front.prd.json"
---

# Run a registry front that serves each enrolled device only the images of its desired state

## Intent

Let a fleet use OS images and app images kept in private registries, with no registry credential anywhere on a device or in its image. A registry front, a service of its own beside the fleet service, holds the credentials for the upstream registries and lets each enrolled device pull exactly the images its desired state names, on the strength of the identity the fleet already gave the device at enrollment.

## Goals

- A device whose desired state names an OS image in a private registry stages, activates and reports it `updated`, with no registry credential in its image, its seed or its storage.
- A device installs an app or a feature whose image is in a private registry, and reports it `active healthy`, on QM images and on images without QM.
- A device can fetch no manifest and no blob of an image its current desired state does not name: the front answers `403` with error code `DENIED`.
- Within 10 s of `fleetctl device delete <did> --confirm`, every request of that device to the front is refused, whatever credential it holds.
- No response of the front, and no line of its log, contains an upstream registry credential.
- The front runs on OpenShift from `deploy/openshift` as pods of its own, and devices pull through it there. Locally `fleetreg` runs for its own checks only: `make cloud-up` does not start it and local fleets pull from the upstream as today.
- With the fleet service and the front on OpenShift, the example scenarios in `examples/README.md` pass with their OS and app image packages private, through a documented optional switch; without the switch they run with public packages as today.
- A device pulls every image through the front alone: it needs no network route to any upstream registry or its storage hosts.

## Non-goals

- Storing or caching images in the front, serving blobs from a CDN, and sites without a route to the upstream registries. A later PRD; the device side is ready for it (`fs-redirect-ready`).
- Pushing images, listing tags and the catalog through the front. The front only serves pulls by digest.
- Short-lived upstream credentials the front would request itself (GitHub App installation tokens, ECR authorization tokens, cloud workload identity). The front takes one static credential per upstream registry; other sources are a later PRD.
- Verifying image signatures. Every reference a device pulls is pinned by digest, which already fixes its content.
- Pulls at build time (`make image`, `make device-image`, `examples/bin/os-image`). aib and caib already take their own registry credentials.
- Showing pulls in `fleetctl`, the REST API or the MCP server. The front's log is the record.
- Moving devices whose agents cannot ask the front for a credential. No such device is in the field: every device image must carry the agents of this PRD before `FLEETD_REGISTRY_PUBLIC_URL` is set, and the documentation says so.
- Devices pulling through a front that runs locally. The front's registry endpoint needs a certificate the device image's trust store accepts, which a local run does not have.
- Upstream registries named with a port (`localhost:5000/app`) behind a front; see `dsr-port`.
- Naming the front in desired states, the app agent's and host agent's use of the pull credential, the end-to-end rollout of private images to a device, and the examples' private mode. They are the second package of this PRD, `pulls_through_registry_front`, which depends on this one. The goals above that name a device's OS update, its apps, and the examples are met only with that package.

## Background

- Today every image a device pulls must be public. Nothing on a device handles registry credentials: the app agent pulls app images with `podman pull <repo>@<digest>` (in QM, or on the host of an image without QM), and the host agent checks an OS image's `device.type` label with `skopeo inspect` and stages it with `bootc switch`, all anonymously.
- An enrolled device has a client certificate from the fleet's CA with its DID as the common name. The key and certificate are kept by the app agent in its state directory, `/var/lib/app-agent`, which is inside QM on a QM image: the host, where bootc and skopeo run, holds no key of the device. The app agent renews the certificate over its broker connection, and a CA replacement moves every device onto the new CA without enrolling again.
- The broker is already a service of its own beside the fleet service: `fleetd broker`, from the same container image, with its own Deployment, Service and passthrough Route on OpenShift, and started by `fleetd local up` locally. It has no database: the fleet service publishes the list of enrolled devices and the trusted CAs to it, retained, on `fleet/broker`, and the broker drops a device within 2 s of its leaving the list.
- A release names its OS image and every app image pinned, `<repository>@sha256:<hex>`; `fleetctl release create` refuses an unpinned one. The fleet service works out each device's desired state from its fleet, its override and its type's default release, and the device fetches it over the broker. The desired state therefore names, for each device, every image it may need: the OS image, the apps, and the features offered to it.
- The device's pulling tools take credentials and CAs without code of ours in them: Podman and skopeo take `--authfile` and `--cert-dir`, and read `/etc/containers/certs.d/<host>/`; bootc reads `/run/ostree/auth.json`. Host `/etc` is transient on these images: anything written there at run time is gone after a reboot.

## Requirements

### Run the registry front

The front is a program of its own, `fleetreg` (new, under `cmd/fleetreg`), with a container image of its own that CI builds and pushes beside the fleet service's, as `ghcr.io/rhadp/fleetreg`. It has two endpoints. The registry endpoint speaks the pull half of the OCI Distribution API: `GET` and `HEAD` of `/v2/`, of manifests by digest and of blobs by digest; pushes, tag lists and `_catalog` are answered `405` with error code `UNSUPPORTED`. The credential endpoint is where a device trades its certificate for a pull credential (`device-credential`).

It takes its two listen addresses (defaults: registry `:8884`, credential `:8885`), the credential endpoint's server certificate and key, the fleet's CA bundle, the signing key file, the upstream credential file, and the broker's address with its client certificate and key, from flags or environment. A setting it cannot use (a file that cannot be read, a certificate that does not match its key, a credential file that is not valid, a missing or empty signing key) stops it at start with exit code 1 and one log line naming the setting; a misused flag exits 2.

The upstream credential file names, per upstream registry host, a user name and a password or token. A registry it does not name is reached anonymously. The file is read at start; changing it takes a restart.

Locally `fleetreg` is started by hand or by its tests, against a test registry; `make cloud-up` and `make cloud-down` do not start or stop it, and `fleetd local up` does not set `FLEETD_REGISTRY_PUBLIC_URL`.

`deploy/openshift` runs the front from its own image as a Deployment of its own with 2 replicas and rolling updates, under `restricted-v2`, writing nothing to disk. The registry endpoint is served plain HTTP inside the cluster behind an edge Route that presents the router's publicly trusted certificate; that Route's timeout is raised so that a transfer is not cut while bytes flow. The credential endpoint is behind a passthrough Route, with a server certificate from cert-manager under `fleetd-ca`. The upstream credential file and the signing key come from Secrets the operator creates; a client certificate for the broker comes from cert-manager.

Constraint: the front does not open the fleet service's database and makes no request to the fleet service. What it knows of devices and their images it reads from the broker (`front-data`).

Any number of `fleetreg` processes may serve the same devices. A request gets the same answer from each. A pull credential is signed with the signing key, a secret file the operator provides to every replica, so one issued by any replica is accepted by all, also after restarts. Replacing the signing key makes every credential issued before invalid; devices ask for a new one at the next `401`.

Constraint: devices follow a redirect the front answers a blob request with, so a later cache or CDN can serve blobs without a change on devices. Today the front never redirects.

A replica serves at most 1000 requests at a time; one more is answered `503` with `Retry-After: 10`. A `Range` header on a blob request is passed to the upstream and its partial answer passed back, so a broken download resumes. A transfer has no overall time limit.

### Tell the front which devices are enrolled and what each may pull

The fleet service publishes to the broker, retained, the list of enrolled devices with the CAs devices are trusted under, and for each device the image references of its current desired state: the OS image, every app image, and the image of every feature offered to it. It publishes a device's set inside 5 s of the change that alters its desired state, and the list inside 5 s of an enrollment or a deletion.

`fleetreg` connects to the broker with a client certificate under the fleet's CA whose common name is `fleet-registry` (new). The broker admits that name beside `fleet-service`, lets it read this data and publish nothing, and lets no device read it.

The data is retained, so a `fleetreg` replica that starts while the fleet service is down still gets it from the broker. While the broker is unreachable a replica reconnects with a back-off of at most 30 s and serves from what it has.

A payload `fleetreg` cannot read is logged (`invalid-front-data`) and ignored; the data it had stays.

Constraint: it works for 29 000 devices, the broker's limit for the list of enrolled devices.

### Give an enrolled device a pull credential

A device proves who it is at the front's credential endpoint with its device certificate, the one it holds the broker connection with, and gets in return a pull credential: a user name, a password and an expiry. The registry endpoint accepts the credential (HTTP Basic, as Podman, skopeo and bootc send it) as the device's identity.

`POST /credential` over mutual TLS, by a client whose certificate is under a CA the fleet trusts, valid now, and whose DID is enrolled, is answered `200` with JSON `{"username": "<did>", "password": "…", "expires_at": "<RFC 3339 time>"}`; the credential expires 24 h later.

No client certificate, one under no trusted CA, an expired one, or a DID that is not enrolled: `401`, a JSON error naming which (`no-certificate`, `untrusted`, `expired`, `not-enrolled`), and no credential.

Every registry request is checked again: a credential not signed with the signing key, an expired one, or one whose DID is no longer enrolled is answered `401` with error code `UNAUTHORIZED` and a `WWW-Authenticate: Basic` header. A device deleted in the fleet service is refused inside 10 s even with a credential that has not expired, and a transfer it has in progress is ended inside 10 s.

A registry request with no credential is answered `401` with `WWW-Authenticate: Basic`, as clients expect before they send one.

### Serve a device only the images its desired state names

The front serves a device the image references `front-data` gives for it, and nothing else. A change to a device's desired state takes effect at the front inside 10 s.

A manifest request by a digest of that set is served. A manifest request by any other digest, or by a tag, is answered `403` with `DENIED` (logged reason `not-in-desired-state`, or `tag` for a tag), and the upstream is not asked.

When a served manifest is an image index (several platforms), the manifests it lists may be fetched by that device too.

A blob may be fetched only when it is the config or a layer of a manifest that device may fetch, whichever replica served that manifest; any other blob is answered `403` with `DENIED`.

While a replica has not yet read the data from the broker, it answers every registry request `503` with `Retry-After: 10`.

Each request is logged as one JSON line: time, DID, repository, digest, kind (`manifest`, `blob`), the answer's status, and on a refusal the reason (`not-in-desired-state`, `not-enrolled`, `expired`, `upstream`). Never a credential.

### Fetch from the upstream registry with the front's credentials

An authorized request is answered from the upstream registry the reference names, with the credential the file gives for that registry, or anonymously when it gives none.

A manifest is fetched from the upstream and passed on byte for byte with its media type and digest; the front refuses (`502`, reason `digest-mismatch`) a manifest whose bytes do not hash to the digest asked for.

The front streams a blob to the device from the upstream, following the upstream's redirects itself (ghcr.io, Quay and ECR redirect to signed storage URLs), so the device connects to the front alone. A transfer the upstream breaks off is broken off to the device, which retries as it retries any pull.

The upstream's `404` is passed on as `404` (`MANIFEST_UNKNOWN`, `BLOB_UNKNOWN`). The upstream refusing the front's credential, answering `5xx`, sending no first byte within 30 s, or stalling for 30 s mid-transfer is answered `502` with reason `upstream` (or the transfer broken off), with the upstream's status in the log. The upstream's `429` is passed on with its `Retry-After`.

## Design Decisions

1. **Is the front a subcommand `fleetd registry` (same image, its own process and pod, as the broker), or a binary and image of its own?** The front is a binary of its own, `cmd/fleetreg`, with a container image of its own built by CI beside the others, run as its own process locally and its own Deployment on OpenShift. Why: The person wants it separate from fleetd.
2. **Does a device present its certificate on every registry request (mutual TLS throughout), or trade it once for a short-lived pull credential?** Trade the certificate for a pull credential: the app agent presents its device certificate once over mutual TLS and gets a user name, password and expiry, which Podman, skopeo and bootc send. Why: On a QM image the device key is inside QM, so the host has no certificate to present; a credential keeps the key where it is and works for all three tools.
3. **How long is a pull credential valid?** 24 h; the app agent asks for a new one 1 h before expiry. Why: Every request also checks enrollment, so the expiry only has to outlast the longest OS image download.
4. **How does a device come to pull from the front: the fleet service rewrites references in the desired state, or the device image carries `registries.conf` mirrors?** The fleet service rewrites every image reference in the desired state to `<front host>/<upstream host>/<path>@sha256:<hex>`; releases keep upstream names. Why: Needs nothing in the device image and follows any registry a release names.
5. **With a front configured, do all images go through it, or only those of registries the credential file names?** With a front configured, every image goes through it; public images are fetched by the front anonymously. Why: One rule, one place devices pull from, one log of every pull.
6. **Blobs: pass the upstream's redirect on (devices then also reach the upstream's storage hosts), or always stream through the front?** The front always streams blobs through itself; devices reach only the front. The device side follows a redirect from the front for a blob, so a later cache or CDN in front of it needs no change on devices. Why: One point devices connect to; caching and CDNs are foreseen for later.
7. **Which images may a device pull: only those of its current desired state, or also those of the one before it for a while?** Only the images of the device's current desired state: its OS image, its app images and the images of the features offered to it. Why: A device that loses an image mid-pull is nudged with its new desired state anyway.
8. **One front pod, or any number?** Any number of front replicas; `deploy/openshift` runs 2 with rolling updates. Every replica answers a request the same way, and a credential one issued is accepted by all, also after any or all of them restart. Why: The person wants the front to scale out from the start.
9. **Profile** Full: it crosses the fleet service, a new service, the app agent and the host agent end to end. Why: The flow passes four components.
10. **How does the front learn who is enrolled and what each device may pull?** The fleet service publishes it retained over the broker; `fleetreg` reads it with a client certificate of its own. Why: Works for any number of replicas and while the fleet service is down, and follows the broker's own list.
11. **How do devices with older agents keep working once the front is on?** No mechanism: no agents are in the field yet. Why: Nothing to migrate.
12. **Is an app whose image reference changes registry host, with the same digest, a new revision?** No: nothing is pulled or restarted. Why: Switching the front on must not disturb running apps.
13. **What answers a manifest request by tag?** `403 DENIED`, as for any image outside the desired state. Why: One refusal rule.
14. **Where does the secret come from that lets every replica accept a credential?** A key file the operator provides to every replica; `fleetreg` refuses to start without it. Why: Credentials outlive restarts and certificate renewals.
15. **How do Podman, skopeo and bootc trust the front?** The registry endpoint presents a publicly trusted certificate; devices use their system trust store. Why: Nothing has to be delivered to the host, whose `/etc` is transient.
16. **How is the front exposed on OpenShift?** Two endpoints: registry pulls through an edge Route with the router's public certificate, the credential request through a passthrough Route under the fleet CA. Why: Mutual TLS needs passthrough; the public certificate is the router's.
17. **How do local devices trust a local front?** They do not use one: locally the front runs for its own checks only. Why: A local run has no publicly trusted certificate.
18. **What about an upstream named with a port?** Not supported with a front: the device keeps its desired state and carries a condition. Why: The rewritten form has no place for a port.
19. **How far do the examples go?** An optional private mode on OpenShift; public packages stay the default. Why: The examples must keep running without a credential.
20. **Which limits?** 1000 requests at a time per replica, then `503`; `Range` passed through; a deleted device's transfers ended inside 10 s; no overall transfer time limit, a 30 s stall limit; ports 8884 and 8885. Why: Agreed as proposed.

Settled while this package was written, from the code:

1. **Scope** This package is the first part of the split of `.specs/prd/04-registry-front.prd.json`: `fleetreg` itself. Why: the person confirmed the split, and the second part builds on this one.
2. **Topics** `fleetreg` reads the list of enrolled devices and the CAs from the existing retained `fleet/broker`, and the devices' images from 4096 new retained topics `registry/images/<shard>`, where a device's shard is the first three characters of its DID; the payload is `{"devices": {"<did>": ["<repository>@sha256:<hex>", …]}}` for every device of the shard, and an empty retained payload for a shard without devices. Why: the list already holds what the front needs; the broker sends a new subscriber at most 8192 retained messages, so one message per device would not reach the front at 29 000 devices, while 4096 shards of about 7 devices each stay far below that and below the 1 MiB packet limit.
3. **Images of a device** are its desired state's `os_image`, the image of every entry of `apps`, and the image of every entry of `features`. Why: those are the references the device is ever told to pull.
4. **Not ready** A replica that has not received the list, and a request of an enrolled device whose image set has not arrived, are answered `503` with `Retry-After: 10`, never `403`. Why: retained messages arrive one by one, and a refusal that is only a delay must not fail an update.
5. **Settings** come from the environment alone, as the broker's do (`FLEETREG_…`); an unset required one exits 2 and names it, an unusable file exits 1. Why: `fleetd broker` set the convention.
6. **Credential form** The password is the expiry and an HMAC-SHA256 over the DID and the expiry under the signing key, which is at least 32 bytes. Why: any replica can check it with no shared state.
7. **Client certificates at the credential endpoint** are requested, not required, by TLS and checked by the handler. Why: only so can a refusal be the `401` with its reason that the requirements name.
8. **Upstream authentication** The front answers an upstream's `Bearer` challenge by fetching a token from the challenge's realm with the file's credential, and otherwise sends the credential as Basic. Why: ghcr.io, Quay and Docker Hub use the token flow.
9. **Upstream CA** An optional `FLEETREG_UPSTREAM_CA_FILE` adds CAs for upstream registries. Why: a private registry under a private CA, and the tests' own registry.
10. **Health** `GET /healthz` on the registry endpoint answers `200` once the list was read, else `503`; it needs no credential. Why: rolling updates of two replicas need a readiness probe.
11. **Too many requests** The 1001st request is answered `503` with error code `UNAVAILABLE`. Why: the distribution specification has no code for it, and clients retry a `503`.
12. **Local** Nothing in the Makefile starts `fleetreg`; `make build` builds `bin/fleetreg`. Why: the PRD keeps the front out of local fleets.

13. **Upstream host with a port** `fleetreg` accepts an upstream host with a port (`registry.example:5000`) as the first part of a request path and in an image set. Why: the limit on ports is in the references the fleet service rewrites for devices, which is the next package's; the front's own tests reach their registry at `127.0.0.1:<port>`.
14. **A deleted device's set** leaves with the next publication of its shard, which the fleet service makes when the devices of the shard change; `fleetreg` serves only DIDs of the list, whatever a shard still names, and keeps what a shard says of a DID the list does not name yet. Why: retained messages arrive in any order, and a deletion made while the fleet service was disconnected is repaired when it publishes every shard on connecting.
15. **A DID** is 32 lowercase hexadecimal characters, in topics, lists and user names. Why: it is the fleet service's own rule.
16. **Files that are renewed** The credential endpoint's certificate and key and the CA file are read for each connection, and the broker client certificate for each connection attempt, as the broker does; the signing key and the upstream credential file are read once. Why: cert-manager renews the first three.
17. **The log** has one `request` line for every request under `/v2/`, with `kind` `ping` for `/v2/` itself, and none for `/healthz`.
18. **Authorizing needs manifests** When a manifest of the device's set cannot be fetched to decide on an index entry or a blob: an upstream failure is answered `502`, and a manifest the upstream does not have names nothing. Manifests are kept in memory, least recently used first out, at most 1000, each at most 4 MiB.

19. **A reference without a registry host** (`acme/app@sha256:…`, which a release may name) is `docker.io/acme/app@sha256:…` to the front, and one of a single part (`nginx@sha256:…`) is `docker.io/library/nginx@sha256:…`; the fleet service publishes them in that form: a first part with no `.`, no `:` and other than `localhost` is no host. Why: it is the convention of the tools that pull.
20. **Manifests in memory are served from memory** A manifest request for a digest the front holds verified is answered without the upstream, and a `HEAD` is answered from a verified `GET`. Why: a digest names its bytes for good.
21. **Error codes beyond the distribution specification's** `UNAVAILABLE` for every `503` and `UPSTREAM` for every `502`.

22. **What the fleet service publishes of a reference** is host, path and digest: a tag a release names beside the digest is left out, and a reference that is not in the grammar of a release's image (a device type's OS image repository is not checked when it is created) is left out of the set and logged. Why: a device asks for a manifest by digest alone, and one bad repository must not cost a whole shard its images.
23. **The log's `detail`** names what `upstream` stands for: the upstream's status, or `timeout`, `connect`, `redirects`, `stalled` or `broken`.

## Dependencies
- 04 `enrollment` (draft, every task done): the device certificate and the list of enrolled devices.
- 06 `fleet_service_openshift` (draft, every task done): the manifests and cert-manager issuers the front's deployment joins.
- 09 `device_link` (active, every task done): the broker, which admits the front and carries its data.
- 10 `device_reconcile` (active, every task done): the desired state, whose images the fleet service publishes.

## Verified External API

The front uses the Go standard library only (`net/http`, `crypto/tls`); the registry protocol is the OCI Distribution Specification v1.1. The device tools were checked in the built device image `localhost/fleet-device-example-noqm:latest`.

### skopeo inspect

`--authfile string`, `--creds USERNAME[:PASSWORD]`, `--cert-dir PATH` (`skopeo inspect --help`). (skopeo 1.25.2-3.el10, in the device image.)

Status: **verified**

### podman pull

`--authfile string` (or `REGISTRY_AUTH_FILE`), `--creds USERNAME:PASSWORD`, `--cert-dir Pathname` (`podman pull --help`). (podman 6.2.0-2.el10, in the device image.)

Status: **verified**

### bootc's registry credentials

bootc reads `/run/ostree/auth.json` (then `/etc/ostree/auth.json`, `/usr/lib/ostree/auth.json`) for `bootc switch`: the binary holds the path `ostree/auth.json`, but the order was not read. (bootc 1.17.5-1.el10, in the device image.)

Status: **unverified**

### OCI Distribution Specification

Pull endpoints `GET/HEAD /v2/<name>/manifests/<reference>` and `/v2/<name>/blobs/<digest>`; error codes `UNAUTHORIZED`, `DENIED`, `MANIFEST_UNKNOWN`, `BLOB_UNKNOWN`, `UNSUPPORTED`, `TOOMANYREQUESTS`.

Status: **verified**

## Glossary

- **registry front**: The new service that devices pull every image through; it holds the upstream credentials and serves each device only its own images.
- **upstream registry**: The registry a release's image reference names, such as `ghcr.io`, where the image is actually kept.
- **pull credential**: A user name and password the front's credential endpoint issues to one enrolled device for its device certificate, signed with the front's signing key, accepted only by the front, for 24 h.
- **signing key**: A secret the operator gives every `fleetreg` replica, with which pull credentials are signed and checked.
