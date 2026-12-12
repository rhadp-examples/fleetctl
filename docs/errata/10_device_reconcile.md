# 10_device_reconcile: where the code differs from the package's text

The package's requirements and what the code does differ in these points.
[ADR 14](../adr/14-report-and-reconcile-over-the-devices-one-topic-pair.md)
records the decisions.

**Who does it.** Two criteria name the QM agent where their own contracts,
and the code, name another program. The desired state is answered by the
fleet service, to the QM agent's request. The OS images and QM's state are
read by the host agent, from `bootc` and `systemctl`, and reach the QM agent
in the status it reads.

**A host agent that comes back.** The package has the QM agent ask the host
agent every few seconds. One that answers is asked every 2 s. One that did
not answer within 5 s is asked again after 10 s (`--ask-again-seconds`), as
before the package, so what it holds is in the inventory up to about 10 s
after it answers again, not 5 s.

**A slot without an image.** The package gives each of `os.booted`,
`os.staged` and `os.rollback` as an image or null for a slot bootc leaves
out. A slot bootc prints as null, or with a null image, is null as well.

**bootc's status.** The keys read from `bootc status --json` are the
package's (`status.<slot>.image.image.image`, `.image.imageDigest`,
`.image.version`). They are the keys bootc 1.17.5 prints on a device booted
from the image of `demo-a` (AutoSD 10, aarch64), where the image names no
version and `version` is null; the host agent's tests hold that output.
`systemctl is-active qm.service` prints `active` there once QM has started,
and `inactive`, then `activating`, while the device boots.

**A host agent of an earlier version.** The package names no value for a
status without `os` and `qm`. The QM agent reads it as
`{"state":"Unknown","reason":"not-reported"}` and `Unknown`.

**The times of an update.** The package says whole numbers of seconds. The
REST API takes them as JSON integer literals only: `300.0` and `3e2` are
refused. A request without a body is taken, with the defaults.

**`now` in the MCP tools.** The package has the tools mirror the commands.
`device_update` and `fleet_update` take `now` as a required argument that
must be true; without it the refusal is 400 `invalid-request`, not a usage
error.

**A message past its time-to-live.** The fleet service does not drop a
publication because its time-to-live has ended; the package asks for no such
check.

**The tests' places.** The checks the package puts in `internal/cli` are in
`cmd/fleetctl`, which runs the built `fleetctl`. The test of the repeated
inventory reads `GET /api/v1/devices/<did>` every 20 ms where the package
says `fleetctl device show`, to miss no report. The test of an update on
demand starts the fleet service without its own nudges, so that the
inventory it waits for can only follow the update.
