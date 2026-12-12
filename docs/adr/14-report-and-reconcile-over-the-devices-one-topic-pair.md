# 14. Report and reconcile over the device's one topic pair

Status: accepted (2026-12-12, package `10_device_reconcile`); what it says of
a connection the QM agent could not listen on is narrowed by
[ADR 15](15-replace-a-connection-the-qm-agent-could-not-listen-on-in-time.md)

## Context

A device now tells the fleet service what it runs (its inventory), asks for
its desired state, and is nudged to ask. All of it goes over the broker as
uProtocol messages, on the two topics the broker lets a device use:
`<did>/fleet` to publish and `fleet/<did>` to subscribe
([broker.md](../broker.md#topics)). The package says what is sent; several
things of how were decided while it was built, and are recorded here so that
the next change does not undo them by accident.

## Decision

**The QM agent matches the responses to its requests itself.** `up-rust`'s
`InMemoryRpcClient` registers a listener for responses from any source to
the client's own address, which the MQTT transport turns into the topic
filter `+/<did>`. The broker refuses that subscription: a device may
subscribe to `fleet/<did>` only. The agent therefore registers one listener
for everything from the authority `fleet` to its DID, sends its requests
with `UTransport::send`, and tells a response to its own request, by the
request's id, from a nudge. The listener is registered again on every
connection, which is a new transport
([ADR 12](12-reconnect-to-the-broker-in-the-qm-agent-not-in-the-mqtt-transport.md)).

**The fleet service writes uProtocol's MQTT 5 mapping in Go.** There is no
uProtocol library for Go that the project uses, so `internal/uplink` writes
and reads the user properties of `up-transport-mqtt5` 0.4.0 and holds a
publication to its topic: the source and the sink it names must be the
authorities of the topic it arrived on. That is what makes a device's DID in
a message the DID the broker admitted. `uplink.Parse` does not drop a
message that has outlived its time-to-live, which the Rust transport does on
reading; the fleet service answers what a device asked whenever it reads it.

**A device's state is worked out, not stored.** The fleet service stores
the last inventory and when it arrived (`actual`, `last_seen_ns`, columns
added to `devices` when a database lacks them) and works `Enrolled`,
`Online` or `Offline` out when a device is read or counted, from its own
clock. No timer changes a row, and a restart changes nothing. The clock is
`fleetd.Options.Now`, which the fleets store now takes too, so the creation
times of fleets and devices follow it.

**A report is no change.** Keeping an inventory takes no change number and
makes no audit entry. The inventory is kept as the device sent it, whole.

**A nudge follows the commit and is waited for by nobody.** The fleets store
tells `OnDesiredChange` the devices whose desired state got another change
number once the transaction is committed, and the catalog tells
`OnDefaultReleaseDone` after its own commit; the fleet service then puts one
nudge per device into its outbox. A change is answered without the broker
having been asked. `fleetd.Options.NoNudges` turns these nudges off, for
tests of the device's own interval; a build of `fleetd` never sets it.

**A response goes out before the nudges that wait.** Everything the fleet
service sends goes through one outbox, one message at a time. A device
waits 5 s for its desired state and a change of a large fleet queues a nudge
per member, so responses are sent first, and each kind in its order.

**Connected means subscribed.** The fleet service counts as connected to the
broker, for the status and for nudges, once the connection is subscribed to
`+/fleet`: before that a device's acknowledgement would be lost.

**A nudge is remembered until it expires.** An update that answered `Sent`
keeps its nudges until their time-to-live ends, so that a late
acknowledgement is taken and not logged as a dropped message; they are
forgotten when a later nudge is sent after that time. Any response to a
nudge acknowledges it, whatever status it carries: it says the device heard.

**Whoever needs the DIDs reads the DIDs.** The list for the broker, the
members of a fleet for an update, and the working-out of desired states do
not read the devices' inventories (`Store.ListDIDs`, and the work-out's own
read), which are up to 256 KiB each.

**Without a broker connection there is nothing to wait for.** An update on
demand answers `Expired` for every device at once, and the status says
`unreachable`, also for a fleet service that was given no broker.

**A response nobody waits for is dropped.** A device's response to a nudge
that expired, or to none, is dropped with the reason `unexpected-type`, as
before the fleet service sent any request.

**An update's times are integers as written.** `ttl_seconds` and
`wait_seconds` are JSON integer literals; `300.0` and `3e2` are refused as
not whole numbers. A request without a body takes the defaults, as the
approval of an enrollment request does. `internal/fleetd/update.go` repeats
the error types and messages of an unknown device and an unknown fleet
rather than widening the API of `internal/fleets`.

**The MCP tools take `now` as an argument.** A call without `now` set to
true is refused with 400 `invalid-request`, the type of every argument a
tool does not accept, where `fleetctl` without `--now` is a usage error
([ADR 02](02-type-client-mistakes-before-a-command-runs.md),
[ADR 06](06-serve-mcp-tools-through-the-rest-handlers.md)).

**`fleetctl` gives an update the wait and 30 s more.** `Client.DoWithin`
sets the request's limit, so a `--wait` above the client's usual 30 s is not
cut short.

**The host agent reads the host's programs with a limit.** `bootc status
--json` and `systemctl is-active qm.service` are run for every read status,
side by side, each killed after 3 s, with tokio's `process` feature. A slot
of bootc's status that is null or left out is reported as null. A status
without `os`, from a host agent of an earlier version, reads as
`{"state":"Unknown","reason":"not-reported"}` and `qm` `Unknown`.

**A silent host agent is asked again after `--ask-again-seconds`.** A host
agent that answers is asked every `--poll-interval-seconds` (2 s); one that
did not answer is asked again over a new connection after the pause that
was there before (10 s), so a host agent that comes back is whole in the
inventory up to about 10 s later.

**What failed is tried again after 5 s.** An inventory the broker did not
take, and a connection the QM agent could not register its listener on, are
tried again after 5 s, not after the inventory's or the reconcile interval.
The 5 s a desired state has to be answered count from when the broker has
the request. A device that enrolls anew names no desired state until it has
taken one in.

**The tests of `fleetctl`'s commands run the built binary.** They are in
`cmd/fleetctl`, where the earlier ones are; `internal/cli` has no tests of
its own.

## Consequences

- A second kind of request from the device needs no new subscription, only
  another id to match.
- A change of `up-transport-mqtt5`'s mapping has to be made in
  `internal/uplink` too; its tests hold the properties by name.
- `device list --state Online` is a comparison of `last_seen_ns` with the
  clock in SQL; a device whose reports stop is `Offline` 180 s later without
  anything having run.
- The shape of `bootc status --json` is the one the package gives. It was
  not confirmed against a booted AutoSD device: none was at hand when this
  was built.
