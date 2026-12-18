# The registry front

`fleetreg` is a registry devices pull their images through. It holds the
credentials of the registries the images really are in, the *upstream*
registries, so that no device does. A device shows it a pull credential,
which it gets for its device certificate, and is served the images of its own
desired state and no others.

The front is a program and an image of its own, beside the fleet service. It
writes nothing to disk. A blob is streamed from the upstream while the
device reads it; of manifests, which are small, it keeps the 1000 it used
last in memory, and no more than 64 MiB of them, each checked against its
digest.

A fleet service that is given the front's two addresses sends its devices
there: every image reference of the desired state a device is given names
the front, and the device's agents ask the front for the credential they
pull with ([How devices use it](#how-devices-use-it)). Without the two
settings the desired state names the upstream registries, as before, and
the front serves whoever asks it with a valid credential.

## Contents

- [How a pull goes](#how-a-pull-goes): the two endpoints and what happens
  at each.
- [How devices use it](#how-devices-use-it): the fleet service's two
  settings, the rewritten references, and what each agent does.
- [Running it](#running-it): the settings and the two Secrets an operator
  creates.
- [The pull credential](#the-pull-credential): how a device gets one and
  what it is.
- [What a device may pull](#what-a-device-may-pull): the rule, and the
  answers.
- [The upstream registries](#the-upstream-registries): credentials, limits
  and failures.
- [The log](#the-log): the events, and the reasons of a refusal.
- [On OpenShift](#on-openshift): the Deployment, the routes and the
  certificates.

## How a pull goes

```mermaid
sequenceDiagram
    participant D as Device
    participant F as Registry front (fleetreg)
    participant B as MQTT broker
    participant U as Upstream registry

    B-->>F: the enrolled devices, and each device's images (retained)
    D->>F: POST /credential, with the device certificate (credential endpoint)
    F-->>D: username, password, expires_at
    D->>F: GET /v2/<path>/manifests/sha256:… (registry endpoint, Basic)
    Note over F: credential signed by the front and not expired?<br/>device enrolled? which registry of its images has the path and the digest?
    F->>U: the same manifest, with the upstream's credential
    U-->>F: manifest
    F-->>D: manifest
    D->>F: GET /v2/<path>/blobs/sha256:…
    F->>U: the blob
    U-->>F: bytes
    F-->>D: the same bytes, as they arrive
```

The front has two endpoints:

| Endpoint | Default | Protocol | What it serves |
|---|---|---|---|
| Registry | `:8884` | plain HTTP, for a router or proxy that ends TLS in front of it | `/v2/…` of the OCI distribution API, read-only, and `/healthz` |
| Credential | `:8885` | TLS the front ends itself, with a server certificate under the fleet's CA | `POST /credential` |

They are two because they need TLS ended in different places. A container
tool must trust the registry as it trusts any registry, with a certificate
of a public CA, which a router has. A credential request is answered by who
the client certificate says the client is, which only the program that ends
the TLS connection can read
([ADR 40](adr/40-run-the-registry-front-as-a-program-of-its-own.md)).

A repository of the front is named by the image's path alone: the image
`ghcr.io/acme/app@sha256:…` is `<front host>/acme/app@sha256:…` there. The
front finds the registry in the requesting device's images, as the fleet
service publishes them: of the images whose path is the one asked for, it
asks the registry of the first, in ascending byte order of
`<host>/<path>`, that names the digest, or that holds an index of the
device's images listing it; for a blob, the first that holds a manifest of
the device's images, or one such an index lists, naming the blob. It
fetches the manifest or the blob from that registry alone, and answers its
failure as any upstream failure. A registry whose manifests of the device's
images cannot be read, while the front looks for an index, is passed over:
its failure is the answer only when no other registry names what was asked
for. Two
devices that name the same path in different registries are each served
from their own. A path none of the device's images has, the form
`<upstream host>/<path>` included, is refused (`not-in-desired-state`)
without asking any registry.

`GET /healthz` of the registry endpoint answers 200 once the front has read
the list of enrolled devices from the broker, and 503 before.

## How devices use it

The fleet service has two settings, set together or not at all:

| Setting | Value | Meaning |
|---|---|---|
| `FLEETD_REGISTRY_PUBLIC_URL` | `https://<host>` or `https://<host>:<port>` | the front's registry endpoint as devices reach it |
| `FLEETD_REGISTRY_CREDENTIAL_URL` | the same form | the front's credential endpoint as devices reach it |

One without the other, or a value of another form (another scheme, a path,
a query, user information), stops `fleetd serve` at start with one line
that names the variable, and nothing listens.

With both set, the desired state **as a device is given it** differs from
the stored one in this way and no other
([desired-state.md](desired-state.md#delivering-it-to-the-device)):

- `os_image` and each app's and feature's `image` name the front in place
  of the registry, with the reference's path, tag and digest:
  `ghcr.io/acme/app@sha256:…` and
  `registry.example.com:5000/acme/app@sha256:…` both become
  `<front host>/acme/app@sha256:…`, and `quay.io/acme/lane:1.2@sha256:…`
  becomes `<front host>/acme/lane:1.2@sha256:…`. A reference without a
  registry is Docker Hub's: `acme/app@…` becomes `<front host>/acme/app@…`
  and `app@…` becomes `<front host>/library/app@…`. A device is not told
  which registry an image is in. An app without an image keeps none, and
  what is no image reference is given as it is stored.
- `registry_host` is the front's host (with its port, when the URL has
  one), and `registry_credential_url` the credential endpoint's URL.
- Each `revision` is the one of the upstream reference: it does not change
  when the settings are set, changed or removed.

What `fleetctl device show` prints as `desired`, what a release holds and
what the fleet service publishes for the front keep the upstream
references.

**Setting, changing or removing the settings** gives every device a new
change number at the fleet service's next start, and one nudge once the
service has connected to the broker, so that each device asks for its
desired state again. A further start with the same settings changes
nothing and nudges nobody.

**A registry with a port**, such as OpenShift's internal registry
`image-registry.openshift-image-registry.svc:5000`, is served like any
other. A device that shows the condition `upstream-port`, which an earlier
version gave for such a change, keeps it until its desired state is next
worked out, for a change of any kind, and then takes that change
([ADR 42](adr/42-name-an-image-at-the-front-by-its-path-and-find-its-registry-in-the-devices-image-set.md)).

**On the device**, the agents treat an image under `registry_host` as one
to pull with a credential, and every other image as before
([device.md](device.md#pulling-through-the-registry-front)):

- The app agent asks `registry_credential_url` for a credential with its
  device certificate, keeps it in memory, and asks again once less than an
  hour of it is left. For a pull it writes the credential into an auth file
  of its own, which Podman reads through `REGISTRY_AUTH_FILE`, and deletes
  the file when the pull ends.
- For the OS image it sends the credential to the host agent with the stage
  request. The host agent writes it into the auth file bootc reads, gives
  the same file to `skopeo inspect`, and deletes it when the stage ends.

No program's arguments or log hold the credential.

**Before the settings are set, every device must run agents that know the
front.** An older app agent does not ask for a credential: it would pull
the front's references without one and be refused. Update the fleet's OS
image and the app agent first, then set the settings.

**An image whose reference alone changed is not pulled again.** A device
that runs `ghcr.io/acme/app@sha256:…` and is then given
`<front host>/acme/app@sha256:…` at the same revision keeps what it
runs: no pull, no restart, and its unit keeps the reference it was written
with
([ADR 41](adr/41-rewrite-image-references-for-the-front-when-a-device-is-given-its-desired-state.md)).

## Running it

`fleetreg` takes no flag and no argument. Its settings are variables of the
environment, most of which name files; `fleetreg --help` lists them. A
required one that is not set ends the start with one line on standard error
(`fleetreg: FLEETREG_TLS_CERT_FILE is not set`) and exit code 2. A file that
cannot be used, or an address that cannot be listened on, ends it with a
line and exit code 1; for a file, the line names its variable.

| Variable | Meaning |
|---|---|
| `FLEETREG_TLS_CERT_FILE`, `FLEETREG_TLS_KEY_FILE` | The credential endpoint's server certificate and key, PEM. Read for each connection, so a renewed certificate needs no restart. |
| `FLEETREG_CA_FILE` | The CA certificates that device certificates and the broker's certificate are under, PEM. |
| `FLEETREG_SIGNING_KEY_FILE` | The key pull credentials are signed with: 32 bytes or more, of any content. |
| `FLEETREG_UPSTREAM_CREDENTIALS_FILE` | The credentials of the upstream registries, see below. |
| `FLEETREG_BROKER_URL` | The broker, `tls://host:port`. |
| `FLEETREG_BROKER_CLIENT_CERT_FILE`, `FLEETREG_BROKER_CLIENT_KEY_FILE` | The certificate the front shows the broker, common name `fleet-registry`, and its key. |
| `FLEETREG_REGISTRY_ADDR` | Optional: where the registry endpoint listens. Default `:8884`. |
| `FLEETREG_CREDENTIAL_ADDR` | Optional: where the credential endpoint listens. Default `:8885`. |
| `FLEETREG_UPSTREAM_CA_FILE` | Optional: CA certificates of upstream registries, beside the system's. |

The upstream credential file names a user and a password for each upstream
host, and may name none:

```json
{"registries": {"ghcr.io": {"username": "acme-pull", "password": "…"}}}
```

An upstream that is not in the file is asked without a credential, which is
enough for public images.

**Any number of fronts run side by side.** Each reads the same data from the
broker, and each accepts the credentials any of them issued, because all
hold the same signing key. Replacing the signing key makes every credential
issued so far invalid; a device then asks for a new one.

**Nothing local starts a front.** `make cloud-up` and `fleetd local up` run
the fleet service and the broker alone. To try the front on your machine,
build it with `make build` and start `bin/fleetreg` with the variables above.

On `SIGTERM` or `SIGINT` the front stops listening, ends the transfers in
progress, logs `stopped` and exits 0.

## The pull credential

A device asks for its credential at the credential endpoint, showing its
device certificate as the TLS client certificate:

```sh
curl --cert device.crt --key device.key --cacert ca.crt -X POST https://<credential host>/credential
```

```json
{"username": "<the device's DID>", "password": "…", "expires_at": "2026-12-17T09:30:00Z"}
```

The credential is valid for 24 hours. The device sends it as HTTP Basic
authentication on every request under `/v2/`. The front keeps no record of
the credentials it issues: the password holds its expiry and a signature
over the DID and the expiry, made with the signing key (HMAC-SHA256), so any
front checks it without asking another.

A refusal is `{"error": "<reason>"}`:

| Status | `error` | When |
|---|---|---|
| 401 | `no-certificate` | The client showed no certificate. |
| 401 | `untrusted` | The certificate is under no CA of `FLEETREG_CA_FILE` or of the fleet service's list. |
| 401 | `expired` | The certificate is not valid now. |
| 401 | `not-enrolled` | The certificate's common name is not an enrolled device. |
| 503 | `not-ready` | The front has not read the list of enrolled devices yet. `Retry-After: 10`. |
| 404, 405 | `unsupported` | Another path, or another method than `POST`. |

**A deleted device is refused within seconds**, also with a credential that
has not expired: the fleet service takes it off the list of enrolled devices,
the broker delivers the list to every front, and each front refuses the
device's next request and ends its transfers in progress.

## What a device may pull

The front reads from the broker what the fleet service publishes there
([broker.md](broker.md#the-registry-front-and-the-devices-images)): the list
of enrolled devices, and for each device the images of its desired state,
each pinned by digest. A device may fetch:

- the manifest of an image of its desired state, by that digest;
- where that manifest is an index (a multi-architecture image), the
  manifests the index lists;
- the config and the layers those manifests name.

Everything is asked for by digest. The front checks that a manifest the
upstream sent hashes to the digest asked for before it passes it on.
`Range` requests of a blob are passed to the upstream, so an interrupted
pull resumes. In a manifest, what is not a `sha256:` digest names nothing the
front serves.

Errors under `/v2/` have the registry API's form,
`{"errors": [{"code": "…", "message": "…"}]}`:

| Status | Code | When |
|---|---|---|
| 401 | `UNAUTHORIZED` | No credential, one the signing key did not make, an expired one, or one of a device that is not enrolled. With `WWW-Authenticate: Basic realm="fleetreg"`. |
| 403 | `DENIED` | The image is not in the device's desired state, or was asked for by tag. |
| 404 | `MANIFEST_UNKNOWN`, `BLOB_UNKNOWN` | The upstream does not have it. |
| 405 | `UNSUPPORTED` | Anything but `GET` and `HEAD` of `/v2/`, a manifest or a blob: the front takes no push, and lists no tags and no catalog. |
| 416 | `RANGE_INVALID` | The blob has no such range. |
| 429 | `TOOMANYREQUESTS` | The upstream limits the front's requests. Its `Retry-After` is passed on. |
| 502 | `UPSTREAM` | The upstream could not be reached, answered with an error, or sent something else than was asked for. |
| 503 | `UNAVAILABLE` | The front has not read the list or the device's images yet, or serves as many requests as it may. `Retry-After: 10`. |

## The upstream registries

The front asks an upstream over HTTPS, and authenticates as the upstream
asks it to: with the credential of its file for a Basic challenge, or with a
token of the realm a Bearer challenge names, which it keeps until shortly
before the token expires. It asks a token realm only over HTTPS, and when an
upstream redirects a blob to another host, as registries do to their
storage, it follows without the credential, and only to an `https` address.
A device's own credential never reaches an upstream.

Its limits:

| Limit | Value |
|---|---|
| Requests under `/v2/` in progress | 1000; one more is answered 503 |
| A manifest | 4 MiB; a larger one is answered 502 |
| Manifests kept in memory | the 1000 used last, and 64 MiB at most |
| Waiting for an upstream's connection, and for its answer to begin | 30 s each |
| An upstream sending nothing of a blob | 30 s, then the transfer is ended |
| A device taking nothing of a blob | 30 s, then the transfer is ended |
| Redirects followed | 5 |

A transfer that cannot be finished (the upstream stalled or broke off, the
device was deleted, the front is stopping) is cut, not ended as if complete:
the device sees a short read, and resumes with a `Range` request.

## The log

The front writes one JSON object per line to standard error, with `time`,
`level` and `event`. No line holds a password, a token or the signing key.

| Event | Meaning |
|---|---|
| `started`, `stopped` | The front's start, with `version` and the two addresses, and its end. |
| `connected`, `disconnected` | Its connection to the broker. It reconnects by itself, waiting up to 30 s between tries. |
| `not-subscribed` | The broker did not accept its subscriptions; it asks again every second. |
| `not-serving` | An endpoint stopped accepting connections by itself, with `error`. |
| `invalid-front-data` | A payload of the broker it could not read, with `topic`. What it held stays. |
| `credential` | A request at the credential endpoint, with `status`, `did` and, when refused, `reason`. |
| `request` | A request under `/v2/`, with `kind` (`ping`, `manifest`, `blob`, `other`), `status`, `did`, `repository`, `digest` and, when not served, `reason` and `detail`. `repository` is the registry's repository the path was found in, `<host>/<path>` (`registry.example.com:5000/acme/app`), and the path as the device asked for it when it was found in none. |
| `certificate-unreadable` | The server certificate's files cannot be used. The front shows the certificate it last read. |
| `ca-unreadable` | The CA file cannot be read. The CAs of the fleet service's list still count. |

The `reason` of a request that was not served:

| Reason | Status |
|---|---|
| `no-credential`, `bad-credential`, `expired`, `not-enrolled` | 401 |
| `not-in-desired-state`, `tag` | 403 |
| `not-found` | 404 |
| `unsupported` | 405 |
| `range` | 416 |
| `rate-limited` | 429 |
| `upstream`, `digest-mismatch`, `manifest-too-large` | 502 |
| `not-ready`, `busy` | 503 |
| `stopping` | 503 |
| `device-gone` | 499 |

`device-gone` and `stopping` are of a request that ended while the front
waited for an upstream, with nothing wrong at the upstream: the device
closed its connection, or the front is stopping. Nothing is answered, the
connection is closed, and the status is in the log alone. A `device-gone`
line has the level `info`; every other line with a reason has `warn`.

With the reason `upstream`, `detail` says what failed: `connect`, `timeout`,
`redirects` (a sixth redirect, or one to an address without TLS), the
upstream's status, or for a blob that was cut `broken` or `stalled`.

When a device cannot pull, find its lines by `did`. `not-enrolled` with a
device you expect to be enrolled, or `not-ready` that does not pass, means
the front does not hear from the broker: look for `disconnected` and for the
broker's own `refused` lines ([broker.md](broker.md#the-log)).

## On OpenShift

The manifests in `deploy/openshift` run the front beside the fleet service
and the broker ([openshift.md](openshift.md)):

| Object | Name | Purpose |
|---|---|---|
| `Deployment` | `fleetreg` | Two pods, `RollingUpdate`, ready on `/healthz`, no service account token, read-only root filesystem. |
| `Service` | `fleetreg` | `ClusterIP`, ports 8884 and 8885. |
| `Route` | `fleetreg` | Edge TLS to the registry endpoint, with the router's own certificate; the router waits an hour (`haproxy.router.openshift.io/timeout: 1h`). |
| `Route` | `fleetreg-credential` | Passthrough TLS to the credential endpoint. |
| `Certificate`, `Secret` | `fleetreg-credential`, `fleetreg-credential-tls` | The credential endpoint's server certificate, for that route's host. |
| `Certificate`, `Secret` | `fleetreg-broker-client` | The front's client certificate for the broker, common name `fleet-registry`. |
| `ConfigMap` | `fleetreg-service-ca` | Annotated `service.beta.openshift.io/inject-cabundle: "true"`: the cluster's service CA operator writes its CA into the key `service-ca.crt`, which the front reads as `FLEETREG_UPSTREAM_CA_FILE`. The pods start once it is there. |

The registry route has no certificate of the fleet's CA on purpose: a
device's container tools pull through it, and they trust what the device's
system trusts. The cluster's router must therefore have a certificate
devices trust for that host.

Two Secrets are the operator's, which no manifest holds; the front's pods
do not start without them. `make deploy` makes each that is missing before
it applies ([openshift.md](openshift.md#deploying-step-by-step)): the
signing key of 32 random bytes, and `fleetreg-upstream` of the file
`UPSTREAM_CREDENTIALS`, or else naming no registry. By hand:

```sh
oc create secret generic fleetreg-upstream -n <namespace> \
  --from-file=credentials.json=<the upstream credential file>
head -c 32 /dev/urandom > signing.key
oc create secret generic fleetreg-signing-key -n <namespace> --from-file=key=signing.key
```

The front reads both when it starts: restart its pods after changing either
(`oc rollout restart deployment/fleetreg`).

**OpenShift's internal registry** can be an upstream: the front trusts the
cluster's service CA, which its certificate is under. Give the front a
token that may pull from the namespaces of the images, such as a service
account's with the role `system:image-puller`, under the registry's
address in the upstream credential file, and name the images by that
address in releases:

```json
{"registries": {"image-registry.openshift-image-registry.svc:5000": {"username": "<service account>", "password": "<its token>"}}}
```

The fleet service's Deployment carries the front's two addresses, made
from the hosts of the two routes, which an overlay sets once, at the
routes: `FLEETD_REGISTRY_PUBLIC_URL` is `https://<host of the Route
fleetreg>` and `FLEETD_REGISTRY_CREDENTIAL_URL` is `https://<host of the
Route fleetreg-credential>:443`. A fleet service deployed from these
manifests therefore sends its devices through the front.

The front's image is `ghcr.io/rhadp/fleetreg`. It holds `fleetreg` alone, runs
as any user id in group 0 and has no writable path. GitHub Actions builds it
from `containers/fleetreg/Containerfile`, for amd64 and arm64, as it builds
the fleet service's ([openshift.md](openshift.md#the-image)).
