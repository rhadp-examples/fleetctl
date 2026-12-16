<!-- Generated from 04-registry-front.prd.json. Do not edit: change that file, or run specp 04-registry-front.prd.json --render. -->

# Let devices pull private images through a registry front that holds the credentials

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

### Name the front in the desired state

When the fleet service is configured with the front's two public addresses (new settings `FLEETD_REGISTRY_PUBLIC_URL`, the registry endpoint, and `FLEETD_REGISTRY_CREDENTIAL_URL`, the credential endpoint; one without the other stops `fleetd serve` at start), every image reference in a desired state it sends names the front instead of the upstream, `<front host>/<upstream host>/<path>@sha256:<hex>`, and the desired state carries the credential endpoint's address in a new field `registry_credential_url`. Releases, and what `fleetctl release show` prints, keep the upstream references. Without the settings, desired states are as today.

Setting or changing the two settings and restarting the fleet service gives every device a new desired state, with a new change number. On the device this changes nothing that runs: an app whose image has the same digest under another registry host is the same revision (no pull, no restart, no hold in safe mode), and the OS image is already compared by digest. Only the next pull goes to the new place.

The registry endpoint must present a certificate that the device image's trust store accepts (a public CA): Podman, skopeo and bootc use the system trust, and nothing delivers a CA to them. The credential endpoint presents a certificate under the fleet's CAs, which the app agent trusts as it trusts the broker's, also after a CA replacement.

A reference whose upstream host carries a port cannot be written in that form. With a front configured, a change that would put such a reference into a device's desired state leaves that device's desired state as it was, and the device carries the condition `upstream-port` (new) naming the image, shown where conditions are shown today.

### Pull through the front on the device

The app agent asks the credential endpoint the desired state names for a pull credential before it pulls an image that names the front, and keeps it in memory until 1 h before it expires, or until the front answers `401`, when it asks once more.

The app agent pulls app and feature images with the credential, in QM or on the host of an image without QM.

For an OS image that names the front, the app agent passes the credential with the stage request over the host link. The host agent uses it for `skopeo inspect` and for `bootc switch`, and removes it from the host when the stage ends, whatever its outcome. A host agent that receives no credential stages anonymously, as today.

The credential is never written to persistent storage on the device, never put in a process's argument list, and never logged. Files that hold it are under `/run` with mode `0600`.

The front refusing the credential request (`401`) or a pull (`403`) fails that app update or that stage the way a failed pull fails it today, with the front's reason in the failure's `reason`. The front unreachable or answering `503` is a failed pull, retried as pulls are retried today.

Constraint: the device follows a redirect the front answers a blob request with (`fs-redirect-ready`).

### Flow: Roll out a release of private images

On OpenShift the operator creates the Secrets with the upstream credential and the signing key and applies `deploy/openshift`, which starts the front and sets the fleet service's two registry settings; runs `fleetctl release create` with an OS image and an app image from a private repository and `fleetctl fleet set <fleet> --release <r> --wait`. The fleet service works out the desired state with the front's references, publishes the device's image set to the broker, and nudges the device; the app agent fetches the desired state, asks the credential endpoint for a credential with its device certificate, pulls the app image through the front, and asks the host agent to stage the OS image with the credential; the host agent checks the label with skopeo and stages with bootc through the front; the device reboots, the host agent's post-boot check passes, and `fleetctl fleet set --wait` returns with the device's OS update `updated` and the app `active healthy`. The front's log shows each manifest and blob request of that DID served.

### Run the examples with private packages

A new switch in `examples/config.env` (`PRIVATE=on`, default `off`) is for a fleet service and front on OpenShift: the example scripts then no longer tell the user to make a package public, and `examples/README.md` gains a section that says how to make the packages private, create the front's credential Secret, and run the scenarios. With `PRIVATE=off` every script behaves as today. `PRIVATE=on` against a fleet service with no front configured is refused by the script that notices first, with a message naming the settings.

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

## Sequencing

1. **registry_front_service**: `fleetreg` itself: its two endpoints, the data the fleet service publishes for it over the broker, pull credentials, authorization by desired state, and the upstream; its deployment on OpenShift. Tested with an HTTP client and a test registry; no device change.
2. **pulls_through_registry_front**: The fleet service's rewritten references, the app agent's and host agent's use of the credential, and the end-to-end rollout of private images, the examples included. After: registry_front_service.

## Dependencies

- 04 `enrollment` (draft, every task done): the device certificate and the list of enrolled devices.
- 06 `fleet_service_openshift` (draft, every task done): the manifests and cert-manager issuers the front's deployment joins.
- 09 `device_link` (active, every task done): the broker, whose pattern the front follows.
- 10 `device_reconcile` (active, every task done): the desired state, whose references change.
- 11 `qm_app_updates` and 14 `features_on_demand` (active, every task done): the app pulls that take the credential.
- 12 `os_image_updates` (active, every task done): the stage request over the host link, which gains the credential.
- 15 `certificate_renewal` (active, every task done): the CAs devices trust after a replacement.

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
