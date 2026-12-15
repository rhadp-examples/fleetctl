# Running the fleet service on OpenShift

The fleet service runs in one namespace of an OpenShift cluster from the
Kustomize manifests in `deploy/openshift`: one `oc apply -k` brings it up,
and nothing is done by hand afterwards. cert-manager makes and renews the
certificate authority and the server certificate, an edge route presents the
server certificate, and device certificates are signed by cert-manager, so
the CA's private key never enters the fleet service.

## Prerequisites

- An OpenShift cluster with cert-manager (`cert-manager.io/v1`: `Issuer`,
  `Certificate`, `CertificateRequest`), cert-manager's `openshift-routes`
  controller, which gives the route its certificate, and a storage class that
  gives a `ReadWriteOnce` volume.
- `oc`, logged in to that cluster, and an existing namespace.
- A container registry the cluster can pull from (`ghcr.io` by default), and
  `podman` (or another tool, `CONTAINER_TOOL`) logged in to it.

## The image

```sh
make images                          # ghcr.io/rhadp-examples/fleetd:<commit> and :latest
make images NAMESPACE=<namespace>    # another namespace of the registry
```

builds the fleet service's image from `deploy/Containerfile`, tagged
`$(REGISTRY)/$(NAMESPACE)/fleetd:$(TAG)` and
`$(REGISTRY)/$(NAMESPACE)/fleetd:latest`, and pushes it under `TAG` first
and then under `latest`, so that `latest` moves only once the revision is in
the registry; with `TAG=latest` it is pushed once. Everything the container
tool prints goes to stderr; the last line of stdout is the reference with
`TAG`. That is the one to give the overlay: `latest` names whatever was
pushed last, and a Deployment whose image did not change does not roll out
again.

| Variable | Default | Meaning |
|---|---|---|
| `NAMESPACE` | `rhadp-examples` | The registry namespace; set empty (`NAMESPACE=`), `make images` exits non-zero naming `NAMESPACE` and runs nothing. |
| `REGISTRY` | `ghcr.io` | The registry. |
| `TAG` | the short commit id | The image's tag; the image is tagged `latest` as well. |
| `CONTAINER_TOOL` | `podman` | The tool that builds and pushes. |
| `PLATFORM` | `linux/amd64` | The platform of the cluster's nodes; the binaries are cross-compiled for it. |

The image holds `fleetd` and `fleetctl` in `/usr/local/bin`, runs
`fleetd serve` as any user id in group 0, and sets
`FLEETD_ADDR=0.0.0.0:8080`, `FLEETD_DB=/var/lib/fleetd/fleetd.db` and
`XDG_CONFIG_HOME=/var/lib/fleetd`. `/var/lib/fleetd`, the volume, is its one
writable path.

GitHub Actions builds the same image a second way, from
`containers/fleetd/Containerfile`: `.github/workflows/main.yaml` runs the
reusable `.github/workflows/build.yaml` on a push to its branch or by hand.
It builds from the repository's root with Red Hat's Go toolset on a UBI 10
runtime, natively on an amd64 and an arm64 runner, with the same link flags
as `make images`, and pushes `$(REGISTRY_ORG)/fleetd:<version>-<arch>` and
then a manifest `$(REGISTRY_ORG)/fleetd:<version>` over both (`:latest` from
`main`). `<version>` is `git describe --tags` without a leading `v`, or the
short commit id; `REGISTRY_ORG` is the organization's Actions variable
(`ghcr.io/rhadp`), which already holds the registry's host.

## The overlay

`deploy/openshift/base` holds the manifests; an operator copies
`deploy/openshift/overlays/example` and edits its five values:

- `namespace`: the namespace to run in, which must exist.
- `images`: the image `make images` pushed, under both names, `fleetd` (the
  Deployment's) and `fleetd-bootstrap` (the one-time Job's). An upgrade
  changes `fleetd` only, because a Job cannot change once it exists ([ADR
  07](adr/07-give-the-bootstrap-job-an-image-of-its-own.md)).
