# Running the fleet service on OpenShift

This guide is for you if you deploy the fleet service (`fleetd`) and its
MQTT broker to an OpenShift cluster. The Kustomize manifests in
`deploy/openshift` bring up everything with one `make deploy`, which makes
the two Secrets no manifest holds and runs `oc apply -k`, and nothing needs
to be done by hand afterwards. cert-manager creates and renews the
fleet's certificate authority (CA) and signs every certificate under it,
including the device certificates, so the CA's private key never enters the
fleet service. For how the fleet service, the broker and the devices fit
together, see [architecture.md](architecture.md).

## Contents

- [Prerequisites](#prerequisites): what the cluster and your machine need.
- [Deploying step by step](#deploying-step-by-step): from the overlay to
  your first `fleetctl` command.
- [How it works](#how-it-works): what the manifests create, how TLS is
  set up, and which rights each service account gets.
- [The first start: `fleetd bootstrap`](#the-first-start-fleetd-bootstrap):
  how the one-time Job creates the admin token, and what it does when run
  again.
- [Reaching the fleet service](#reaching-the-fleet-service): getting the
  admin token and the CA certificate out of the cluster.
- [The image](#the-image): where the container image comes from and how to
  build it yourself.
- [Applying again](#applying-again): upgrades, and what survives them.
- [Device certificates through cert-manager](#device-certificates-through-cert-manager):
  how an approved device gets its certificate.
- [Replacing the CA](#replacing-the-ca): what happens when cert-manager
  renews the CA, and what you have to check.
- [Removing a deployment](#removing-a-deployment): deleting everything a
  deployment made, its data included.
- [Checks on a cluster](#checks-on-a-cluster): the end-to-end tests
  against a real cluster.

## Prerequisites

- An OpenShift cluster with:
  - cert-manager (`cert-manager.io/v1`: `Issuer`, `Certificate`,
    `CertificateRequest`);
  - cert-manager's `openshift-routes` controller, which gives the fleet
    service's route its certificate;
  - a storage class that provides a `ReadWriteOnce` volume.
- `oc`, logged in to that cluster, and an existing namespace to deploy into.
- The fleet service's image, `ghcr.io/rhadp/fleetd`, or a copy of it in a
  registry the cluster can pull from ([The image](#the-image)).

## Deploying step by step

1. **Copy the example overlay.** `deploy/openshift/base` holds the
   manifests; `deploy/openshift/overlays/example` is the overlay you copy
   and edit. Keep the copy's `resources` pointing at the base.

2. **Set its values:**

   | Value | Where in the overlay | What to put there |
   |---|---|---|
   | Namespace | `namespace` | The namespace to run in. It must exist. |
   | Images | `images` | The fleet service's image under both names: `fleetd` (the fleet service and the broker) and `fleetd-bootstrap` (the one-time Job). Set both to the same image at the first apply. |
   | Admin email | `ADMIN_EMAIL` in the ConfigMap `fleetd-bootstrap` | The email of the first admin. |
   | Fleet service host | The patch of the Route `fleetd` | The host `fleetctl` and the REST API are reached on. Its certificate is issued for this name. |
   | Broker host | The patch of the Route `fleetd-broker` | Another name under the cluster's apps domain. Devices connect to it on port 443. |
   | Registry front image | `images`, the name `fleetreg` | The registry front's image, `ghcr.io/rhadp/fleetreg`. |
   | Registry front hosts | The patches of the Routes `fleetreg` and `fleetreg-credential` | Two more names under the cluster's apps domain: the registry devices pull through, and where a device asks for its pull credential. |

   Keep the overlay's `replacements` block: it copies the broker's host into
   the broker's certificate and into the address the fleet service gives to
   approved devices, and the host of the front's credential route into the
   front's certificate. It must live in the overlay, not in the base, because
   kustomize runs the base's replacements before the overlay's patches. If
   you copied the overlay before the broker or the registry front existed,
   add their patches, the image `fleetreg` and these replacements.

3. **Apply it:**

   ```sh
   make deploy OVERLAY=<copy of the overlay>                      # DRY_RUN=1 changes nothing
   make deploy OVERLAY=<copy> UPSTREAM_CREDENTIALS=<file>         # with upstream credentials
   ```

   Before it runs `oc apply -k` on the overlay, it makes the registry
   front's two Secrets in the overlay's namespace where they are missing.
   No manifest holds them, and the front's pods do not start without them;
   the fleet service and the broker do:

   | Secret | Made of |
   |---|---|
   | `fleetreg-signing-key` | 32 random bytes, the key pull credentials are signed with. |
   | `fleetreg-upstream` | The file `UPSTREAM_CREDENTIALS`, the credentials of the upstream registries ([registry.md](registry.md#on-openshift)). Without it, a file that names no registry, which is enough while the devices pull public images only; it says so. |

   It never replaces a Secret that is there, and refuses, before it changes
   anything, when `UPSTREAM_CREDENTIALS` is given for a `fleetreg-upstream`
   that is there, or a Secret lacks the key the front reads. `oc apply -k`
   alone works too, once the two Secrets exist.

4. **Wait for the pods.** cert-manager creates the CA and the broker's
   certificates, the Job `fleetd-bootstrap` creates the admin token, and the
   fleet service's pod starts once all of their Secrets exist
   ([The first start](#the-first-start-fleetd-bootstrap) shows the order).

   ```sh
   oc get pods,jobs -n <namespace>
   ```

   The fleet service is ready when `GET /readyz` answers 200, which is when
   its database can be written.

5. **Fetch the admin token and the CA certificate, and talk to the fleet
   service** as [Reaching the fleet service](#reaching-the-fleet-service)
   shows.

If cert-manager is missing, `oc apply -k` exits non-zero naming the unknown
kinds `Issuer` and `Certificate`, and the fleet service's pod never starts,
because it mounts Secrets that only cert-manager creates.

**If the registry front's pods stay `Pending`** while the fleet service and
the broker run, one of the two Secrets of step 3 is missing. This is what
`oc apply -k` without `make deploy` leads to in a namespace that
[`make undeploy`](#removing-a-deployment) emptied, since it deletes them
too. The pods' most recent events
name the Secret; older ones may name cert-manager's, which were made later:

```sh
oc get events -n <namespace> --field-selector reason=FailedMount
```

`make deploy` makes what is missing and applies again, which changes
nothing else:

```sh
make deploy OVERLAY=<copy of the overlay>
```

The waiting pods mount them at their next try, within about two minutes,
and start: there is nothing to apply or restart. `oc rollout status
deployment/fleetreg` cannot show that, because the Deployment's progress
deadline of ten minutes has passed and it reports that at once; watch
`oc get deployment fleetreg -n <namespace>` until it shows `2/2` instead.

## How it works

### What the manifests create

| Object | Name | Purpose |
|---|---|---|
| `Issuer` | `fleetd-selfsigned` | Self-signed issuer that signs the CA. |
| `Certificate`, `Secret` | `fleetd-ca` | The fleet's CA: ECDSA P-256, valid for 10 years (`87600h`), renewed 60 days (`1440h`) before it expires. |
| `Issuer` | `fleetd-ca` | Signs under the CA: the route's certificate, the broker's certificates and the device certificates. |
| `PersistentVolumeClaim` | `fleetd-data` | 1Gi `ReadWriteOnce` volume at `/var/lib/fleetd`: the database, and the admin token while the first start is unfinished. |
| `Job` | `fleetd-bootstrap` | Runs `fleetd bootstrap` once. |
| `Deployment` | `fleetd` | One pod running `fleetd serve` on plain HTTP, port 8080, strategy `Recreate`. |
| `Service` | `fleetd` | `ClusterIP`, port 8080. |
| `Route` | `fleetd` | Edge TLS, no insecure traffic. Its annotations ask cert-manager for its certificate. |
| `Certificate`, `Secret` | `fleetd-broker`, `fleetd-broker-tls` | The broker's server certificate, for the Service's name and the broker's route host. |
| `Certificate`, `Secret` | `fleetd-broker-client` | The fleet service's client certificate for the broker, common name `fleet-service`. |
| `Deployment` | `fleetd-broker` | One pod running `fleetd broker` from the same image, port 8883, strategy `Recreate`, no service account token. |
| `Service` | `fleetd-broker` | `ClusterIP`, port 8883: how the fleet service reaches the broker. |
| `Route` | `fleetd-broker` | Passthrough TLS: how devices reach the broker, on port 443. |
| `Deployment`, `Service` | `fleetreg` | The registry front: two pods running `fleetreg` from its own image, ports 8884 and 8885, strategy `RollingUpdate`, no service account token. |
| `Route` | `fleetreg`, `fleetreg-credential` | Edge TLS to the front's registry endpoint, and passthrough TLS to its credential endpoint. |
| `Certificate`, `Secret` | `fleetreg-credential`, `fleetreg-credential-tls` | The server certificate of the front's credential endpoint, for that route's host. |
| `Certificate`, `Secret` | `fleetreg-broker-client` | The front's client certificate for the broker, common name `fleet-registry`. |
| `ServiceAccount`, `Role`, `RoleBinding` | `fleetd`, `fleetd-bootstrap` | See [Rights](#rights). |

The fleet service and the broker each run as exactly one pod. The broker
keeps the list of enrolled devices in memory, as the fleet service last
published it, so a second broker would admit no device. The fleet service's
volume is `ReadWriteOnce`, so the old pod must release it before the new one
starts; that is why both use `Recreate`. The registry front keeps nothing
and runs as two pods; [registry.md](registry.md) describes it.

All the pods run under `restricted-v2`: any user id, `runAsNonRoot`, every
capability dropped, no privilege escalation, `seccompProfile:
RuntimeDefault`, a read-only root filesystem, and resource requests and
limits. The fleet service's pod and the Job's pod write only to the volume
(`TMPDIR` points at it); the broker and the registry front write nothing.

### Traffic and TLS

There are four ways into the namespace, and they end TLS in different
places:

- **The fleet service's route** (`fleetctl`, the REST API, the MCP server,
  enrollment) uses edge termination. TLS ends at the router with a
  certificate for the route's host under the fleet's CA. From the router to
  the pod the request is plain HTTP inside the cluster. The pod is reached
  only through the Service and the route: no `NodePort`, `LoadBalancer` or
  `hostPort`.
- **The broker's route** (devices, MQTT) uses passthrough. The router picks
  the broker by the server name the device asks for and passes the TLS
  connection through, so the broker itself sees the device's client
  certificate. The fleet service connects to the broker inside the cluster
  at `tls://fleetd-broker:8883` with its own client certificate, and so
  does the registry front.
- **The registry front's two routes** (devices, pulling images): `fleetreg`
  uses edge termination with the router's own certificate, which the
  manifests neither set nor ask cert-manager for, and `fleetreg-credential`
  uses passthrough, so that the front reads the device's certificate
  ([registry.md](registry.md#how-a-pull-goes)).

The fleet service's pod mounts only the `ca.crt` key of the Secret
`fleetd-ca`, never the CA's key. The approved device is told
`FLEETD_BROKER_PUBLIC_URL`, which is `tls://<broker route host>:443`.

The fleet service is also given the registry front's two addresses:
`FLEETD_REGISTRY_PUBLIC_URL` is `https://<host of the Route fleetreg>`, and
`FLEETD_REGISTRY_CREDENTIAL_URL` is `https://<host of the Route
fleetreg-credential>:443`. Like the broker's address they follow the hosts
an overlay sets at the routes, through the variables `REGISTRY_ROUTE_HOST`
and `REGISTRY_CREDENTIAL_ROUTE_HOST` of the Deployment. Devices of this
deployment therefore pull every image through the front
([registry.md](registry.md#how-devices-use-it)).

**The route's certificate.** The manifests hold no certificate for the
fleet service's route. The route's annotations ask cert-manager's
`openshift-routes` controller for one: it has the issuer `fleetd-ca` sign a
certificate for the route's host (ECDSA P-256, valid for 90 days), writes it
and its key into the route, and renews them. For that it keeps a
`Certificate` `fleetd-cert`, owned by the route, and the Secret `fleetd-tls`.
After the CA is replaced, the fleet service has that certificate issued anew
under the new CA when the overlap ends ([Replacing the CA](#replacing-the-ca)).
Because the manifests set neither field, applying again leaves the
certificate alone. On a cluster without that controller the route presents
the router's default certificate, which `fleetctl` refuses as untrusted.
The route does not read its certificate from a Secret
(`spec.tls.externalCertificate`), because OpenShift refuses such a route
while the Secret does not exist yet, and the first apply could fail
([ADR 09](adr/09-ask-cert-managers-route-controller-for-the-routes-certificate.md)).

**The broker's certificate** is read when the broker starts. After
cert-manager renews it, restart the broker's pod so it serves the new one.

### Rights

Each service account has rights in its own namespace only.

| Service account | Rights |
|---|---|
| `fleetd` (the fleet service) | `create`, `get` and `delete` on `certificaterequests.cert-manager.io`; `get` on the Certificates `fleetd-broker`, `fleetd-broker-client` and `fleetd-cert` (the route's), and `update` on their `status`; `get` and `update` on the route `fleetd`. Nothing else, not the CA's own Certificate and no other route. |
| `fleetd-bootstrap` (the Job) | `create` on `secrets`, and `get` on the Secret `fleetd-admin-token`. |

The broker's pod gets no service account token: it does not talk to the
Kubernetes API.

## The first start: `fleetd bootstrap`

The fleet service needs an admin token the first time it starts, and you
need a safe way to get that token. The one-time Job `fleetd-bootstrap` does
this: it initializes the database on the volume, creates the admin token,
and stores the token in the Secret `fleetd-admin-token`. The token is never
printed and never left anywhere else.

The fleet service's pod mounts that Secret, so it cannot start before the
Job has finished. The Job's pod has a required affinity to the fleet
service's pod's node, so both can use the same `ReadWriteOnce` volume.

```mermaid
sequenceDiagram
    actor Op as Operator
    participant API as Kubernetes API
    participant CM as cert-manager
    participant Pod as fleetd pod
    participant Job as Job fleetd-bootstrap
    Op->>API: oc apply -k overlay
    CM->>API: create Secrets fleetd-ca, fleetd-broker-tls, fleetd-broker-client
    API->>Pod: schedule, wait for Secret fleetd-admin-token
    API->>Job: schedule on the same node (shared volume)
    Job->>API: GET Secret fleetd-admin-token
    API-->>Job: 404 Not Found
    Job->>Job: first start: create database and admin token on the volume
    Job->>API: create Secret fleetd-admin-token
    Job->>Job: remove the token file from the volume
    API->>Pod: all Secrets present: start fleetd serve
    Pod-->>API: /readyz answers 200
    Op->>API: read Secrets fleetd-admin-token and fleetd-ca
```

The Job runs `fleetd bootstrap [--db path] [--admin-email email]`, which
default to `FLEETD_DB` and `ADMIN_EMAIL`. It talks to the Kubernetes API
with the pod's service account, and gives each request 30 seconds. It looks
at what it finds and acts on the first case that matches:

| What it finds | What it does | Exit |
|---|---|---|
| The Secret `fleetd-admin-token` exists | Nothing at the API or in the database. If an earlier run left the token file (`admin_token` in `$XDG_CONFIG_HOME`, on the volume) and it matches the Secret, it removes the file so `fleetd serve` can start. If the two differ, it leaves both and fails: `the admin token in <file> and the Secret fleetd-admin-token of namespace <ns> disagree: …` | 0, or 1 when they differ |
| The token file of an earlier, unfinished run | Stores that token in the Secret and removes the file. | 0 |
| A database that went through its first start, but no Secret | Creates no second token and fails: `the database <path> went through its first start and the Secret fleetd-admin-token is missing in namespace <ns>: no second admin token is made; rotate the admin token deliberately and store it in the Secret` | 1 |
| Nothing: a real first start | Without `ADMIN_EMAIL` it fails with `ADMIN_EMAIL is not set: the first start needs the admin's email` and creates no database. Otherwise it creates the database and the token, writes the token to `admin_token` (mode 0600), creates the Secret with the one key `admin-token`, and only then removes the file. | 0 |

If the API refuses the Secret or does not answer within 30 seconds, the Job
fails with `storing the admin token in the Secret fleetd-admin-token: <why>;
the token stays in <file> for the next run`. The Job's next attempt then
publishes that same token (the second case). While the token file is on the
volume, `fleetd serve` does not serve.

The Job is kept after it completes, so later applies find it unchanged and
it does not run again. Its image is set separately from the fleet service's
(`fleetd-bootstrap`) because a Job's pod template cannot change once the
Job exists ([ADR 07](adr/07-give-the-bootstrap-job-an-image-of-its-own.md)).

## Reaching the fleet service

Get the admin token and the CA certificate out of the cluster, then point
`fleetctl` at the route:

```sh
oc get secret fleetd-admin-token -n <namespace> -o jsonpath='{.data.admin-token}' | base64 -d > secrets/admin-token
oc get secret fleetd-ca -n <namespace> -o jsonpath='{.data.ca\.crt}' | base64 -d > secrets/ca.crt
fleetctl version --endpoint-url https://<route host> --api-key "$(cat secrets/admin-token)" --ca-file secrets/ca.crt
fleetctl ca show --endpoint-url https://<route host> --api-key "$(cat secrets/admin-token)" --ca-file secrets/ca.crt
```

Always pass `-n <namespace>`. Without it, `oc` reads the Secrets of its
current project, which may hold another deployment of the fleet service
with its own CA and admin token; `fleetctl` then refuses the route's
certificate as `untrusted-certificate`.

`fleetctl ca show` prints the CA certificate the fleet service uses, which
is the `ca.crt` cert-manager keeps in the Secret `fleetd-ca`. While the CA
is being replaced, it also shows the old CA and the overlap. See
[cli.md](cli.md) for the rest of the commands.

## The image

The fleet service's image is `ghcr.io/rhadp/fleetd`. It holds `fleetd` and
`fleetctl` in `/usr/local/bin`, runs `fleetd serve` as any user id in group
0 (as OpenShift assigns one), and sets `FLEETD_ADDR=0.0.0.0:8080`,
`FLEETD_DB=/var/lib/fleetd/fleetd.db` and `XDG_CONFIG_HOME=/var/lib/fleetd`.
Its only writable path is `/var/lib/fleetd`, where the volume is mounted.

GitHub Actions builds it from `containers/fleetd/Containerfile`; the
Makefile does not ([ADR 31](adr/31-build-the-container-images-in-github-actions-from-containers.md)).
The workflow `.github/workflows/main.yaml` runs on a push to `main` or by
hand. It builds natively on an amd64 and an arm64 runner, with Red Hat's Go
toolset on a UBI 10 runtime and the same link flags as `make build`, and
pushes:

- `ghcr.io/rhadp/fleetd:<version>-<arch>` for each architecture,
- a manifest list `ghcr.io/rhadp/fleetd:<version>` over both,
- and `:latest` from `main`.

`<version>` is `git describe --tags` without a leading `v`, or the short
commit id when there is no tag. The registry and organization come from the
Actions variable `REGISTRY_ORG` (`ghcr.io/rhadp`).

To build it yourself, from the repository's root:

```sh
podman build -f containers/fleetd/Containerfile \
  --build-arg VERSION=<version> --build-arg COMMIT=<commit> --build-arg BUILD_TIME=<time> \
  -t <registry>/<namespace>/fleetd:<tag> .
```

## Applying again

To upgrade, change the `fleetd` image in your overlay and apply it again.
Leave `fleetd-bootstrap` as it is. An apply, with or without changes,
changes only what differs. It leaves alone:

- the database on the volume,
- the CA,
- the Secret `fleetd-admin-token`, which the manifests do not contain,
- the completed Job.

No second admin token is created. Deleting the fleet service's pod brings
up a new one on the same volume.

**If the Secret `fleetd-admin-token` is lost,** a new fleet service pod
cannot start, and a new run of the Job fails (the third case in
[The first start](#the-first-start-fleetd-bootstrap)). Rotate the admin
token deliberately and store it in the Secret yourself.

**To run the Job again** (for example with another `fleetd-bootstrap` image
or setting), delete it first and apply again. While the Secret exists, the
new Job does nothing.

## Device certificates through cert-manager

The fleet service runs with `FLEETD_SIGNER=cert-manager` and
`FLEETD_SIGNER_ISSUER=fleetd-ca`, so it never signs a certificate itself.
When you approve a device, the fleet service:

1. creates a `CertificateRequest` in its namespace (`generateName:
   fleetd-<did>-`) with the device's signing request, `duration: 8760h`
   (one year), the usages `client auth` and `digital signature`, and the
   issuer `fleetd-ca`;
2. checks it once a second until cert-manager has issued, denied or failed
   it, for at most 30 seconds;
3. deletes it, whatever the outcome.

See [enrollment.md](enrollment.md#approval-and-the-signer) for the approval
flow itself.

## Replacing the CA

cert-manager replaces the CA on its own schedule: the Certificate
`fleetd-ca` is valid for 87600 h and is renewed 1440 h before it ends, into
the same Secret, with a new key by default since cert-manager 1.18. You do
not start a replacement in the fleet service; it follows cert-manager.

```mermaid
sequenceDiagram
    participant CM as cert-manager
    participant FS as fleetd
    participant B as Broker
    participant D as Devices
    CM->>CM: renew Certificate fleetd-ca into Secret fleetd-ca
    Note over FS: kubelet updates the mounted ca.crt (a minute or more)
    FS->>FS: reads ca.crt once a minute, sees the new CA
    FS->>B: admit both CAs
    FS->>D: renew your certificate
    D->>FS: renew (through the broker)
    FS->>CM: CertificateRequest to issuer fleetd-ca
    CM-->>FS: certificate under the new CA
    FS-->>D: new certificate
    Note over FS,D: overlap: 30 days by default (FLEETD_CA_OVERLAP)
    FS->>B: admit the new CA only
    FS->>CM: issue fleetd-broker, fleetd-broker-client and fleetd-cert anew
    CM-->>B: new certificates in their Secrets
    FS->>CM: empty the route fleetd, for openshift-routes to fill it anew
```

**How the fleet service notices.** It reads the mounted `ca.crt` once a
minute. The kubelet updates a changed Secret in a pod's volume with a delay
of its own, a minute or more, before that. cert-manager signs with the new
CA as soon as it has it, so a device certificate issued before the fleet
service sees the new CA is under no CA the fleet service trusts. It is
given to nobody, and the device or the operator asks again
([enrollment.md](enrollment.md#renewing-a-certificate)).

**The overlap.** Once the fleet service sees the new CA, it runs the
overlap that [enrollment.md](enrollment.md#replacing-the-ca) describes: for
30 days (or `FLEETD_CA_OVERLAP`, a duration such as `720h`), device
certificates are issued under the new CA, the broker admits both CAs, and
every device is told to renew. The fleet service's and the broker's own
certificates stay under the old CA meanwhile, because cert-manager does not
reissue a certificate just because its CA changed.

**At the overlap's end** the broker admits the new CA only, whether or not
cert-manager answers, and the fleet service asks cert-manager to issue the
Certificates `fleetd-broker` and `fleetd-broker-client` anew (the names
come from `FLEETD_SERVER_CERTIFICATES`), and the route's, `fleetd-cert` (the
route's name and `-cert`; the route is `fleetd`, or `FLEETD_ROUTE`). It does
this as `cmctl renew` does, by setting the condition `Issuing` on each
Certificate's status. It asks again every minute until each was issued
after the new CA. What is left to ask is kept in the database until each
was issued or the CA is replaced again. The broker picks up a reissued
certificate at its next connection, without a restart.

**The route** is not filled from its renewed Secret on its own: cert-manager's
`openshift-routes` controller writes a certificate into a route only when the
route holds none that is valid, and one under the old CA still is to it. So
once every Certificate is under the new CA, the fleet service reads the route
and, when its certificate is not signed by the new CA, writes the route back
without its certificate and key. The controller then fills it from
`fleetd-tls` at once, and the router presents the new certificate within
seconds. The fleet service looks again a minute later, and is done when the
route's certificate is under the new CA
([ADR 43](adr/43-empty-the-route-for-its-certificate-to-be-filled-anew-when-an-overlap-ends.md)).
From then on `fleetctl` needs the new CA: fetch `secrets/ca.crt` again
([Reaching the fleet service](#reaching-the-fleet-service)) during the
overlap, or add the new CA that `fleetctl ca show` prints to it.

Log events to watch for:

| Event | Fields | Meaning |
|---|---|---|
| `ca-overlap-started` | `old_ca`, `new_ca`, `ends_at` | The fleet service saw the new CA and started the overlap. |
| `ca-overlap-ended` | `old_ca`, `new_ca` | The overlap is over; the old CA is no longer trusted. |
| `server-certificate-renewal-asked` | `certificate`, `ca`, and `reason` `refused-by-broker` when asked during an overlap (below) | The fleet service asked cert-manager to reissue a Certificate under the CA `ca`. |
| `server-certificates-not-renewed` | `certificate` or `route`, `ca`, `reason`, and `error` with `not-asked` | A Certificate, or the route, is not yet under the new CA. `reason` is `not-asked` (the Kubernetes API could not be asked), `not-issued` (cert-manager was asked and has not issued yet) or `not-filled` (the route holds no certificate yet). The fleet service asks again a minute later. |
| `route-certificate-emptied` | `route`, `ca` | The route's certificate was not under the new CA; the fleet service took it and its key out of the route for the `openshift-routes` controller to fill it anew. |
| `server-certificates-renewed` | `ca` | Every Certificate and the route are under the new CA; nothing more is asked. |

What you have to check yourself
([ADR 23](adr/23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)):

- **The route's certificate needs the `openshift-routes` controller.** The
  fleet service empties the route; the controller fills it. Without the
  controller the route stays empty and the router presents its default
  certificate, and the fleet service logs `server-certificates-not-renewed`
  with `reason` `not-filled` every minute.
- **A broker that restarts during an overlap** reads only the new CA and
  refuses the fleet service, whose client certificate is still under the
  old one. Until that is fixed, no device is admitted. The fleet service
  handles it: when the broker refuses it with Not authorized during an
  overlap, it asks cert-manager to reissue `fleetd-broker-client` (the name
  comes from `FLEETD_BROKER_CLIENT_CERTIFICATE`) and logs
  `server-certificate-renewal-asked` with `reason` `refused-by-broker`. It
  asks again at most once a minute while it is still refused. Once the
  new certificate shows up in its pod, it connects and tells the broker
  both CAs again. Expect a minute or two without devices
  ([ADR 24](adr/24-issue-the-fleet-services-client-certificate-anew-when-the-broker-refuses-it-in-an-overlap.md)).
  The broker's own certificate is still reissued only at the overlap's end.
- **A device that missed the overlap** is `offline` and still listed under
  the old CA. Delete it and start it again with a new enrollment token and
  the new CA certificate ([enrollment.md](enrollment.md#replacing-the-ca)).

The last check in [Checks on a cluster](#checks-on-a-cluster) runs this
whole replacement with an overlap of two minutes, the route's certificate
included.

## Removing a deployment

```sh
make undeploy OPENSHIFT_NAMESPACE=<namespace>            # DRY_RUN=1 deletes nothing
```

It deletes from the namespace, with the `oc` you are logged in with,
everything a deployment is made of, by name, whichever copy of the overlay
applied it:

- what the manifests create ([What the manifests create](#what-the-manifests-create));
- the Secrets made beside them: `fleetd-admin-token` by the Job, the
  certificates' Secrets and the route's `fleetd-tls` by cert-manager, and
  the registry front's `fleetreg-upstream` and `fleetreg-signing-key`;
- the `CertificateRequest`s whose names start with `fleetd-` or `fleetreg-`,
  the device certificates' among them.

**Deploy into the namespace again with `make deploy`**
([Deploying step by step](#deploying-step-by-step)): `fleetreg-upstream` and
`fleetreg-signing-key` are gone, and no manifest makes them again, so
`oc apply -k` alone leaves the registry front's pods `Pending`. Give
`UPSTREAM_CREDENTIALS` again if the front had upstream credentials.

**The database goes with it:** the volume `fleetd-data` is deleted, and with
it every fleet, release, device and audit entry. Devices enrolled with the
deployment's CA do not connect to a new one.

The workloads are deleted first, and each object before what it would
otherwise make again: the routes before the route's Secret, the
`Certificate`s before theirs. On a cluster without cert-manager there is no
`Certificate`, `Issuer` or `CertificateRequest` to delete, and it says so.
The namespace stays, with whatever else it holds; afterwards it is empty
as [Checks on a cluster](#checks-on-a-cluster) wants it. It exits non-zero
when anything of the deployment is still there, naming it, and without
`OPENSHIFT_NAMESPACE`, which has no default.

`DRY_RUN=1` sends every delete as a server-side dry run: the cluster answers
what it would delete, and nothing is deleted.

## Checks on a cluster

The end-to-end checks deploy the overlay `deploy/openshift/overlays/e2e`
into an empty namespace of the cluster `oc` is logged in to, run, and
delete what they applied:

```sh
make e2e-openshift FLEETD_E2E_NAMESPACE=<empty namespace> FLEETD_E2E_IMAGE=<image>
```

It builds `bin/fleetctl` and runs `go test ./test/e2e/`. Without
`FLEETD_E2E_NAMESPACE` it exits non-zero, naming it, and runs nothing.

| Variable | Default | Meaning |
|---|---|---|
| `FLEETD_E2E_NAMESPACE` | none, required | The empty namespace to deploy into. |
| `FLEETD_E2E_IMAGE` | | The fleet service's image to test. |
| `FLEETD_E2E_BOOTSTRAP_IMAGE` | `FLEETD_E2E_IMAGE` | The Job's image. |
| `FLEETD_E2E_ROUTE_HOST` | `fleetd-<namespace>.<apps domain>` | The fleet service's route host. |
| `FLEETD_E2E_BROKER_ROUTE_HOST` | `fleetd-broker-<namespace>.<apps domain>` | The broker's route host. |
| `FLEETD_E2E_ADMIN_EMAIL` | `fleetd-e2e@example.com` | The admin email of the first start. |
| `FLEETD_E2E_REGISTRY_IMAGE` | `ghcr.io/rhadp/fleetreg:latest` | The registry front's image. |
| `FLEETD_E2E_REGISTRY_ROUTE_HOST` | `fleetreg-<namespace>.<apps domain>` | The host of the front's registry route. |
| `FLEETD_E2E_REGISTRY_CREDENTIAL_ROUTE_HOST` | `fleetreg-credential-<namespace>.<apps domain>` | The host of the front's credential route. |
| `FLEETD_E2E_NO_CERT_MANAGER_KUBECONFIG` | | A second cluster without cert-manager, for the check of that case. |

The checks create the registry front's two Secrets themselves, with no
upstream credentials and a random signing key, and delete them afterwards.

The check of a CA replacement sets `FLEETD_CA_OVERLAP=2m` on the fleet
service, replaces the CA by deleting the Secret `fleetd-ca`, and expects the
broker, after the overlap, to present and admit only the new CA.

`make check` skips the cluster checks. It does render the overlays offline
and check their structure wherever `oc` or `kubectl` is on `PATH`.
