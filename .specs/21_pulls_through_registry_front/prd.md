---
spec_id: "21"
spec_name: "pulls_through_registry_front"
title: "Pull private images on devices through the registry front"
status: "active"
created_at: "2026-12-16T08:07:33Z"
intent_hash: "f596432a788e932c60b94aefddb1d3f607813bb64d2277f70ee430110ff7907e"
contract_hash:
  requirements.json: "bf4cca8376a2487fc720701287638b15310ac2725cd45260b0e945dd7da02f66"
  tasks.json: "758d0d917383c9c8d3b32d986bc7ff38ea28b754d1e2921e73f63204b99920b5"
schema_version: 3
source: ".specs/prd/04-registry-front.prd.json"
---

# Pull private images on devices through the registry front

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
- `fleetreg` itself: its endpoints, pull credentials, authorization and upstream fetches, the data the fleet service publishes for it, and its deployment. They are package 20, `registry_front_service`, which this package builds on.

## Background

- Today every image a device pulls must be public. Nothing on a device handles registry credentials: the app agent pulls app images with `podman pull <repo>@<digest>` (in QM, or on the host of an image without QM), and the host agent checks an OS image's `device.type` label with `skopeo inspect` and stages it with `bootc switch`, all anonymously.
- An enrolled device has a client certificate from the fleet's CA with its DID as the common name. The key and certificate are kept by the app agent in its state directory, `/var/lib/app-agent`, which is inside QM on a QM image: the host, where bootc and skopeo run, holds no key of the device. The app agent renews the certificate over its broker connection, and a CA replacement moves every device onto the new CA without enrolling again.
- The broker is already a service of its own beside the fleet service: `fleetd broker`, from the same container image, with its own Deployment, Service and passthrough Route on OpenShift, and started by `fleetd local up` locally. It has no database: the fleet service publishes the list of enrolled devices and the trusted CAs to it, retained, on `fleet/broker`, and the broker drops a device within 2 s of its leaving the list.
- A release names its OS image and every app image pinned, `<repository>@sha256:<hex>`; `fleetctl release create` refuses an unpinned one. The fleet service works out each device's desired state from its fleet, its override and its type's default release, and the device fetches it over the broker. The desired state therefore names, for each device, every image it may need: the OS image, the apps, and the features offered to it.
- The device's pulling tools take credentials and CAs without code of ours in them: Podman and skopeo take `--authfile` and `--cert-dir`, and read `/etc/containers/certs.d/<host>/`; bootc reads `/run/ostree/auth.json`. Host `/etc` is transient on these images: anything written there at run time is gone after a reboot.

## Requirements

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

Settled while this package was written, from the code:

1. **Scope** This package is the second part of the split of `.specs/prd/04-registry-front.prd.json`. Why: the person confirmed the split.
2. **Where references are rewritten** In what the device is given (`fleets.Deliver`), never in the stored desired state. Why: releases, `fleetctl` output and the image sets package 20 publishes keep the upstream references, and an app's `revision` stays the digest over the release's reference, so a rewrite is no new revision for the fleet service either.
3. **`registry_host`** The desired state carries, beside `registry_credential_url`, the new field `registry_host`: the front's host as it stands before the references. The agents use the credential for an image whose registry host is that one, and pull every other image as they do without a front. Why: a reference with a port is given unprefixed (decision 12), and the device's credential must never be offered to another registry.
4. **A new change number when the settings change** The fleet service keeps the two settings it last started with in its database and, when it starts with others, gives every device a new change number in one change. Why: the PRD wants every device to fetch the new references.
5. **Same revision, another reference** The app agent compares a kept revision with the desired one without the image reference, and goes on using the reference it holds, also when it puts a unit back after a restart. Why: `Revision` equality includes the image today, which would make every app a new revision when the front is switched on, and putting back must keep working with no network.
6. **Reasons** A refused credential request fails the update with reason `registry-<error>` (`registry-not-enrolled`, `registry-untrusted`, `registry-expired`, `registry-no-certificate`); a pull or stage the front refuses stays `pull-failed`, because Podman and bootc report no reason the agents could pass on; the front's log has it. Why: only the credential request is made by the agents themselves.
7. **Asking once more** After any failed pull or stage attempt the app agent forgets its credential, so the next attempt asks for a new one. Why: the agents cannot see the front's `401` through Podman and bootc.
8. **How the tools get the credential** Podman through the environment variable `REGISTRY_AUTH_FILE`, skopeo through `--authfile`, bootc through `/run/ostree/auth.json`. Why: none of the three puts the credential into an argument list, and Podman's arguments stay as the device tests' stand-ins know them.
9. **A stage is not resumed with a credential** The host agent keeps no credential: a stage that ends with the host agent's restart is asked for again by the app agent, with a credential. Why: the host agent's state file is persistent storage.
10. **On OpenShift the front is always on** `deploy/openshift/base` sets the fleet service's two registry settings from the front's two Routes. Why: the PRD's flow has the manifests set them, and package 20 always deploys the front.
11. **The examples' check** With `PRIVATE=on`, `examples/config.env` requires `REGISTRY_URL`, the front's registry endpoint, and `examples/bin/release` refuses unless `GET $REGISTRY_URL/healthz` answers 200. Why: no API of the fleet service says whether a front is configured.