- `ADMIN_EMAIL` in the ConfigMap `fleetd-bootstrap`: the admin's email for
  the first start.
- The route's host, in the patch of the Route `fleetd`; the route's
  certificate is issued for it.
- The host of the broker's route, in the patch of the Route `fleetd-broker`:
  another name under the cluster's apps domain, which devices connect to on
  port 443. The overlay's `replacements` block copies it into the broker's
  certificate (`spec.dnsNames`) and into the address the fleet service tells
  the devices. The block has to be in the overlay, since kustomize runs a
  replacement of the base before the overlay's patches; an overlay copied
  before the broker was added needs the patch and the block added.

Then:

```sh
oc apply -k <copy of the overlay>
```

## What the manifests make

| Object | Name | Purpose |
|---|---|---|
| `Issuer` | `fleetd-selfsigned` | Self-signed issuer that signs the CA. |
| `Certificate`, `Secret` | `fleetd-ca` | The CA: ECDSA P-256, valid for 10 years (`87600h`), renewed by cert-manager 60 days (`1440h`) before it expires. |
| `Issuer` | `fleetd-ca` | CA issuer over `fleetd-ca`; signs the server certificate and the device certificates. |
| `PersistentVolumeClaim` | `fleetd-data` | The database and the admin token's file of an unfinished first start, at `/var/lib/fleetd`. |
| `Job` | `fleetd-bootstrap` | Runs `fleetd bootstrap` once (below). |
| `Deployment` | `fleetd` | One pod running `fleetd serve` on plain HTTP, port 8080, strategy `Recreate`. |
| `Service` | `fleetd` | `ClusterIP`, port 8080. |
| `Route` | `fleetd` | Edge termination with no insecure policy; its `cert-manager.io/issuer-name: fleetd-ca` annotation asks for its certificate (below). |
| `Certificate`, `Secret` | `fleetd-broker`, `fleetd-broker-tls` | The broker's server certificate under `fleetd-ca`, for the Service's name and the host of the broker's route. |
| `Certificate`, `Secret` | `fleetd-broker-client` | The fleet service's client certificate under `fleetd-ca`, common name `fleet-service`. |
| `Deployment` | `fleetd-broker` | One pod running `fleetd broker` from the fleet service's image, port 8883, strategy `Recreate`, without a service account token. |
| `Service` | `fleetd-broker` | `ClusterIP`, port 8883: how the fleet service reaches the broker. |
| `Route` | `fleetd-broker` | Passthrough termination: how devices reach the broker, on port 443 of its host. |
| `ServiceAccount`, `Role`, `RoleBinding` | `fleetd`, `fleetd-bootstrap` | The rights below. |

The fleet service's pod mounts the Secret `fleetd-admin-token` and the
`ca.crt` key alone of `fleetd-ca` (as `FLEETD_CA_CERT_FILE`,
`/etc/fleetd/ca/ca.crt`), so it starts only after the Job and cert-manager
have done their part. It is ready when `GET /readyz` answers 200, that is
when the database can be written. The Job's pod has a required pod affinity
to the fleet service's pod's node, so that a `ReadWriteOnce` volume serves
both.

The broker's pod reads its server certificate and the CA's `ca.crt` from
Secret volumes (`FLEETD_BROKER_CERT_FILE`, `FLEETD_BROKER_KEY_FILE`,
`FLEETD_CA_CERT_FILE`). TLS to the broker ends at the broker, not at the
route: the router passes the connection through by its server name, so the
broker sees a device's client certificate. The fleet service's pod has
`FLEETD_BROKER_URL=tls://fleetd-broker:8883`, its client certificate under
`/etc/fleetd/broker-client`, and
`FLEETD_BROKER_PUBLIC_URL=tls://<host of the broker's route>:443`, which an
approved device is told. The Job has none of these settings. The broker
loads its server certificate at its start: after cert-manager renews it, the
pod has to be started again to serve the new one.

