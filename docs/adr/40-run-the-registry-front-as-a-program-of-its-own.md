# 40. Run the registry front as a program of its own

Status: accepted (2026-12-16)

## Context

Every image a device pulls had to be public: a device holds no credential of
a registry, and one put on thousands of devices is a credential nobody can
take back. A device does hold a certificate of the fleet's CA, and the fleet
service knows which images each device is to run. A registry in front of the
real ones, the *registry front*, can use both: it holds the registries'
credentials, and serves a device what its desired state names.

Pulling images is a different load from the fleet service's. It is long
transfers of many megabytes for every device at once, where the fleet
service answers short requests and has one writer of one database on one
volume, so it runs as exactly one pod.

## Decision

**The front is `fleetreg`, a program and an image of its own**
(`cmd/fleetreg`, `internal/registry`, `containers/fleetreg/Containerfile`),
not a command of `fleetd`. It keeps nothing on disk and any number of them
run side by side, so it is scaled and restarted apart from the fleet service,
and an image that pulls for every device holds neither the fleet service's
database code nor `fleetctl`.

**Two endpoints, with TLS ended in two places.** Registry requests arrive as
plain HTTP on `:8884`, behind a router that ends TLS with a certificate of a
public CA: container tools trust a registry as the system does, and giving
every tool on every device the fleet's CA for one host is more than the
front is worth. Credential requests arrive on `:8885`, where the front ends
TLS itself with a server certificate under the fleet's CA, because the
client's certificate is the question and only whoever ends the connection
can read it. On OpenShift that is an edge route without a certificate of its
own and a passthrough route.

**A pull credential the front signs and does not store.** `POST /credential`
with a device certificate answers `username`, the DID, and a `password` that
is the unpadded URL-safe base64 of the expiry (8 bytes, seconds, big-endian)
followed by HMAC-SHA256 over the DID, a zero byte and those 8 bytes, with a
key every front holds. It is valid for 24 hours. Any front checks any
front's credential without a shared store, and a registry client needs
nothing but Basic authentication. The certificate is verified in the
handler, not in the handshake, as the broker does it
([ADR 23](23-renew-over-the-one-connection-and-refuse-certificates-at-the-connect.md)),
so that the device is told why it is refused.

**What the front knows comes over the broker.** The fleet service already
publishes the list of enrolled devices on `fleet/broker`, retained. It now
also publishes each device's images, on 4096 retained topics
`registry/images/<first three characters of the DID>`. The front connects as
`fleet-registry`, a second common name the broker always admits, which may
subscribe to those topics and publish nothing. The front needs no way into
the fleet service and no database, a new front is told everything when it
subscribes, and a deleted device is gone from every front as fast as from the
broker. The images are in shards and not one topic for each device because
the broker sends a new subscriber at most 8192 retained messages.

**The fleet service publishes the shards beside the list, not in the list's
turns.** The plan had the loop that publishes the list also publish the
shards. Working out the images of every device takes the longer the more
devices there are, and in that loop it delayed the list, which is what closes
a deleted device's connection: two tests of that delay failed. A goroutine
of its own (`runImages` in `internal/fleetd/broker.go`) publishes the shards,
told by the list loop after each list and by each change of a desired state.
The shards may therefore follow a list by a moment. That loses nothing: the
front refuses a device the list does not name whatever a shard says.

**The front asks an upstream only what it must.** A manifest is fetched and
checked against the digest asked for before any of it is passed on; a blob is
served when it is the config or a layer of a manifest the device may have,
which the front finds by asking the upstream for manifests alone. It asks a
Bearer realm for a token only over HTTPS, follows a redirect to another host
without its credential and none to an address without TLS, so an upstream's
credential goes to that upstream and nowhere else. In a manifest, only a
SHA-256 digest names something: nothing else an upstream wrote there becomes
part of a request.

**The manifests kept in memory are bounded by their bytes as well as their
number.** The front keeps the 1000 manifests it used last, and a manifest
may be 4 MiB: by number alone that is up to 4 GiB in a pod limited to 512Mi.
It keeps 64 MiB of them at most, which is every manifest of ordinary size
and 16 of the largest.

**A transfer nobody moves is ended, from either side.** An upstream that
sends nothing for 30 s and a device that takes nothing for 30 s both end the
transfer, and so does the device's deletion, also while the front waits for
the device to read. Otherwise a device that asks and does not read would
hold one of the front's 1000 requests for as long as it liked.

**A request that ends while an upstream is asked is not the upstream's
failure.** A device that closes its connection, or a front that stops, while
the front waits for an upstream is logged with a reason of its own,
`device-gone` (status 499) or `stopping` (503), and gets no answer. Logged as
`upstream`, it sent an operator looking for a fault where none was. These
two reasons are beside the ones the front's specification lists.

**Nothing local starts a front.** `make cloud-up` and `fleetd local up` stay
as they are. Local devices pull public images from where they are, and a
front on a developer's machine would need a certificate the devices trust
for a registry.

**The pods are alive while they listen.** The Deployment's readiness is
`/healthz`, which says whether the list was read. Its liveness is the open
port, not `/healthz`: a front that waits for the broker is to keep waiting,
and restarting it would not bring the broker back.

## Consequences

- Two more hosts for an operator to name, and two Secrets to create before
  the first apply: the upstream credentials and the signing key. No manifest
  holds either.
- The registry route is served with the router's certificate. A cluster
  whose router has no certificate devices trust cannot serve devices through
  the front until it has one.
- Replacing the signing key makes every credential issued so far invalid at
  once. Devices ask for a new one; nothing else is lost.
- Everything is streamed through the front: it pays for every byte twice, in
  and out. A cache, or sending devices to an upstream's storage directly, can
  come later without changing what a device does.
- Until the fleet service names the front in the desired state it gives out,
  the front serves whoever asks it and no device does.