12. **A reference with a port that is already in a desired state** when the settings are first set is given to the device as the release names it, without the front's prefix. Why: the form cannot be written, and the device pulls it directly as before.
13. **A reference without a registry host** (`acme/app@sha256:…`) is rewritten to `<front host>/docker.io/acme/app@sha256:…`, and one of a single part (`nginx@sha256:…`) to `<front host>/docker.io/library/nginx@sha256:…`; a tag beside the digest stays in the reference. Why: the front reads the first path part as the upstream host, and package 20 holds such a reference as `docker.io/…`.
14. **A database without remembered settings** counts as last started without them. Why: a fleet service from before this package ran without a front.
15. **The credential endpoint unavailable before a stage** leaves the OS update `staging`; the app agent asks again at its next look, at most every 10 s, without a limit, as it does while the host agent does not answer. Why: the OS driver has no attempts to count; three attempts are the app reconciler's.
16. **`"credential": null`** in a stage request is no credential.
17. **The smoke check's upstream** is package 20's `registrytest` registry standing in for `ghcr.io`, the host of the test device type's OS image repository `ghcr.io/ns/os`, which the front dials through its test-only option `UpstreamDial`, with a certificate for that name; the stand-ins reach the front's registry endpoint over plain HTTP, which on OpenShift the Route's TLS wraps. Why: a reference with a port is refused by this package's own rule, and `registry.Start` serves the registry endpoint without TLS.

18. **A device connected while the settings change** is nudged when the fleet service has connected to the broker, not at the change itself, which is made before the fleet service serves. Why: a nudge needs the broker connection.
19. **An operator's force** for a device lapses when the settings change, as it does with every new change number. Why: a force is bound to the number of the change it was given for.
20. **Hosts are read with `catalog.SplitReference`** of package 20: a reference's registry host, and whether it carries a port, are what that function returns, after the digest and the tag are taken off.
21. **Private mode covers what devices pull.** `examples/bin/os-image` and `examples/bin/device` pull from `ghcr.io` themselves when they build and flash, outside the front, and the scripts give them no login. The README says so and gives the order: build and flash while the packages are public, then make them private and run the releases and updates with `PRIVATE=on`.

22. **A reference `catalog.SplitReference` cannot read** (an unchecked OS image repository of a device type) is given to the device as it is, without the front's prefix and without a condition. Why: package 20 leaves it out of the image set, and what the device did with it before stays what it does.

## Dependencies
- 20 `registry_front_service` (draft, no task done): the front, its credential endpoint and the image sets it authorizes by. This package cannot be implemented before it.
- 06 `fleet_service_openshift` (draft, every task done): the manifests the fleet service's settings are added to.
- 10 `device_reconcile` (active, every task done): the desired state and its delivery, whose references change.
- 11 `qm_app_updates` and 14 `features_on_demand` (active, every task done): the app and feature pulls that take the credential.
- 12 `os_image_updates` (active, every task done): the stage request over the host link, which gains the credential.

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