The three pods run under `restricted-v2`: no user id set, `runAsNonRoot`, every
capability dropped, no privilege escalation, `seccompProfile: RuntimeDefault`,
a read-only root filesystem, and requests and limits. The fleet service's
pod and the Job's have the volume as their only writable path (`TMPDIR`
points at it); the broker's pod writes nothing.

The manifests hold no server certificate for the fleet service's route. Its annotations ask
cert-manager's `openshift-routes` controller for one: it has the issuer
`fleetd-ca` sign a certificate for the route's host (ECDSA P-256, valid for
90 days), writes the certificate and its key into the route's
`spec.tls.certificate` and `spec.tls.key`, and renews them. For that it keeps
a `Certificate` `fleetd-cert`, owned by the route, and the Secret
`fleetd-tls`. The apply sets neither field of the route, so applying again
leaves the certificate as it is. On a cluster without the controller the
route is created and presents the router's default certificate, which
`fleetctl` refuses under the fleet's CA.

The route does not read the certificate from a Secret
(`spec.tls.externalCertificate`): OpenShift refuses such a route while the
Secret does not exist, and cert-manager creates it only after the apply has
begun, so the first apply could fail on the route alone
(`docs/adr/09-ask-cert-managers-route-controller-for-the-routes-certificate.md`).

TLS ends at the route. From the route to the pod, inside the cluster, the
request is plain HTTP; the pod's port is reached only through the Service and
the route (no `NodePort`, `LoadBalancer` or `hostPort`).

## Rights

| Service account | Rights, in its own namespace |
|---|---|
| `fleetd` (the fleet service) | `create`, `get` and `delete` on `certificaterequests.cert-manager.io`; `get` on the Certificates `fleetd-broker` and `fleetd-broker-client` and `update` on their `status`; nothing else, and not the CA's own Certificate. |
| `fleetd-bootstrap` (the Job) | `create` on `secrets`, and `get` on the Secret `fleetd-admin-token`. |

The fleet service never holds the CA's private key.

## The first start: `fleetd bootstrap`

The Job runs `fleetd bootstrap [--db path] [--admin-email email]` (defaults
`FLEETD_DB` and `ADMIN_EMAIL`). It reaches the Kubernetes API with the pod's
service account (token, CA and namespace from
`/var/run/secrets/kubernetes.io/serviceaccount/`, the address from
`KUBERNETES_SERVICE_HOST` and `KUBERNETES_SERVICE_PORT`), each request bounded
to 30 s. It never prints the admin token. Its outcomes, in the order it
checks them:

1. **The Secret `fleetd-admin-token` exists:** it writes nothing at the API,
   leaves the database alone and exits 0. When the admin token's file of an
   earlier run is still on the volume (its Secret was stored but the answer
   was lost, or the file could not be removed), it removes the file if the
   Secret holds the same token, so that `fleetd serve` can start; if they
   differ, it leaves both and exits 1 with
   `the admin token in <file> and the Secret fleetd-admin-token of namespace <ns> disagree: …`.
2. **The admin token's file of an earlier, unfinished run is on the volume**
   (`admin_token` in `$XDG_CONFIG_HOME`): it stores that token in the Secret,
   removes the file and exits 0.
3. **The database went through its first start and the Secret is missing:**
   it makes no token, writes nothing and exits 1 with
   `the database <path> went through its first start and the Secret fleetd-admin-token is missing in namespace <ns>: no second admin token is made; rotate the admin token deliberately and store it in the Secret`.
4. **A first start:** without `ADMIN_EMAIL` it exits 1 with
   `ADMIN_EMAIL is not set: the first start needs the admin's email` and
   creates no database. Otherwise it does apikit's first start, keeps the
   token in `admin_token` (mode 0600) on the volume, creates the Secret
   `fleetd-admin-token` with the one key `admin-token`, and removes the file
   only after the Secret exists. When the Kubernetes API refuses the Secret or
   does not answer within 30 s, it exits 1 with
   `storing the admin token in the Secret fleetd-admin-token: <why>; the token stays in <file> for the next run`,
   and the Job's next attempt publishes that same token (outcome 2).

