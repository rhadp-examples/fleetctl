# Update AutoSD devices over the air, from the OS image to the apps in QM

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this PRD and the specs derived from it talk about "devices" and not "vehicles".

Demonstrate over-the-air updates for bootc-based AutoSD devices with a QM partition: each device reports what it runs, the fleet service says what it should run, and agents in the safety partition and in QM bring the OS image, the nested app containers and their configuration to that state, either automatically or only once the device and an operator approve, and return to the last working state on their own when an update fails.

## Goals

- For every enrolled device, `fleetctl device show <did>`, the REST API and the MCP server show the booted, staged and rollback OS image digests and versions and, for every app in QM, its class, revision, image digest and health, no later than 60 s after any of them changes on the device.
- Assigning a release that changes an app's image or config to a fleet in automatic mode brings every online member to that revision without a reboot, and each member's inventory ends in `Updated` for that app.
- Assigning a release with a new OS image reboots each member into it; an image that fails to boot or fails the post-boot health check brings the device back to the previous image with no operator action.
- In safe mode, no app restart and no reboot happens until both the operator and the device approve it, unless an operator forces it; a config change that needs no restart applies without approval.
- An operator's "update now" reaches an online device and starts its reconcile within 10 s.
- Turning on an in-device signal starts the pre-staged, entitled feature that names it within 10 s, also while the device has no cloud connection.
- One command builds the device image, one pushes the images a release names and prints their digests, and one starts N QEMU devices that enroll with a fleet service on the same machine, on Linux and on macOS on Apple silicon.
- The demo runs with two device types, three fleets and at least two QEMU devices at once.
- A deleted device is refused by the broker within 60 s.
- Nothing in the device agents names a vehicle or an automotive concept: signals, apps and features are data.

## Non-goals