While the token's file is on the volume, `fleetd serve` does not serve.

## Reaching the fleet service

```sh
oc get secret fleetd-admin-token -n <namespace> -o jsonpath='{.data.admin-token}' | base64 -d > secrets/admin-token
oc get secret fleetd-ca -n <namespace> -o jsonpath='{.data.ca\.crt}' | base64 -d > secrets/ca.crt
fleetctl version --endpoint-url https://<route host> --api-key "$(cat secrets/admin-token)" --ca-file secrets/ca.crt
fleetctl ca show --endpoint-url https://<route host> --api-key "$(cat secrets/admin-token)" --ca-file secrets/ca.crt
```

`<namespace>` is the namespace of the overlay. Without `-n`, `oc` reads
the Secrets of its current project, which can hold another deployment of
the fleet service: its CA and admin token are of their own, and `fleetctl`
then refuses the route's certificate as `untrusted-certificate`.

`fleetctl ca show` prints the CA certificate of `FLEETD_CA_CERT_FILE`, the
`ca.crt` cert-manager keeps in its Secret, and while the CA is being
replaced the old one and the overlap.

## Applying again

Applying the manifests again, unchanged or with another `fleetd` image,
changes only what differs: the database on the volume, the CA, the Secret
`fleetd-admin-token` (which the manifests do not hold) and the completed Job
are left as they were, and no second admin token is made. Deleting the
fleet service's pod brings a new one up on the same volume.

When the Secret `fleetd-admin-token` is lost, a new pod of the fleet service
cannot start, and a new run of the Job fails (outcome 3): the operator rotates the
admin token deliberately and stores it in the Secret. To run the Job again
(another `fleetd-bootstrap` image or setting), delete it first; while the
Secret exists the new Job does nothing.

Without cert-manager, `oc apply -k` exits non-zero naming the unknown kinds
`Issuer` and `Certificate`, and the fleet service's pod never starts, since
it mounts Secrets only cert-manager makes.

## Device certificates through cert-manager

The Deployment sets `FLEETD_SIGNER=cert-manager` and
`FLEETD_SIGNER_ISSUER=fleetd-ca`. On approval the fleet service creates a
`CertificateRequest` in its own namespace (`generateName: fleetd-<did>-`)
with the device's signing request, `duration: 8760h`, the usages
`client auth` and `digital signature` and the issuer `fleetd-ca`; reads it
once a second until it is issued, denied or failed, at most 30 s; and deletes
it in every case. See [enrollment.md](enrollment.md#approval-and-the-signer).

## Replacing the CA

cert-manager replaces the CA on its own schedule: the Certificate
`fleetd-ca` runs 87600 h and is renewed 1440 h before its end, with a new
key by default since cert-manager 1.18, into the same Secret. Nothing in the
fleet service starts a replacement. The fleet service reads the `ca.crt` of
the mounted Secret once a minute, and notices a new one within a minute of
the file showing it. That minute counts the fleet service's own look alone:
the kubelet brings a changed Secret into a pod's volume with a lag of its
own, a minute or more, which comes before it. cert-manager signs with the
new CA from when it has it; a device certificate it issues before the file
shows that CA is under no CA the fleet service trusts and is given to
nobody, and the device or the operator asks again
([enrollment.md](enrollment.md#renewing-a-certificate)). Once the file shows
the new CA the fleet service runs the overlap
[enrollment.md](enrollment.md#replacing-the-ca) describes: 30 days in which
device certificates are issued under the new CA, both CAs are admitted at
the broker, and every device is told to renew. The fleet service's and the
broker's own certificates stay under the old CA meanwhile; cert-manager does
not issue a certificate anew because its CA's was.

At the overlap's end the fleet service asks cert-manager to issue the
Certificates `fleetd-broker` and `fleetd-broker-client`
(`FLEETD_SERVER_CERTIFICATES`) anew, as `cmctl renew` does: it reads each
and updates its status with the condition `Issuing`, status `True`, reason
`ManuallyTriggered`. It asks again every minute while one of them cannot be
asked or was not issued since the new CA (its `status.notBefore` is before
the new CA's own), logging `server-certificates-not-renewed` with
`certificate`, `ca` and `reason` (`not-asked` or `not-issued`); each ask is
logged `server-certificate-renewal-asked`, and the end
`server-certificates-renewed`. What is left to ask is kept in the database,
until each was issued or the CA is replaced again: while an overlap runs
nothing is asked, and its end asks anew.
The overlap ends at the broker whether or not cert-manager answers. The
broker shows a certificate issued anew at its next connection, without a
restart.

What an operator has to know
([ADR 23](adr/23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)):

- **The route's certificate is not issued anew by the fleet service.** It is
  no Certificate of the manifests: cert-manager's openshift-routes
  controller writes it from the Route's annotations. After the overlap,
  check which CA the route shows and have that controller issue it again if
  it is the old one.
- **A broker that restarts during an overlap** reads the new CA alone from
  its file and refuses the fleet service, whose client certificate is still
  under the old one, so it gets no list and admits no device. The fleet
  service, refused with Not authorized while an overlap runs, asks
  cert-manager for the Certificate `fleetd-broker-client`
  (`FLEETD_BROKER_CLIENT_CERTIFICATE`) anew, as at the overlap's end, logs
  `server-certificate-renewal-asked` with the `reason` `refused-by-broker`,
  and asks again at most once a minute while it is still refused and the
  Certificate was not issued since the new CA. Once the Secret shows the new
  certificate in its pod, its next attempt is admitted and the broker is
  told both CAs again. Until then no device is admitted: a minute or two
  ([ADR 24](adr/24-issue-the-fleet-services-client-certificate-anew-when-the-broker-refuses-it-in-an-overlap.md)).
  The broker's own certificate is not issued anew before the overlap's end.
- **A device that missed the overlap** is `Offline` and still shown under
  the old CA; delete it and start it again with a new token and the new CA
  certificate ([enrollment.md](enrollment.md#replacing-the-ca)).
- None of this has run on a cluster yet; the check below is written and
  waits for one.

## Checks on a cluster

```sh
make e2e-openshift FLEETD_E2E_NAMESPACE=<empty namespace> FLEETD_E2E_IMAGE=<image>
```

builds `bin/fleetctl` and runs `go test ./test/e2e/` against the cluster `oc`
is logged in to: it applies `deploy/openshift/overlays/e2e` to the namespace,
runs the checks and deletes what it applied. Without `FLEETD_E2E_NAMESPACE`
it exits non-zero naming it and runs nothing. The overlay's other values come
from `FLEETD_E2E_BOOTSTRAP_IMAGE` (default: the image),
`FLEETD_E2E_ROUTE_HOST` (default `fleetd-<namespace>.<the cluster's apps
domain>`), `FLEETD_E2E_BROKER_ROUTE_HOST` (default
`fleetd-broker-<namespace>.<the cluster's apps domain>`) and
`FLEETD_E2E_ADMIN_EMAIL` (default `fleetd-e2e@example.com`);
`FLEETD_E2E_NO_CERT_MANAGER_KUBECONFIG` names a second cluster without
cert-manager for the check of that case. `make check` skips the cluster
checks; it renders the overlays offline and checks their structure wherever
`oc` or `kubectl` is on `PATH`.

The check of a replaced CA sets `FLEETD_CA_OVERLAP=2m` on the fleet service,
replaces the CA by deleting the Secret `fleetd-ca`, and after the overlap
expects the broker to show and admit the new CA alone.