- The fleet service's own interfaces, credentials, audit log, fleet model and enrollment tokens. They are `.specs/prd/01-fleet-service.md`; this PRD adds endpoints, commands and tools under its rules.
- Device metrics. They are `.specs/prd/03-device-metrics.md`.
- Physical hardware. Every device in this PRD is a QEMU device started on a developer machine. The TI SK-AM69 (U-Boot) and the Qualcomm SA8775P with its A/B-slot bootloader follow in a later PRD.
- Jumpstarter, and tests that run on the cluster. They come with the cluster image build in a later PRD.
- Building the device image with `caib` on the OpenShift cluster. Here it is built locally with `aib`.
- Simulated devices (the agent's update logic against a faked host and QM). A later PRD.
- Changing anything on the host (safety partition) other than its OS image. The host agent switches, configures and installs nothing there.
- Staged rollouts, image deltas, download windows and schedules, and metered-network handling. Downloads start as soon as an update is detected.
- Delivering secrets to apps, and registry credentials on devices. Every image a release names must be pullable without credentials.
- Signing images and verifying signatures. The device accepts only digest-pinned images of its own device type.
- Updating, restarting or reconfiguring the QM partition itself apart from the OS image. QM changes only with the OS.
- A prompt on the device that asks its user for approval. The device's approval is one signal, `safe-to-update`.
- Rules on the device that derive `safe-to-update` from other signals. Whatever sets it is outside this PRD; the demo sets it by hand.
- SOME/IP and BlueChi.
- A functional-safety argument (freedom from interference, ASIL). The partition split is shown, not certified.
- Domain-specific content: vehicle signals, automotive apps. The demo is one generic device with one generic workload in QM.
- CI pipelines that build and publish the images.

## Background

- This repository holds no code yet. `.specs/prd/01-fleet-service.md` specifies the fleet service `fleetd`, `fleetctl`, the MCP server, device types, fleets, releases, desired state, enrollment tokens and approval, the fleet service's CA, and the rules every command and tool follows (JSON output, error envelope, permissions, audit, `--wait`).
- QM is a container started by `qmc` with `crun`, with its own systemd and podman; the apps in it are nested containers, invisible to host podman. Its writable state lives under `/var/qm` and survives an OS rollback; its root filesystem is part of the OS image.
- github.com/rhadp-examples/autosd-example shows how AutoSD images are built and run locally, and this PRD adopts its way. Its `bin/auto-image-builder.sh` runs `aib` inside a privileged container (`quay.io/centos-sig-automotive/automotive-image-builder`) under rootful Podman, on macOS through a rootful Podman machine, so nothing but Podman is installed; `make build-autosd` calls it as `auto-image-builder.sh -d build --target qemu <manifest> <image>` and writes a QCOW2 image under `images/`. Its manifests (`manifests/*.aib.yml`) put container images and quadlet units into the QM partition through `qm.content.container_images` and `qm.content.add_files`. Its `bin/air` starts a QCOW2 image in QEMU with whichever accelerator the machine has (KVM, HVF, else emulation), with options for memory (2 GB by default), a forwarded SSH port (2222 by default), further port forwards, a serial socket, a shared directory and a throwaway snapshot. Its example images log in as root with a fixed password.
- shetze/auto-apps shows how a host service and a QM service share a socket directory mounted into QM through `/etc/qmc.conf.d`, and how a privileged host helper accepts only an allowlist of operations from QM.

## Requirements

### Flow: Building the device image and running QEMU devices

From an empty checkout to devices that boot and ask to enroll.

Constraint: the image is built and run the way github.com/rhadp-examples/autosd-example does it: an `aib` manifest (`manifests/*.aib.yml`), built by `aib` inside its container through `bin/auto-image-builder.sh` under rootful Podman, and started in QEMU by `bin/air`. Both helpers are copied into this repository.

The repository holds the manifest of a minimal AutoSD bootc image with a QM partition, the host agent, the QM agent, the device-state service and the demo apps; the baked demo app and the QM agent are in the manifest's `qm` content, each with its quadlet unit. `make image DEVICE_TYPE=<type>` builds the image for the machine's own architecture (`aarch64` or `x86_64`), labels it `device.type=<type>` and writes a QCOW2 image under `images/`. The only tool it needs installed is Podman. The device type is a build parameter and nothing else differs between two types' images. The demo builds `demo-a`, and `demo-b` to show the type checks. The image allows a root login with a fixed, documented password on the serial console and over SSH; it is a demo image.

The demo apps are one small program built in this repository, `ticker` (new): it reads a TOML config at start, logs its message at the configured interval, and answers a health check. It runs under three names, one per app class: `ticker` baked into the OS image (platform-bound), `ticker-extra` pulled (independent) and `ticker-ondemand` (feature on demand, started by the signal `accessory=connected`). It stands for any workload in QM.

`make device-images DEVICE_TYPE=<type> VERSION=<v>` builds what a release names, the OS image as a bootc container image and the `ticker` image, pushes them to `$(REGISTRY)/$(NAMESPACE)` and prints each image's repository and digest as JSON, in the form `fleetctl release create` takes. `REGISTRY` is `quay.io` unless set; any registry the caller is logged in to with Podman works, among them `ghcr.io` and OpenShift's internal registry.

`make vm-up N=<count> DEVICE_TYPE=<type>` starts N QEMU devices from the built image, each through `bin/air` with its own copy of the disk, its own machine id, serial log and forwarded SSH port (2222 and up). Each is given, for its first boot, the fleet service's URL, the CA certificate and a one-time enrollment token, which the command takes from the fleet service `make cloud-up` started, with the caller's `fleetctl` credential. `make vm-list` prints each device's DID, state, SSH port and log path as JSON, and `make vm-down` stops them and deletes their disks. A device started this way boots, and its enrollment request is `Pending` within 180 s of `vm-up` returning.

Constraint: `make image`, `make device-images` and the `vm-` commands work on Linux (`aarch64` and `x86_64`, with KVM) and on macOS on Apple silicon (`aarch64`, with HVF). The build needs rootful Podman: on Linux it is run as root, on macOS in a Podman machine set rootful.

Failures: `make image` without Podman, or on macOS without a running rootful Podman machine, exits non-zero saying which is missing and writes no image; run from inside a container it is refused, as the wrapper refuses. A build that fails leaves no image under `images/`. `make device-images` without `NAMESPACE`, or when the push is refused, exits non-zero naming the variable or the registry's refusal and prints no digests. `make vm-up` without `qemu-system-<arch>`, without a built image for the device type, or without a running local fleet service exits non-zero naming what is missing and starts nothing. `vm-up` with N above 8 is refused with `too-many-devices`. `vm-up` with a credential that lacks `enrollments:write` exits non-zero with the fleet service's refusal and starts nothing.

### Flow: Device enrollment and connection

The device's side of enrollment, and the connection it keeps afterwards.

When the QM agent starts and the device has no certificate, it generates a key pair and sends the enrollment request of `01-fleet-service.md` over HTTPS, trusting only the CA it was given: its enrollment token, the device's DID (the host's machine id, which the host agent supplies), its device type (read from the booted OS image's `device.type` label), its architecture and its public key. It then asks for the outcome every 10 s, signing each request with its key.

On `Approved` it stores the certificate and the MQTT broker's address that the answer carries, connects to the broker with the certificate within 30 s of the approval, and sends its first inventory. On `Rejected` it writes the reason to the device's log and asks again every 5 min, so that a reopened and approved request still reaches it.

A device that is reflashed gets a new machine id and enrolls as a new device, with a new token; the old one stays until an operator deletes it.

`fleetctl device delete <did> --confirm` makes the broker refuse that DID within 60 s; what the device sends is dropped, it receives nothing, and it stays unenrolled until it is started again with a new token.

Failures: on 401 `invalid-enrollment-token` the agent stops asking and writes the refusal to the device's log. While the fleet service is unreachable, or presents a certificate not signed by the given CA, the agent retries with a back-off capped at 5 min and applies no update. While the broker is unreachable, the agent retries with the same back-off, keeps the apps running as they are, and applies no change that needs the fleet service.

### Flow: Renewing device certificates and replacing the CA

A device keeps its place in the fleet when its certificate nears its end and when the CA changes, without enrolling again.

From 30 days before its certificate expires, the QM agent generates a new key pair and asks the fleet service for a new certificate over its connection through the broker; the request is accepted because it comes over a connection made with the current certificate, for the same DID. No operator approves it. The fleet service answers within 60 s with the new certificate, issued as `01-fleet-service.md` says, valid for 365 days, and with every CA certificate it trusts. The device stores them, reconnects with the new certificate within 60 s, and from then on trusts those CAs. `fleetctl device show <did>` shows when the device's certificate expires and which CA it is under.

On OpenShift, cert-manager replaces the CA on its schedule. Within 5 min of the new CA existing, the fleet service starts an overlap of 30 days: every new device certificate is under the new CA; the fleet service and the broker admit devices with a certificate under either CA; their own server certificates stay under the old CA. Every connected device is told at once, and every other device when it next connects, and renews as above without waiting for the 30 days before expiry. `fleetctl ca show` shows the overlap, its end and how many devices are still under the old CA.

When the overlap ends, the old CA is no longer trusted: the fleet service's and the broker's server certificates are under the new CA, and a device that still holds a certificate under the old CA is refused at the broker. Such a device cannot renew. An operator deletes it and starts it again with a new token and the new CA certificate, as for any deleted device.

Locally the CA is not replaced; renewal before expiry works the same.

Failures: a renewal request for a DID other than the connection's is refused and logged, and no certificate is issued. When no certificate could be issued within 60 s, the device keeps its current one and asks again with a back-off capped at 5 min. A device whose certificate has expired is refused at the broker and is treated as one that missed the overlap. A device that is offline for the whole overlap is listed by `fleetctl device list` as `Offline`, and `fleetctl ca show` counted it until the overlap ended.

### Flow: The MQTT broker in the cloud side

What this PRD adds to the cloud side of `01-fleet-service.md`.

An MQTT 5 broker carries every message between enrolled devices and the fleet service. `make cloud-up` starts it next to the fleet service, with a server certificate under the fleet service's CA; on OpenShift it is part of the same Kustomize manifests, its certificate a cert-manager resource, reached by devices through a passthrough route.

The broker admits a client only with a certificate under a CA the fleet service trusts: one, or two while the CA is being replaced. A device may publish and subscribe only under its own DID; a message it sends under another DID is refused and logged. The fleet service connects with a certificate of its own.

`fleetctl status` (needs `devices:read`) prints whether the fleet service is connected to the broker, and how many devices are `Online`.

Failures: while the broker is unreachable, `fleetctl status` shows `broker: unreachable`, the REST API and the MCP server keep answering, a change of desired state is stored and reaches each device at its next reconcile, and "update now" lists every device as `Expired`. `/readyz` stays 200.

### Inventory reporting

Every enrolled device reports what it runs, so an operator can see each device's actual state beside its desired state.

The inventory holds: the booted, staged and rollback OS image references with digest and version; QM's state (`Running` or `Stopped`); for each app in QM its name, class, revision, image digest, image revision label, config digest, unit state and health; the device's update mode; the update state of each pending change with its reason; pending approvals; active and staged features; and the current in-device signals. The host agent supplies the OS and QM part and the signals, the QM agent the rest.

The device sends its inventory on every change and at least every 60 s. The fleet service keeps the last report with its time; a device is `Online` while reports arrive and `Offline` when none arrived for 180 s. `fleetctl device show <did>` prints the inventory as `actual` beside `desired`.

Failures: when the host agent does not answer the QM agent within 5 s, the inventory is sent with the OS part and the signals marked `Unknown`, reason `host-agent-unreachable`. When the QM agent is down, no inventory reaches the fleet service and the device turns `Offline` after 180 s.

### Flow: Delivering desired state and updating on demand

From the operator's change to the device starting to apply it.

When a device's desired state changes, the fleet service sends that device a nudge; the QM agent fetches the desired state, compares it with its inventory and starts applying the difference within 10 s. A device that was offline reconciles when it reconnects, and every device also reconciles every 15 min without a nudge.

`fleetctl device update <did> --now` (needs `devices:write`) and `fleetctl fleet update <fleet> --now` (needs `fleets:write`) send a nudge with a time-to-live (`--ttl`, default 300 s, at most 86400 s). The command lists each device as `Acknowledged` or `Expired`; an expired nudge changes nothing, since the device reconciles on reconnect anyway.

With `--force`, every disruptive change of the devices concerned that waits in `AwaitingApproval`, or would wait, is activated at once, without the operator's approval and whatever the device's `safe-to-update` says. `--force` needs the permission `approvals:force` in addition, and each forced change is recorded in the audit log with the device and the change.

When an app's new revision needs a higher OS version than the booted one, the app waits in `Blocked`, reason `os-too-old`, and is applied after the OS update. Other app and OS changes in the same desired state proceed independently.

Failures: a desired state the device cannot parse is not applied and is reported as `Failed`, reason `invalid-desired-state`. A nudge for a DID the fleet service does not know is refused with 404 `unknown-device`. `--force` from a personal access token without `approvals:force` is refused with 403 `forbidden`, and no nudge is sent. A `--ttl` above 86400 is refused with 400 `invalid-request`.

### Flow: Updating apps in QM

The QM agent brings each app in QM to the revision its desired state names. An app's revision is its image together with its config.

A change to an app's image or to any of its config files makes a new revision. A platform-bound app's image comes from the OS image and changes only with it; its config can change on its own. An independent app's image is pulled into QM's storage by the QM agent. The agent keeps the running revision and the one before it.

An image change always restarts the app. A config change is activated as its activation mode says: `restart` restarts the app; `reload` writes the files in place and tells the app to reload; `none` writes the files. `restart` is disruptive; `reload` and `none` are not.

After activation, the app must be running, and healthy where it defines a health check, within 120 s. Then its state is `Updated` and the inventory shows the new revision.

When the new revision is not healthy within 120 s, the agent returns to the previous revision and reports `RolledBack`, reason `health-check-failed`, with the failed revision. When the previous revision is not healthy either, a platform-bound or independent app returns to the image and config baked into the OS image and a feature-on-demand app is stopped; the app is reported `Failed`. A revision that failed is not tried again until the desired state changes. Returning to an earlier revision needs no approval.

An independent app that leaves the desired state is stopped, and its unit, config, image and data are deleted; it disappears from the inventory.

Failures: an image that cannot be pulled (registry unreachable, digest not found, credentials demanded) is retried 3 times with back-off, then reported `Failed`, reason `pull-failed`; the running revision is untouched.

### Flow: Updating the OS image

The host agent stages, activates and, when needed, rolls back the bootc OS image, at the QM agent's request.

When the desired OS image digest differs from the booted one, the QM agent asks the host agent to stage it. The host agent checks that the image is named by digest and that its `device.type` label matches the booted image's, pulls it from the registry and stages it, and reports `ReadyToActivate`. The booted image is untouched until activation.

Activation reboots into the staged image; a reboot is disruptive. After the reboot, the host agent checks within 300 s that QM is running, that the QM agent is connected to it, and that every platform-bound app is healthy. When all pass, the state is `Updated` and the previous image stays available as the rollback image.

When the new image fails to boot 3 times, the bootloader boots the previous image and the host agent reports `RolledBack`, reason `boot-failed`. When the post-boot check fails, the host agent rolls back and reboots, and reports `RolledBack`, reason `health-check-failed`, with the checks that failed. Neither depends on QM or on the cloud, and neither needs approval. A digest that was rolled back is not staged again until the desired state changes.

Failures: the host agent refuses, and stages nothing, an image of another device type (`type-mismatch`) and an image named by tag (`not-pinned`). An image that cannot be pulled is retried 3 times with back-off, then reported `Failed`, reason `pull-failed`.

### Flow: Update modes and approval

Whether a staged change is activated at once or waits for approval.

In automatic mode, a change is activated as soon as it is staged.

In safe mode, a non-disruptive change is activated at once. A disruptive change (an app restart, a reboot, stopping a running feature) waits in `AwaitingApproval` until both the operator and the device approve it, in either order; it is activated within 10 s of the second approval.

The operator's approval: `fleetctl approval list [--did <did>]` prints the pending changes, each with an id, the device and what it would do; `fleetctl approval approve <did> <change>` and `fleetctl approval deny <did> <change>` decide one. The operator may be a person or an AI agent: the decision is accepted from any credential that carries `approvals:write`, and is recorded with it. A denied change stays staged, in state `Denied`, and is not activated until approved again or until the desired state changes. An approval holds until the device activates the change or the change leaves the desired state; it does not expire.

The device's approval is the signal `safe-to-update`, the one signal name this PRD defines. The device-state service (new, on the host) holds the device's signals as `name=value` pairs; the device approves while `safe-to-update` is `true`. It is read when the change is staged and again whenever it changes. While it is not `true`, the change waits with reason `device-not-safe`. The demo sets signals on the device with `device-state set safe-to-update=true accessory=connected`.

A change an operator forced (`--force`) is activated without either approval.

Failures: while the device-state service is unreachable, or `safe-to-update` was never set, a disruptive change waits with reason `device-state-unavailable`; it is never treated as approved. Approving or denying a change that is no longer pending is refused with 409 `wrong-state`; one that never existed, with 404 `unknown-change`.

### Flow: Features on demand

Apps the device does not have yet, installed when the operator, an entitlement or an in-device signal calls for them.

A release lists the features available to its device type, each an app of class feature-on-demand, optionally naming a signal (`accessory=connected`). A feature becomes part of a device's desired state when the operator adds it (`fleetctl feature add <feature> --fleet <fleet> | --device <did> [--prestage]`, removed with `feature remove`), or when the device holds an entitlement for it (`fleetctl entitlement grant <did> <feature> [--until <date>]`, `entitlement revoke`, `entitlement list`). Installing and starting a feature is not disruptive.

A feature without a signal is installed and started. A feature with a signal that is marked `prestage`, or that the device is entitled to, is downloaded and installed but not started, and shown as `Staged`.

When a feature's signal turns on and the feature is staged, the QM agent starts it within 10 s, also without a cloud connection, and reports it on its next connection. When the feature is not staged, the QM agent asks the fleet service; with an entitlement the feature is added to the device's desired state and installed as usual, without one the request is refused and the feature is shown `NotEntitled`. When the signal turns off, the feature is stopped and stays `Staged`.

When an entitlement expires or is revoked, or the operator removes a feature, the feature is stopped, and its unit, config, image and data are deleted within one reconcile. Stopping a running feature is disruptive, so in safe mode its removal waits for both approvals; a feature that is only staged is removed at once.

Failures: adding a feature the device's or fleet's release does not list is refused with 404 `unknown-feature`. An entitlement whose `--until` is in the past is refused with 400 `invalid-request`. When a signal turns on for a feature that is not staged while the device has no cloud connection, the feature is shown `Pending`, reason `offline`, and the request is made on reconnect.

### What this PRD adds to the fleet service's interfaces

Constraint: every endpoint, command and tool here follows `01-fleet-service.md`: JSON output, the error envelope, `--confirm`, `--wait` and `wait_seconds`, one MCP tool per command, the audit log.

| `fleetctl` command | Permission |
|---|---|
| `status` | `devices:read` |
| `device update <did> --now`, `fleet update <fleet> --now` | `devices:write`, `fleets:write`; with `--force` also `approvals:force` |
| `approval list`, `approve`, `deny` | `approvals:read`, `approvals:write` |
| `feature add`, `feature remove` | `fleets:write` or `devices:write` |
| `entitlement grant`, `revoke`, `list` | `entitlements:write`, `entitlements:read` |

New permissions: `approvals:read`, `approvals:write`, `approvals:force`, `entitlements:read`, `entitlements:write`. An API key and the admin token carry them all.

The desired state of `01-fleet-service.md` gains: the features the operator added or the device is entitled to, each with whether it is pre-staged. The resting states `--wait` waits for are `Updated`, `RolledBack`, `Failed`, `Denied`, `Blocked` and `AwaitingApproval`, and `Offline` for a device that is not reporting.

### Constraint: The boundary between QM, the host and the cloud

Constraint: what may talk to what.

Constraint: messages between the host agent and the QM agent are uProtocol messages over Zenoh, on a local socket shared into QM. Messages between an enrolled device and the fleet service are uProtocol messages over MQTT 5, through the broker. The device agents are written in Rust, as everything that runs on a device is; C or C++ is the fallback only where Rust cannot do the job. The fleet service's side is Go, in the module `github.com/txsvc/fleetctl`. `make check`, the repository's one quality command, covers the Rust code as it covers the Go code: formatting check, linter and tests.

Constraint: the QM agent holds the device's only connection to the fleet service and the broker. Before enrollment it speaks HTTPS to the fleet service's two enrollment endpoints, and to nothing else there. Nothing it receives from the cloud is passed to the host agent unchecked.

Constraint: the host has one outbound connection of its own: the host agent pulling the OS image from the registry the device type names. The QM agent likewise pulls app images from their registries.

The host agent accepts requests only over the local socket shared with QM, and accepts only these operations: read status, stage, activate, roll back, read signals. It checks digest pinning and device type itself, whatever the QM agent asked. Any other request is refused and changes nothing. It changes nothing on the host but the OS image.

## Design Decisions

1. **Which transport carries messages inside the device?** uProtocol over Zenoh, on a local socket shared into QM. Why: The person's decision; the pattern recurring across Eclipse SDV projects.
2. **Which transport carries messages between device and cloud?** uProtocol over MQTT 5, through a broker in the cloud side; no Zenoh in the cloud. Why: The person's decision; one message format end to end, and the Go side needs only an MQTT client.
3. **Which device kinds does this PRD cover?** QEMU devices started locally; no physical hardware, no simulated devices, no Jumpstarter. Why: The person's decision; those come later.
4. **How are AutoSD images built and run?** As github.com/rhadp-examples/autosd-example does: `aib` manifests, `bin/auto-image-builder.sh` under rootful Podman and `bin/air` for QEMU, both copied into this repository; `caib` on the cluster comes later. Why: The person's decision.
5. **On which machines must it work?** Linux and macOS on Apple silicon, both required. Why: The person's decision; the person has built and run such images on both.
6. **Must the OS update and automatic fallback be proven before the rest is built?** No. Why: The person's decision; they have done it before and know it works.
7. **What is the demo content?** Generic: one device image whose type is a build parameter (`demo-a`, and `demo-b` for the type checks) and one workload, `ticker`, under three names for the three app classes; no vehicle or automotive content. Why: The person's decision; the architecture is to be reusable in other domains.
8. **How many QEMU devices?** At least 2 for the demo, at most 8 per `vm-up`. Why: The person's decision; it fits a laptop.
9. **What are the repository commands called?** `make image`, `make device-images`, `make vm-up`, `make vm-list`, `make vm-down`, beside `make cloud-up` of `01-fleet-service.md`. Why: The person's decision; `make images` already builds the fleet service's image, so the device's images have a command of their own.
10. **Which registry do devices pull from?** Always a remote one, configurable, `quay.io` by default; `ghcr.io` and OpenShift's internal registry work the same. Devices hold no registry credentials, so the images must be pullable without. Why: The person's decision.
11. **How does one log in to a QEMU device?** As root with a fixed, documented password, on the serial console and over the forwarded SSH port, as the example's images do. Why: The demo and its tests need a way in, and the image is not for production.
12. **What may the host agent do?** Read status, stage, activate, roll back, read signals; it changes nothing on the host but the OS image. Why: The person's decision to keep the host untouched.
13. **Does the host have a connection to the outside?** One: the host agent pulls the OS image from the registry. Why: bootc pulls the image where it stages it; the alternative, handing it over from QM, is unproven.
14. **How does the device approve a disruptive change?** With one signal, `safe-to-update`; no conditions over other signals. Why: The person's decision; it gives no other signal a built-in meaning.
15. **Who approves in safe mode?** Both the device and the operator, in either order; only disruptive changes wait. Why: The operator releases, the device says when it is safe.
16. **May an operator bypass the approvals?** Yes: `--force` on "update now" activates disruptive changes without either approval; it needs the permission `approvals:force` and is recorded in the audit log. Why: The person's decision. It replaces the earlier rule that the cloud can never reboot a device that has not cleared it.
17. **How long does an operator approval hold?** Until the device activates the change or its desired state changes; it does not expire. Why: The device decides when; the operator's release should not run out while the device is in use.
18. **What happens to a deleted device?** The broker refuses its DID within 60 s; its certificate is not revoked. Why: The person's decision.
19. **What does a rejected device do?** It keeps asking for the outcome every 5 min, so a reopened request reaches it. Why: Reopening, which the person chose, needs the device still listening.
20. **How does a device learn where to connect and whom to trust?** It is given the fleet service's URL, the CA certificate and its token at first boot; the enrollment answer carries the broker's address and its certificate. TLS everywhere under the fleet service's CA. Why: The person's decision on TLS; one address is enough to start from.
21. **Which kinds of app does QM run?** Platform-bound (baked into the OS image), independent (pulled) and feature-on-demand (installed when called for). Why: Keeps a tested baseline in the image while allowing app updates and new features without an OS update.
22. **What happens when an app's new and previous revisions both fail?** Return to the image and config baked into the OS image; a feature-on-demand app, which has none, is stopped. Why: The baked revision is the tested baseline and is always on the device.
23. **What triggers a feature on demand?** The operator, an entitlement or an in-device signal; a signal activates a pre-staged feature locally and otherwise asks the cloud. When the signal turns off the feature stops and stays installed; when it is removed everything of it is deleted. Why: Shows both the commercial and the situational case, and works offline when pre-staged.
24. **Does removing a running feature wait for approval in safe mode?** Yes. Why: Stopping a running app is disruptive like any restart.
25. **Do rollbacks need approval?** No: returning to the last working revision or OS image is never held. Why: A device waiting for approval while broken is worse than one that restarts.
26. **Are the timings right?** Inventory every 60 s and offline after 180 s; reconcile within 10 s of a nudge and every 15 min; nudge time-to-live 300 s by default, 86400 s at most; app health within 120 s; OS post-boot check within 300 s; 3 boot attempts; 3 pull attempts; outcome asked every 10 s, every 5 min once rejected. Why: Fast enough for a live demo.
27. **Must images be signed?** No: the device relies on digest pinning and the device-type check. Why: Keeps the first version small.
28. **How does a device renew its certificate?** By itself, from 30 days before expiry or as soon as a new CA exists, over its existing connection and with no operator approval. Why: The person's decision.
29. **Who starts a CA replacement?** cert-manager, on its schedule; there is no command for it. Why: The person's decision.
30. **How long is the old CA trusted?** 30 days from the moment the new one exists. A device that has not renewed by then is deleted and enrolled again. Why: The person's decision.
31. **When do the server certificates move to the new CA?** At the end of the overlap. Why: A device that has not renewed yet trusts only the old CA and must still be able to verify the fleet service and the broker.

## Sequencing

1. **device_components**: `ticker`, the first version of the host and QM agents and the device-state service with the boundary rules, and the Rust workspace under `make check`. Written as the package `07_device_components`.
1a. **device_image**: The AutoSD image, `make image`, `make device-images` and the `vm-` commands. After: device_components. Written as the package `08_device_image`.
2. **device_link**: The MQTT broker and the device's enrollment and connection. After: device_image. Written as the package `09_device_link`.
2a. **device_reconcile**: Inventory, delivering desired state, `fleetctl status` and "update now" without force. After: device_link. Written as the package `10_device_reconcile`.
3. **qm_app_updates**: Image and config revisions, activation, health and rollback. After: device_reconcile. Written as the package `11_qm_app_updates`.
4. **os_image_updates**: Staging, activation, post-boot check and rollback. After: device_reconcile, qm_app_updates. Written as the package `12_os_image_updates`.
5. **safe_mode_approval**: The two modes, `safe-to-update`, operator approval and `--force`. After: qm_app_updates, os_image_updates. Written as the package `13_safe_mode_approval`.
6. **features_on_demand**: Features, entitlements, pre-staging, signal activation and removal. After: qm_app_updates, safe_mode_approval. Written as the package `14_features_on_demand`.
7. **certificate_renewal**: Renewing device certificates and the overlap while the CA is replaced. After: device_link, device_reconcile. Written as the package `15_certificate_renewal`.

## Dependencies

- `.specs/prd/01-fleet-service.md`: the fleet service, its interfaces and rules, desired state, enrollment and the CA. No package exists for it yet; every part of this PRD comes after it.
- github.com/rhadp-examples/autosd-example, read at commit 77bc8fd (2026-08-06): the source of `bin/auto-image-builder.sh`, `bin/air` and the manifest layout; later changes to it are not picked up automatically.
- The container image `quay.io/centos-sig-automotive/automotive-image-builder:latest`: holds `aib` and osbuild; it is pulled by tag, so the builder's version is not fixed.
- Rootful Podman and QEMU on the developer machine.
- A remote container registry the caller can push to and devices can pull from without credentials (`quay.io` by default).
- An MQTT 5 broker, locally and on OpenShift, and cert-manager on the cluster for its certificate.
- AutoSD's bootc, QM (`qmc`) and podman: the OS update, rollback and nested-container behaviour rests on them.

## Verified External API

### autosd-example at commit 77bc8fd: `auto-image-builder.sh`, `air` and aib manifests

Read in its `Makefile`, `README.md`, `bin/auto-image-builder.sh`, `bin/air` and `manifests/examples/qm-container.aib.yml`. The build call is `./bin/auto-image-builder.sh -d build --target qemu <manifest.aib.yml> <image.qcow2>`; the wrapper runs `podman run --privileged` on `quay.io/centos-sig-automotive/automotive-image-builder:latest`, mounts the current directory as `/host`, refuses to run inside a container, and on macOS or in a Podman machine uses `/root/aib-work` as its build directory. Manifest keys read: `name`, `content.rpms`, `content.repos`, `content.container_images` (`source`, `tag`, `name`), `content.add_files` (`path`, `source_path`), the same under `qm.content`, and `auth.root_password`. `air <image>` takes `--nographics`, `--memory` (default 2G), `--ssh-port`, `--port-forward`, `--snapshot`, `--serial-socket`, `--sharedir`, `--arch`, `--noaccel` and `--watchdog`, and chooses among the accelerators `qemu -accel help` lists (kvm, hvf, tcg).

Status: **verified**

### bootc update and automatic fallback of an aib-built image in QEMU

The person reports having built such images on Linux and macOS, updated them with bootc and seen the automatic fallback after failed boots. Nothing of it was read here: not the `aib` command that produces the bootc container image and sets a label on it, not `bootc status --json`, `bootc switch` and `bootc rollback` as AutoSD ships them, not the mechanism that counts boots, and not how a guest started by `air` reaches a fleet service and a broker on the machine that runs it.

Status: **unverified**

### up-transport-zenoh 0.9.1

`UPTransportZenoh::builder<U: Into<String>>(local_authority: U) -> Result<UPTransportZenohBuilder<InitialBuilderState>, UStatus>`, refusing an empty or `*` authority (the DID is the authority); then `with_config`, `with_config_path` or `with_session`, and `build()`; `impl UTransport for UPTransportZenoh`. Depends on up-rust ^0.9 and zenoh ^1.9.0. Read in the crate source, `src/lib.rs` and `src/utransport.rs`, for an earlier version of this PRD.

Status: **verified**

### zenoh 1.10.2

The default features include `transport_unixsock-stream` (crates.io feature list), which the socket shared into QM uses. Read for an earlier version of this PRD.

Status: **verified**

### up-rust 0.9.0

UUri, UMessage, UAttributes (time-to-live, priority), RPC client and server. Signatures not read.

Status: **unverified**

### up-transport-mqtt5 0.4.0

The version is the latest on crates.io (2025-11-13). Assumed: a `UTransport` implementation over MQTT 5 with TLS client certificates, compatible with the up-rust version up-transport-zenoh uses. Signatures and its up-rust requirement not read.

Status: **unverified**

### github.com/eclipse/paho.golang v0.24.0

The version is the latest on the Go module proxy (2026-10-28). Assumed: an MQTT 5 client with user properties and TLS client certificates, which the fleet service's side of uProtocol's MQTT 5 mapping needs. Signatures not read.

Status: **unverified**

### uProtocol in Go

A Go library that builds and reads uProtocol messages was looked for as `github.com/eclipse-uprotocol/up-go` and not found. Assumed otherwise: the fleet service writes and reads the MQTT 5 mapping of uProtocol itself.

Status: **NOT FOUND**

### The MQTT broker

Assumed: a broker (Mosquitto) that admits clients by certificate, limits each to topics under its certificate's common name, can be told to refuse a common name without a restart, runs under `restricted-v2`, and is reached through an OpenShift passthrough route by SNI. Not read or tried.

Status: **unverified**

### Podman quadlet health checks inside QM

Assumed: quadlet units with health checks, and `Notify=healthy`, work in QM's nested podman. Not checked.

Status: **unverified**

## Glossary

- **host**: The AutoSD system outside QM, the safety partition; runs the host agent and the device-state service.
- **QM partition**: The quality-managed partition: a container with its own systemd and podman, in which the apps run as nested containers.
- **QEMU device**: New. An AutoSD image built in this repository and booted in QEMU on a developer machine; the only kind of device in this PRD.
- **host agent**: New. The OTA agent on the host: reports and changes the OS image (bootc), reports QM's state and the signals, at the QM agent's request only.
- **QM agent**: New. The OTA agent in QM: holds the device's connection to the fleet service; enrolls, reports inventory, and updates the apps in QM.
- **device-state service**: New. A service on the host that holds the device's signals as `name=value` pairs, among them `safe-to-update`.
- **signal**: A named value on the device that something there sets; a feature may name one, and `safe-to-update` is the device's approval.
- **broker**: The MQTT 5 broker in the cloud side through which enrolled devices and the fleet service exchange messages.
- **inventory**: A device's report of what it runs: OS images, QM, apps, pending changes, features and signals.
- **app revision**: An app's image together with its config files; a change to either is a new revision.
- **platform-bound app**: An app whose image is baked into the OS image and changes only with it.
- **independent app**: An app whose image is pulled into QM's storage and updated without an OS update.
- **feature on demand**: An app the device gets only when the operator, an entitlement or an in-device signal calls for it.
- **entitlement**: A device's right to a feature, granted by an operator, optionally until a date.
- **baked image**: The image and config of an app as built into the OS image; the fallback when an app's newer revisions fail.
- **disruptive change**: A change that restarts an app, stops a running feature or reboots the device; in safe mode it waits for approval.
- **nudge**: A message from the fleet service telling a device to reconcile now; it carries a time-to-live and holds no state, so losing one loses nothing.
- **reconcile**: The QM agent fetching the desired state, comparing it with what runs, and applying the difference.
