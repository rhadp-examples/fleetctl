# Update AutoSD devices over the air, from the OS image to the apps in QM

## Intent

Note: Fleetctl targets updating device ECUs running Red Hat AutoSD/RHIVOS. But in order to keep the option to use the same solution for other domains, eg. robotics or drones, we will talk about "devices" and not "vehicles" in the PRD and the specs derived from it.

Demonstrate over-the-air updates for bootc-based AutoSD devices with a QM partition: each device reports what it runs, a cloud fleet service decides what it should run per device type, fleet and device, and agents in the safety partition and in QM bring the OS image, the nested app containers and their configuration to that state, either automatically or only once the device and an operator approve, and return to the last working state on their own when an update fails. The fleet service is operated by people and by AI agents alike, through a REST API, the `fleetctl` CLI and an MCP server; it has no web interface.

## Goals

- For every enrolled device, `fleetctl device show <did>`, the REST API and the MCP server show the booted, staged and rollback OS image digests and versions and, for every app in QM, its class, revision, image digest and health, no later than 60 s after any of them changes on the device.
- Assigning a release that changes an app's image or config to a fleet in automatic mode brings every online member to that revision without a reboot, and each member's inventory ends in `Updated` for that app.
- Assigning a release with a new OS image reboots each member into it; an image that fails to boot or fails the post-boot health check brings the device back to the previous image with no operator action, on a QEMU device.
- In safe mode, no app restart and no reboot happens until both the operator and the device-state service approve it, while a config change that needs no restart applies without approval.
- An operator's "update now" reaches an online device and starts its reconcile within 10 s.
- Turning on an in-device signal starts the pre-staged, entitled feature that names it within 10 s, also while the device has no cloud connection.
- The demo runs with at least two device types, three fleets and two QEMU devices at once.
- Nothing in the fleet service, the device agents, the REST API, `fleetctl` or the MCP tools names a vehicle or an automotive concept: device types, labels, signals, apps and features are data the operator supplies.
- Every operator action exists as a REST endpoint, a `fleetctl` command and an MCP tool; the three return the same data for the same request and refuse with the same HTTP status and `error_type`.
- An AI agent holding a personal access token completes the whole demo (approve enrollments, create a release, assign it, approve the change, read the result) through the MCP server alone, and again through `fleetctl` alone, with no prompt to answer and no output to parse other than JSON.
- A request with a personal access token that lacks the permission the action needs is refused with 403 and changes nothing; every change that is made is listed in the audit log with the user and the credential that made it.
- One command builds the device image in this repository, and one command starts N QEMU devices from it that enroll with a fleet service running on the same machine, on Linux and on macOS on Apple silicon.
- The fleet service starts as one process on a developer machine, and `oc apply -k` on an empty OpenShift namespace brings up the whole cloud side (fleet service, MQTT broker).

## Non-goals

- Physical hardware. Every device in this PRD is a QEMU device. The TI SK-AM69 (U-Boot) and the Qualcomm SA8775P with its A/B-slot bootloader follow in a later PRD.
- A web interface of any kind: no dashboard, no login page other than the identity provider's own during `fleetctl login`.
- Simulated devices (the agent's update logic against a faked host and QM). Fleets in this PRD are as large as the number of QEMU devices that run; simulation at scale is a later PRD.
- Multi-tenancy. apikit's organizations exist in the fleet service but no fleet resource belongs to one; every caller sees the one fleet.
- Changing configuration on the host (safety partition). Host configuration ships only inside the OS image.
- Staged rollouts (canary batches, success thresholds, disruption budgets). A release assigned to a fleet goes to every member. A later PRD.
- Image deltas, download windows and schedules, and metered-network handling. Downloads start as soon as an update is detected.
- Delivering secrets (credentials, certificates) to apps. The only key material handled is the device's own identity.
- Signing images and verifying signatures. The device accepts only digest-pinned images of its own device type; signing with cosign and verifying on the device is a later PRD.
- Renewing and revoking device certificates. A certificate is valid for 365 days; deleting a device does not revoke it.
- Updating, restarting or reconfiguring the QM partition itself apart from the OS image. QM changes only with the OS.
- A prompt on the device that asks its user for approval. Approval comes from the device-state service and the operator.
- Domain-specific content: vehicle signals, automotive apps, a vehicle data model. The demo is one generic device with one generic workload in QM.
- Building the device image with `caib` on the OpenShift cluster. In this PRD the image is built locally with `aib`; the cluster build is a later PRD.
- Compatibility with the flightctl API. The data model follows flightctl's (device spec and status, fleets, templates) so a later move is possible, but no flightctl client or server is used.
- SOME/IP and BlueChi. OTA messages inside the device go over uProtocol on Zenoh, and between device and cloud over MQTT.
- A functional-safety argument (freedom from interference, ASIL). The partition split is shown, not certified.
- CI pipelines that build and publish the images. The images are built and pushed with the repository's own commands; a pipeline is a later PRD.

## Background

- This repository holds `README.md`, `LICENSE` and `AGENTS.md` and no code. Everything this PRD names in the repository is new. An earlier version of this PRD was written against another repository (AutoSD image manifests built with `caib`, the number-station app, Tekton pipelines); none of it is here, and this PRD does not depend on it.
- QM is a container started by `qmc` with `crun`, with its own systemd and podman; the apps in it are nested containers, invisible to host podman. Its writable state lives under `/var/qm` and survives an OS rollback; its root filesystem is part of the OS image.
- github.com/txsvc/apikit is a Go toolkit for authenticated JSON APIs, used here as a library. Its server (Echo, SQLite through a pure-Go driver, `config.toml`) brings health probes (`/healthz`, `/readyz`, `/version`), a JSON error envelope (`{"error": {"code": N, "message": "...", "error_type": "..."}}`), ETags, users and organizations, and three bearer credentials: an admin token made at first boot, API keys issued at OAuth login (GitHub), and personal access tokens (PATs) that carry `resource:action` permissions and are never admin. A project mounts its own routes on the server's API group (default `/api/v1`) and registers its own permissions.
- apikit's CLI is a command tree a project embeds and extends (`akc` is its own client). Its conventions are what makes it usable by agents: JSON only on stdout, human-readable messages on stderr, errors as the same JSON envelope, exit code 0 for success, 1 for an error from the API and 2 for an error on the client side, `--json` on help for discovery, no interactive prompt (a destructive command needs `--confirm`), and credentials from flags, then environment variables, then `$HOME/.<prefix>/config.toml`.
- github.com/rhadp-examples/autosd-example shows how AutoSD images are built and run locally, and this PRD adopts its way. Its `bin/auto-image-builder.sh` runs `aib` inside a privileged container (`quay.io/centos-sig-automotive/automotive-image-builder`) under rootful Podman, on macOS through a rootful Podman machine, so nothing but Podman is installed; `make build-autosd` calls it as `auto-image-builder.sh -d build --target qemu <manifest> <image>` and writes a QCOW2 image under `images/`. Its manifests (`manifests/*.aib.yml`) put container images and quadlet units into the QM partition through `qm.content.container_images` and `qm.content.add_files`. Its `bin/air` starts a QCOW2 image in QEMU with whichever accelerator the machine has (KVM, HVF, else emulation), with options for memory (2 GB by default), a forwarded SSH port (2222 by default), further port forwards, a serial socket and a throwaway snapshot. Its example images log in as root with a fixed password.
- Two projects shaped the design. flightctl's device spec and status, fleets with label selectors and templates, and its update states are the model for the fleet service. shetze/auto-apps shows how a host service and a QM service share a socket directory mounted into QM through `/etc/qmc.conf.d`, and how a privileged host helper accepts only an allowlist of operations from QM.

## Requirements

### Flow: Building the device image and running QEMU devices

From an empty checkout to devices that boot and ask to enroll.

Constraint: the image is built and run the way github.com/rhadp-examples/autosd-example does it: an `aib` manifest (`manifests/*.aib.yml`), built by `aib` inside its container through `bin/auto-image-builder.sh` under rootful Podman, and started in QEMU by `bin/air`. Both helpers are copied into this repository.

The repository (all new) holds the manifest of a minimal AutoSD bootc image with a QM partition, the host agent, the QM agent, the device-state service and the demo apps; the baked demo app and the QM agent are in the manifest's `qm` content, each with its quadlet unit. `make image DEVICE_TYPE=<type>` builds the image for the machine's own architecture (aarch64 or x86_64), labels it `device.type=<type>` and writes a QCOW2 image under `images/` that QEMU can boot. The only tool it needs installed is Podman. The image allows a root login with a fixed, documented password on the serial console and over SSH; it is a demo image. The device type is a build parameter and nothing else differs between two types' images. The demo builds `demo-a`, and `demo-b` to show the type checks.

The demo apps are one small program built in this repository, `ticker` (new): it reads a TOML config at start, logs its message at the configured interval, and answers a health check. It runs under three names, one per app class: `ticker` baked into the OS image (platform-bound), `ticker-extra` pulled (independent) and `ticker-ondemand` (feature on demand, started by the signal `accessory=connected`). It stands for any workload in QM; nothing else in this PRD depends on what it does.

`make vm-up N=<count> DEVICE_TYPE=<type> FLEET_URL=<url>` starts N QEMU devices from the built image, each through `bin/air` with its own copy of the disk, its own machine id, serial log, forwarded SSH port (2222 and up) and one-time enrollment token, which the command obtains from the fleet service with the caller's `fleetctl` credential; `make vm-list` prints each device's DID, state, SSH port and log path as JSON, and `make vm-down` stops them and deletes their disks. A device started this way boots, and its enrollment request is `Pending` at the fleet service at `FLEET_URL` within 180 s of `vm-up` returning.

Constraint: `make image` and the `vm-` commands work on Linux (aarch64 and x86_64, with KVM) and on macOS on Apple silicon (aarch64, with HVF). The build needs rootful Podman: on Linux it is run as root, on macOS in a Podman machine set rootful.

The same image runs on Jumpstarter's QEMU exporter; the automated tests of OS update and rollback run there.

Failures: `make image` without Podman, or on macOS without a running rootful Podman machine, exits non-zero saying which is missing and writes no image; run from inside a container it is refused, as the wrapper refuses. A build that fails leaves no image under `images/`. `make vm-up` without `qemu-system-<arch>`, or without a built image for the device type, exits non-zero naming what is missing and starts nothing. `vm-up` with N above 8 is refused with `too-many-devices`. `vm-up` without a credential that carries `enrollments:write` exits non-zero with the fleet service's refusal and starts nothing. A device whose `FLEET_URL` is unreachable boots and keeps retrying enrollment as the enrollment flow says.

### Flow: Device enrollment and identity

A new AutoSD instance gets a unique identity and joins the fleet service only after an operator approves it.

When the QM agent starts and the device has no identity, it generates a key pair and sends an enrollment request over HTTPS, carrying its enrollment token, the device's DID (the host's machine id, 32 hexadecimal characters, which the host agent supplies), its device type (read from the booted OS image's `device.type` label) and its hardware architecture. The request appears in `fleetctl enrollment list` as `Pending` within 10 s. An instance that is reflashed gets a new machine id and enrolls as a new device, with a new token; the old one stays until the operator deletes it.

An enrollment token is made with `fleetctl enrollment token create [--count <n>] [--ttl <duration>]`, at most 100 per call, valid for 24 h by default and 7 days at most. It is shown once, admits one enrollment request, and is used up when that request is accepted as `Pending`. `make vm-up` makes one per device; a device run through Jumpstarter is given one the same way.

When the operator approves a pending request (`fleetctl enrollment approve <did> [--label k=v ...]`), the fleet service issues a client certificate, valid for 365 days, whose common name is the DID, and the device receives it within 30 s if it is online. The device then shows as `Enrolled` with its type and labels, and its first inventory report follows.

Failures: a request without a token, or with one that is unknown, expired or already used, is refused with 401 `invalid-enrollment-token`, appears nowhere, and the agent stops retrying and writes the refusal to the device's log. A denied request is shown to the device as `Rejected` with the operator's reason; the agent sends a new request no sooner than 1 h later. A request whose DID is already enrolled under another key is refused with `did-in-use`. A request whose device type the fleet service does not know stays `Pending`, and approving it is refused with `unknown-device-type` until the type exists. While the fleet service is unreachable, the agent retries with a back-off capped at 5 min and applies no update.

### Inventory reporting

Every enrolled device reports what it runs, so an operator can see each device's actual state beside its desired state.

The inventory holds: the booted, staged and rollback OS image references with digest and version; QM's state (`Running` or `Stopped`); for each app in QM its name, class, revision, image digest, image revision label, config digest, unit state and health; the device's update mode; the update state of each pending change with its reason; pending approvals; active and staged features; and the current in-device signals. The host agent supplies the OS and QM part, the QM agent the rest.

The device sends its inventory on every change and at least every 60 s. The fleet service keeps the last report with its time, and shows a device as `Offline` when no report arrived for 180 s. `fleetctl device show <did>` prints it as JSON, the desired state beside it.

Failures: when the host agent does not answer the QM agent within 5 s, the inventory is sent with the OS part marked `Unknown`, reason `host-agent-unreachable`. When the QM agent is down, no inventory reaches the fleet service and the device turns `Offline` after 180 s.

### Device types, fleets, releases and desired state

The fleet service decides what each device should run.

A device type has a name, an OS image repository and an architecture, and may name a default release. The demo has the types `demo-a` and `demo-b`.

Constraint: device types, labels, signals, apps and features are names the operator supplies. The fleet service and the agents give none of them a meaning of their own.

A release is immutable and belongs to one device type. It names the OS image by digest and lists apps, each with its class (platform-bound, independent, feature-on-demand), image digest (independent and feature-on-demand apps), config files, activation mode (`restart`, `reload`, `none`) and minimum OS version. Creating a release (`fleetctl release create <file>`) is refused with `not-pinned` when an image is named by tag rather than digest and with `unknown-device-type` for a type that does not exist.

A fleet has a name, one device type, a label selector, a release, an update mode (automatic or safe; a device may override it) and config values. A device belongs to at most one fleet. A device matched by two fleets' selectors is a member of neither, is shown with `fleet-conflict` naming both, and keeps its last desired state. A device of another type matched by a selector is not a member and is shown with `type-mismatch`. Assigning a release of another type to a fleet is refused with `type-mismatch`.

A device's desired state is its own override if it has one, else its fleet's release, else its type's default release. Config file contents may refer to the device's labels (`{{ .labels.region }}`); a reference to a label the device does not have leaves the previous desired state in force and shows the device with `render-error` naming the label.

### Flow: Delivering desired state and updating on demand

From the operator's change to the device starting to apply it.

When a device's desired state changes (a release assigned to its fleet, an override set), the fleet service sends that device a nudge; the QM agent fetches the desired state, compares it with its inventory and starts applying the difference within 10 s. A device that was offline reconciles when it reconnects, and every device also reconciles every 15 min without a nudge.

`fleetctl device update <did> --now` and `fleetctl fleet update <fleet> --now` send a nudge with a time-to-live, default 300 s, at most 86400 s. The command lists each device as `Acknowledged` or `Expired`; an expired nudge changes nothing, since the device reconciles on reconnect anyway. With `--force`, changes that need no restart or reboot skip safe-mode approval; changes that do still wait, and the command lists them as `AwaitingApproval`.

When an app's new revision needs a higher OS version than the booted one, the app waits in `Blocked`, reason `os-too-old`, and is applied after the OS update. Other app and OS changes in the same desired state proceed independently.

Failures: a desired state the device cannot parse is not applied and is reported as `Failed`, reason `invalid-desired-state`. A nudge for a DID the fleet service does not know is refused with `unknown-device`.

### Flow: Updating apps in QM

The QM agent brings each app in QM to the revision its desired state names. An app's revision is its image together with its config.

A change to an app's image or to any of its config files makes a new revision. A platform-bound app's image comes from the OS image and changes only with it; its config can change on its own. An independent app's image is pulled into QM's storage. The agent keeps the running revision and the one before it.

An image change always restarts the app. A config change is activated as its activation mode says: `restart` restarts the app; `reload` writes the files in place and tells the app to reload; `none` writes the files. `restart` is disruptive; `reload` and `none` are not.

After activation, the app must be running, and healthy where it defines a health check, within 120 s. Then its state is `Updated` and the inventory shows the new revision.

When the new revision is not healthy within 120 s, the agent returns to the previous revision and reports `RolledBack`, reason `health-check-failed`, with the failed revision. When the previous revision is not healthy either, a platform-bound or independent app returns to the image and config baked into the OS image and a feature-on-demand app is stopped; the app is reported `Failed`. A revision that failed is not tried again until the desired state changes.

Failures: an image that cannot be pulled (registry unreachable, digest not found) is retried 3 times with back-off, then reported `Failed`, reason `pull-failed`; the running revision is untouched.

An independent app that leaves the desired state is stopped, and its unit, config, image and data are deleted; it disappears from the inventory.

### Flow: Updating the OS image

The host agent stages, activates and, when needed, rolls back the bootc OS image, at the QM agent's request.

When the desired OS image digest differs from the booted one, the QM agent asks the host agent to stage it. The host agent checks that the image is named by digest and that its `device.type` label matches the booted image's, downloads and stages it, and reports `ReadyToActivate`. The booted image is untouched until activation.

Activation reboots into the staged image; a reboot is disruptive. After the reboot, the host agent checks within 300 s that QM is running, that the QM agent is connected to it, and that every platform-bound app is healthy. When all pass, the state is `Updated` and the previous image stays available as the rollback image.

When the new image fails to boot 3 times, the bootloader boots the previous image and the host agent reports `RolledBack`, reason `boot-failed`. When the post-boot check fails, the host agent rolls back and reboots, and reports `RolledBack`, reason `health-check-failed`, with the checks that failed. Neither depends on QM or on the cloud. A digest that was rolled back is not staged again until the desired state changes.

The host agent refuses, and stages nothing: an image of another device type (`type-mismatch`), an image named by tag (`not-pinned`). An image that cannot be downloaded is retried 3 times with back-off, then reported `Failed`, reason `pull-failed`.

Constraint: OS update and automatic rollback work on a QEMU device, started locally and through Jumpstarter.

### Flow: Update modes and approval

Whether a staged change is activated at once or waits for approval.

In automatic mode, a change is activated as soon as it is staged.

In safe mode, a non-disruptive change is activated at once. A disruptive change (an app restart, a reboot) waits in `AwaitingApproval` until both the operator and the device-state service approve it, in either order; it is activated within 10 s of the second approval.

The operator approves or denies a pending change with `fleetctl approval approve|deny <did> <change>`. The operator may be a person or an AI agent: the approval is accepted from any credential that carries `approvals:write`, and is recorded with it. A denied change stays staged, in state `Denied`, and is not activated until approved again or until the desired state changes. An approval holds until the device activates the change or the change leaves the desired state; it does not expire.

The device-state service (new, on the host, simulated) holds the device's signals as `name=value` pairs. It approves when `idle` is `true` and `battery` is above 50. It is checked when the change is staged and again whenever the device state changes. While a condition fails, the change waits with reason `device-state:<condition>`. The demo sets the state on the device with `device-state set idle=true battery=80 accessory=connected`.

Failures: while the device-state service is unreachable, a disruptive change waits with reason `device-state-unavailable`; it is never treated as approved.

### Flow: Features on demand

Apps the device does not have yet, installed when the operator, an entitlement or an in-device signal calls for them.

A release lists the features available to its device type. A feature reaches a device's desired state when the operator adds it to the fleet or the device, or when the device holds an entitlement for it (`fleetctl entitlement grant <did> <feature> [--until <date>]`, a simulated purchase). Installing and starting a feature is not disruptive.

A feature that the fleet marks `prestage` and that the device is entitled to is downloaded and installed but not started, and shown as `Staged`.

A feature may name an in-device signal (`accessory=connected`). When the signal turns on and the feature is staged, the QM agent starts it within 10 s, also without a cloud connection, and reports it on its next connection. When the feature is not staged, the QM agent asks the fleet service; with an entitlement the feature is added to the device's desired state and installed as usual, without one the request is refused and the feature is shown `NotEntitled`. When the signal turns off, the feature is stopped and stays `Staged`.

When an entitlement expires or the operator removes a feature, the feature is stopped, and its unit, config, image and data are deleted within one reconcile. Stopping a running feature is disruptive, so in safe mode its removal waits for both approvals; a feature that is only staged is removed at once.

### Flow: Running the cloud side locally and on OpenShift

How the operator brings up and keeps the cloud side running.

The cloud side is the fleet service, `fleetd` (new), and an MQTT broker. Locally, `make cloud-up` starts both on one machine with the fleet service's database in a local file; `fleetctl` reaches the fleet service at `http://localhost:8080`, and QEMU devices started with `make vm-up` reach both from inside the VM.

The first start of `fleetd` takes `--admin-email`, writes the admin token to a file with mode 0600, logs the file's path and exits without serving, as apikit's bootstrap does; the operator saves the token and deletes the file, and the next start serves. The admin token alone is enough to run the whole demo. A start that finds the token file still on disk exits non-zero naming the file.

On OpenShift, the operator runs `oc apply -k` on the repository's Kustomize manifests (new) for a namespace. The fleet service and the MQTT broker start and report ready within 120 s; `fleetctl` and MCP clients reach the fleet service through a TLS route, and devices reach the broker through a passthrough route over TLS. The images are built with `make images` and pushed to `ghcr.io/rhadp-examples`.

The fleet service's state (device types, fleets, releases, devices, enrollments, entitlements, the last inventory of each device, the audit log, users and their credentials, and the key that signs device certificates) survives a restart or redeployment. Losing it would orphan every enrolled device.

Constraint: every cloud component runs under OpenShift's default `restricted-v2` security context: an arbitrary non-root user, no added capabilities, no host access.

Failures: an image that cannot be pulled leaves its pod in `ImagePullBackOff` and the rest running; a component that fails its readiness probe gets no traffic from its route; applying the manifests again changes only what differs and keeps the fleet service's state. While the MQTT broker is unreachable, `GET /readyz` answers 503, the REST API keeps answering reads, and a change that needs a nudge is stored and delivered when the device next reconciles.

### REST API and fleetctl

Everything an operator, human or AI agent, does and sees.

Constraint: the fleet service is built on github.com/txsvc/apikit's server, and `fleetctl` on apikit's command tree and its conventions. Both are written in Go.

The REST API is the fleet service's only interface besides the MCP server. It is served under `/api/v1`, described by an OpenAPI 3.1 document in the repository that names every endpoint, and covers every action of this PRD: device types, fleets, releases, devices and their overrides, enrollments, approvals, entitlements, nudges and the audit log. Every `fleetctl` command is one call to it.

Callers identify themselves with one of apikit's bearer credentials. A person runs `fleetctl login --provider github` and acts with the API key it stores; an API key may do everything. Any GitHub user may log in, and the first to do so becomes the admin; a user an admin has blocked is refused with 403. An agent acts with a personal access token its owner creates (`fleetctl tokens create --name <n> --permissions <list>`), which may do only what its permissions say. The fleet service registers these permissions: `device_types`, `fleets`, `releases`, `devices`, `enrollments`, `approvals`, `entitlements`, each with `read` and `write`, and `audit:read`. A read needs the resource's `read`, a change its `write`; sending a nudge needs `devices:write`.

Every change records an audit entry: the time, the user, the credential's kind and id, the action, the resource and the request id. `fleetctl audit list [--since <time>] [--user <id>] [--resource <kind>/<name>]` prints them, newest first, at most 1000 per call. Reads are not recorded, and an entry is deleted 90 days after it was made.

`fleetctl` writes JSON and nothing else to stdout, and human-readable messages to stderr. It never prompts: a command that deletes (a device, a fleet, a device type) needs `--confirm` and is refused without it. It exits 0 on success, 1 when the fleet service refused or failed, and 2 for a mistake on the client side (a missing argument, a file it cannot read, no credential), and in both failing cases prints the error envelope with the `error_type` to stdout. `fleetctl <command> --help --json` prints the command's arguments, flags and subcommands as JSON. Credentials and the endpoint come from flags (`--endpoint-url`, `--api-key`), then `FLEETCTL_ENDPOINT_URL` and `FLEETCTL_API_KEY`, then `$HOME/.fleetctl/config.toml`.

A command that starts something a device finishes later (`device update --now`, `approval approve`, a release assignment) returns as soon as the fleet service has accepted it. With `--wait <seconds>`, at most 3600, it returns when every device it concerns has reached `Updated`, `RolledBack`, `Failed`, `Denied` or `AwaitingApproval`, printing each device's state; when the time runs out first it prints the states reached so far and exits 1 with `error_type` `timeout`.

Lists return at most 100 items by default and 1000 with `--limit`, with a cursor for the next page; `fleetctl device list` filters by `--fleet`, `--type`, `--label k=v` and `--state`.

Failures, each as the error envelope with its HTTP status and `error_type`: no credential or an unknown one, 401 `unauthenticated`; a personal access token without the permission, 403 `forbidden`; an unknown device, fleet, release or type, 404 with `unknown-device`, `unknown-fleet`, `unknown-release` or `unknown-device-type`; a request body that is not valid, 400 `invalid-request` naming the field; a refusal this PRD names elsewhere (`not-pinned`, `type-mismatch`, `did-in-use`), 409 with that name. When the fleet service is unreachable, `fleetctl` exits 2 with `error_type` `unreachable` after 30 s at most.

### MCP server

The same actions for AI agents that speak the Model Context Protocol.

The fleet service serves an MCP server at `/mcp` over streamable HTTP, on the same port as the REST API. A client authenticates with the same bearer credentials, and the same permissions apply.

There is one tool for every action of the REST API, named as the `fleetctl` command is, with underscores (`device_show`, `enrollment_approve`, `release_create`, `fleet_update`, `approval_approve`, `audit_list`). Each tool's input schema names every argument with its type and whether it is required; its result is the JSON the REST endpoint returns. A tool that changes something says so in its description and annotations, and a tool that deletes takes a required `confirm: true`. `tools/list` returns every tool, whatever the caller's permissions.

A tool that starts something a device finishes later takes an optional `wait_seconds`, at most 300, and behaves as `--wait` does.

Failures: a call without a credential or with an unknown one is refused with HTTP 401 before any tool runs. A tool the caller's token has no permission for returns a tool error whose content is the error envelope, `error_type` `forbidden`, and changes nothing; every other refusal of the REST API is returned the same way, with the same `error_type`. Arguments that do not match the tool's schema return a tool error `invalid-request` naming the argument.

### Constraint: The boundary between QM, the host and the cloud

Constraint: what may talk to what.

Constraint: OTA messages inside the device, between the host agent and the QM agent, are uProtocol messages over Zenoh on a local socket shared into QM. Messages between device and cloud go over MQTT. People and AI agents reach the fleet service over HTTPS only. The device agents are written in Rust.

Constraint: the QM agent is the only part of the device with a connection to the cloud. Its cloud connection and its connection to the host agent are separate, and nothing it receives from the cloud is passed to the host agent unchecked.

The host agent accepts requests only over the local socket shared with QM, accepts only its own operations (status, stage, activate, rollback), and checks digest pinning and device type itself, whatever the QM agent asked. Any other request is refused and changes nothing.

In the cloud, a device's certificate lets it publish and subscribe only under its own DID. A message a device sends under another DID is refused by the broker and logged.

## Design Decisions

1. **Which transport carries OTA messages inside the device?** uProtocol over Zenoh, on a local socket shared into QM. Why: The pattern recurring across Eclipse SDV projects; over Zenoh, uProtocol keeps all its message attributes.
2. **Which transport carries messages between device and cloud?** MQTT. Why: The person's decision; it also gives the Go fleet service a transport with a maintained Go client.
3. **How do people and AI agents reach the fleet service?** Over HTTPS only: the REST API, `fleetctl` on top of it, and the MCP server. Why: The person's decision.
4. **Is there a web interface?** No. Why: The person's decision; a REST API, a CLI and an MCP server serve people and agents alike.
5. **Which device kinds does this PRD cover?** QEMU devices only: no physical hardware and no simulated devices. Why: The person's decision; hardware comes later.
6. **Where do QEMU devices run?** Both started locally with a repository command and through Jumpstarter's QEMU exporter. Why: The person's decision; local for development and the demo, Jumpstarter for automated tests.
7. **Where do the device image and the demo app come from?** New, minimal ones built in this repository. Why: The person's decision; the repository is empty and depends on no other.
8. **What is the fleet service built on?** github.com/txsvc/apikit: its server, credentials and permissions, and its CLI concept for `fleetctl`. Why: The person's decision.
9. **How much may an AI agent do?** Everything a person may: full parity across REST, `fleetctl` and MCP, approvals included, each action recorded with the user and credential that made it. Why: The person's decision; agents are first-class users.
10. **How do callers identify themselves?** People with the API key from `fleetctl login`, agents with permission-scoped personal access tokens; one tenant, organizations unused. Why: The person's decision; an agent can be given less than its owner.
11. **Where does the cloud side run?** As one process on a developer machine and on OpenShift from Kustomize manifests. Why: The person's decision; local QEMU devices need a local fleet service.
12. **What is the CLI called?** `fleetctl`. Why: The person's decision; it matches the repository.
13. **In which languages are the parts written?** The fleet service and `fleetctl` in Go, the device agents in Rust. Why: apikit is Go; up-rust and the uProtocol transports are Rust.
14. **Custom fleet service or flightctl?** A custom fleet service whose data model follows flightctl's, so a later move to flightctl or Red Hat Edge Manager stays possible. Why: Keeps the protocol in our hands now without closing off the product story.
15. **How does a device get its identity?** Enrollment: the agent generates a key and requests a certificate with its DID; an operator approves. Why: Identity cannot be baked into an image every device of a type shares.
16. **Can a fleet mix device types?** No: one device type per fleet. Desired state is the device override, else the fleet's release, else the type's default; config is templated from device labels. Why: A fleet then targets exactly one release.
17. **Which kinds of app does QM run?** Platform-bound (baked into the OS image), independent (pulled) and feature-on-demand (installed when called for). Why: Keeps a tested baseline in the image while allowing app updates and new features without an OS update.
18. **What does safe mode gate?** Only disruptive changes (app restart, reboot); non-disruptive ones apply at once. Why: Realistic, and nothing that does not interrupt the device needs to wait.
19. **Who approves in safe mode?** Both the device-state service and the operator, in either order. Why: The operator releases, the device decides when it is safe; neither alone can reboot a device that is in use.
20. **May "update now" bypass approval?** Only with force, and only for changes that need no restart or reboot. Why: The cloud must never be able to reboot a device the device has not cleared.
21. **What happens when an app's new and previous revisions both fail?** Return to the image and config baked into the OS image; a feature-on-demand app, which has none, is stopped. Why: The baked revision is the tested baseline and is always on the device.
22. **What triggers a feature on demand?** The operator, an entitlement (a simulated purchase) or an in-device signal such as an accessory being connected; a signal activates a pre-staged feature locally and otherwise asks the cloud. Why: Shows both the commercial and the situational case, and works offline when pre-staged.
23. **What happens when the signal turns off?** The feature stops and stays installed. Why: It is needed again the next time the signal turns on.
24. **What happens when a feature is removed?** It is stopped, and its unit, config, image and data are deleted. Why: An expired entitlement leaves nothing behind.
25. **Who creates releases?** The operator, with `fleetctl release create <file>`. Why: Operators, human or agent, control what is released.
26. **Must images be signed in this PRD?** No: no image is signed or verified; the device relies on digest pinning and the device-type check. Why: Keeps the first version small.
27. **Where is the update mode set?** Per fleet, with a per-device override. Why: Fleets set the policy; a single device can differ.
28. **Where does a device's DID come from?** The host's machine id, which each QEMU device gets fresh on its own disk; no provisioning step. Why: Unique per instance without any flashing step; a reflash makes a new device.
29. **Are the timings right?** Inventory every 60 s and offline after 180 s; reconcile within 10 s of a nudge and every 15 min; nudge time-to-live 300 s by default, 86400 s at most; app health within 120 s; OS post-boot check within 300 s; 3 boot attempts; 3 download attempts. Why: Fast enough for a live demo.
30. **How long does an operator approval hold?** Until the device activates the change or its desired state changes; it does not expire on its own. Why: The device decides when; the operator's release of the change should not run out while the device is in use.
31. **Does removing a feature wait for approval in safe mode?** Yes: stopping a running feature is disruptive, so its removal waits for both approvals; a feature that is only staged is removed at once. Why: Stopping a running app is disruptive like any restart.
32. **How long is a device certificate valid, and is renewal in scope?** 365 days; renewal and revocation are out of scope. Why: Outlasts any demo; renewal adds nothing to the update story.
33. **What does "MQTT, or Zenoh over MQTT" mean between device and cloud?** uProtocol over MQTT 5: the QM agent uses up-transport-mqtt5, the fleet service an MQTT 5 client in Go, and both connect to a broker in the cloud (Mosquitto), where each device's certificate restricts it to topics under its own DID. No Zenoh router in the cloud and no Zenoh MQTT plugin. Why: The person's decision; one message format end to end, and the Go side needs only an MQTT client.
34. **How does a device that has no certificate yet send its enrollment request?** Over HTTPS, with a one-time enrollment token the command that starts the device obtained from the fleet service; a request without a valid token is refused, and operator approval still follows. The certificate the device then receives is what opens MQTT. Why: The person's decision; the broker admits only certified devices, and a token keeps strangers from filling the list of pending requests.
35. **How many QEMU devices must the demo run at once, and how many may `vm-up` start?** At least 2 for the demo, at most 8 per `vm-up`. Why: The person's decision; it fits a laptop.
36. **What are the device types and the demo content?** Generic: one device image whose type is a build parameter (`demo-a`, and `demo-b` for the type checks) and one workload in QM; no vehicle or automotive content, so that the architecture can be reused in other domains. Why: The person's decision.
37. **What is the demo app?** `ticker`, one small Rust program built here that logs a configured message and answers a health check, run under three names for the three app classes (`ticker`, `ticker-extra`, `ticker-ondemand`); the demo's signals are `idle`, `battery` and `accessory`. Why: The person's decision; the smallest generic workload that shows an image change, a config change and a failing health check.
38. **Which tool builds the device image?** `aib` (automotive-image-builder), run locally by `make image` inside its container, as github.com/rhadp-examples/autosd-example does; building with `caib` on the OpenShift cluster comes later. Why: The person's decision.
39. **What are the repository commands called?** `make image`, `make images`, `make vm-up`, `make vm-list`, `make vm-down`, `make cloud-up`; the fleet service binary is `fleetd`. Why: The person's decision; `make` needs nothing installed, and `fleetctl` stays a pure client of the API.
40. **Where is the MCP server reached?** At `/mcp` on the fleet service, over streamable HTTP, with the REST API's bearer credentials; no stdio server in `fleetctl`. Why: The person's decision; one place to authenticate and audit.
41. **Is there one MCP tool per action, or a few general ones?** One tool per action, named as the `fleetctl` command, every tool listed to every caller. Why: The person's decision; typed arguments per tool are what an agent can call without reading documentation; the list stays under 60 tools.
42. **Who may log in as a person?** Any GitHub user; whoever logs in is an operator with every permission, and the first becomes the admin. Why: The person's decision; acceptable for a demo service, and an admin can block a user.
43. **Do long-running commands wait?** Not by default; `--wait <seconds>` (at most 3600) and the tools' `wait_seconds` (at most 300) block until every device concerned reaches a resting state. Why: The person's decision; an agent should not have to write a polling loop, and an MCP call should not outlive a client's timeout.
44. **Is there an audit log, and how is it read?** Yes: every change is recorded with user, credential, action, resource and request id, and read with `fleetctl audit list`, the endpoint and the tool; reads are not recorded; entries are kept for 90 days. Why: The person's decision; with agents approving reboots, who did what must be answerable.
45. **Who builds and publishes the container images?** The person or agent running `make images`, to `ghcr.io/rhadp-examples`; no CI pipeline in this PRD. Why: The person's decision; the repository has no pipelines, and the demo does not need one.
46. **On which machines must the image build and local QEMU devices work?** Linux and macOS on Apple silicon, both required. Why: The person's decision; the adopted wrapper and launcher both handle macOS, which was read and not yet tried.
47. **How are AutoSD images built and run locally?** As github.com/rhadp-examples/autosd-example does: `aib` manifests, `bin/auto-image-builder.sh` under rootful Podman and `bin/air` for QEMU, both copied into this repository; the `make` targets keep the names of decision 39 and call them. Why: The person's decision; it is a working example of exactly this.
48. **How does one log in to a QEMU device?** As root with a fixed, documented password, on the serial console and over the forwarded SSH port, as the example's images do. Why: The demo and its tests need a way in, and the image is not for production.

## Sequencing

1. **fleet_api**: The fleet service on apikit with its credentials, permissions and audit log, `fleetctl` and its conventions, the fleet model (device types, fleets, releases, desired state), and the cloud side running locally and on OpenShift.
2. **mcp_server**: The MCP server over the same actions; every later part adds its tools with its commands. After: fleet_api.
3. **device_image**: The minimal AutoSD image, the demo app, the host and QM agents' skeleton with the boundary rules, and the QEMU commands. After: fleet_api.
4. **enrollment_inventory**: Enrollment, inventory, and delivering desired state with nudges over MQTT. After: device_image.
5. **qm_app_updates**: Image and config revisions, activation, health and rollback. After: enrollment_inventory.
6. **os_image_updates**: Staging, activation, post-boot check and rollback on QEMU. After: enrollment_inventory.
7. **safe_mode_approval**: The two modes, the device-state service and operator approval. After: qm_app_updates, os_image_updates.
8. **features_on_demand**: Entitlements, pre-staging, signal activation and removal. After: qm_app_updates, safe_mode_approval.

## Dependencies

- github.com/txsvc/apikit: the server, credentials, permissions and CLI command tree the fleet service and `fleetctl` are built on. Read at commit 8a6c265 (2026-10-15); it has no release tag.
- An MQTT 5 broker in the cloud: carries every message between devices and the fleet service, and enforces that a device uses only its own DID.
- An OpenShift cluster: hosts the fleet service with a persistent volume and the MQTT broker, reachable from devices over TLS through a passthrough route.
- The registry `ghcr.io/rhadp-examples`: holds the OS and app images the releases name.
- github.com/rhadp-examples/autosd-example, read at commit 77bc8fd (2026-08-06): the source of `bin/auto-image-builder.sh`, `bin/air` and the manifest layout; later changes to it are not picked up automatically.
- The container image `quay.io/centos-sig-automotive/automotive-image-builder:latest`: holds `aib` and osbuild; it is pulled by tag, so the builder's version is not fixed.
- Rootful Podman and QEMU on the developer machine, and Jumpstarter with a QEMU exporter: run the devices and the rollback tests.
- A GitHub OAuth app: needed for `fleetctl login`; without one, only the admin token and tokens made with it work.
- AutoSD's bootc, QM (`qmc`) and podman: the OS update, rollback and nested-container behaviour rests on them. Boot counting with automatic fallback on AutoSD bootc in QEMU is not yet confirmed and is the first risk to prove.

## Verified External API

### github.com/txsvc/apikit at commit 8a6c265

Read in `docs/generated/apikit.txt`, `docs/custom-cli.md`, `docs/cli.md` and `docs/authentication.md`. Server: `LoadConfig() (*Config, error)`, `NewServer(cfg *Config, checker HealthChecker) *Server`, `OpenDatabase(path string) (*DB, error)`, `(*Server).MountHandlers(database *DB, permissions ...Permission) error` with `Permission{Resource, Action string}` (both `^[a-z0-9_]+$`), `(*Server).APIGroup() *echo.Group`, `(*Server).Echo() *echo.Echo`, `(*Server).Start() error`, `Bootstrap(ctx context.Context, database *DB, opts BootstrapOptions) error`, `GetAuthInfo(c echo.Context) *AuthInfo`, `WriteAPIErrorWithType(c echo.Context, code int, message, errorType string) error`. CLI: `RootCommand() *cobra.Command`, `LoginCmd()`, `UserCmd()`, `KeysCmd()`, `TokensCmd()`, `OrgsCmd()`, `AdminCmd()`, `CLIClientFromCmd(cmd *cobra.Command) (*CLIClient, error)`, `(*CLIClient).DoRequest(ctx context.Context, method, path string, body any) (any, error)`, `CLIPrintResult(cmd *cobra.Command, v any) error`, `CLIHandleError(cmd *cobra.Command, err error) error`, `NewCLIError(code int, message string) *CLIError`, `CLIExitCode(err error) int`. The CLI's config directory and environment prefix come from the build-time variable `internal/cli.TokenPrefix`. Not read: how a handler checks a permission from outside the module (`RequirePermission` is in `internal/auth`), whether the CLI's error envelope carries `error_type`, and whether an admin can create a user's API key without an OAuth login.

Status: **verified**

### github.com/modelcontextprotocol/go-sdk v1.9.1

The version is the latest on the Go module proxy (2026-12-07). Assumed: a server with typed tools, served over streamable HTTP as an `http.Handler` that can be mounted on Echo, with access to the request's `Authorization` header. Signatures not read.

Status: **unverified**

### up-transport-mqtt5 0.4.0

The version is the latest on crates.io (2025-11-13). Assumed: a `UTransport` implementation over MQTT 5 with TLS client certificates, compatible with the up-rust version up-transport-zenoh uses. Signatures and its up-rust requirement not read.

Status: **unverified**

### github.com/eclipse/paho.golang v0.24.0

The version is the latest on the Go module proxy (2026-10-28). Assumed: an MQTT 5 client with user properties, which uProtocol's MQTT 5 mapping needs. Signatures not read.

Status: **unverified**

### uProtocol in Go

A Go library that builds and reads uProtocol messages was looked for as `github.com/eclipse-uprotocol/up-go` and not found. Assumed otherwise: the fleet service writes and reads the MQTT 5 mapping of uProtocol itself.

Status: **NOT FOUND**

### up-transport-zenoh 0.9.1

`UPTransportZenoh::builder<U: Into<String>>(local_authority: U) -> Result<UPTransportZenohBuilder<InitialBuilderState>, UStatus>`, refusing an empty or `*` authority (the DID is the authority); then `with_config`, `with_config_path` or `with_session`, and `build()`; `impl UTransport for UPTransportZenoh`. Depends on up-rust ^0.9 and zenoh ^1.9.0. Read in the crate source, `src/lib.rs` and `src/utransport.rs`, for the earlier version of this PRD.

Status: **verified**

### zenoh 1.10.2

The default features include `transport_unixsock-stream` (crates.io feature list), which the socket shared into QM uses. Read for the earlier version of this PRD.

Status: **verified**

### up-rust 0.9.0

UUri, UMessage, UAttributes (time-to-live, priority), RPC client and server. Signatures not read.

Status: **unverified**

### bootc CLI on AutoSD

`bootc status --json` (booted, staged, rollback), `bootc switch` / `bootc upgrade` (stage without applying), `bootc rollback`. Not checked against the bootc version AutoSD ships.

Status: **unverified**

### Boot counting and automatic fallback on AutoSD bootc

Assumed: greenboot or bootloader boot counting falls back to the previous deployment after 3 failed boots in QEMU. Not found in anything read; to be proven first.

Status: **NOT FOUND**

### Podman quadlet `Notify=healthy` and health checks inside QM

Assumed to work in QM's nested podman. Not checked.

Status: **unverified**

### autosd-example at commit 77bc8fd: `auto-image-builder.sh`, `air` and aib manifests

Read in its `Makefile`, `README.md`, `bin/auto-image-builder.sh`, `bin/air` and `manifests/examples/qm-container.aib.yml`. The build call is `./bin/auto-image-builder.sh -d build --target qemu <manifest.aib.yml> <image.qcow2>`; the wrapper runs `podman run --privileged` on `quay.io/centos-sig-automotive/automotive-image-builder:latest`, mounts the current directory as `/host`, refuses to run inside a container, and on macOS or in a Podman machine uses `/root/aib-work` as its build directory. Manifest keys read: `name`, `content.rpms`, `content.repos`, `content.container_images` (`source`, `tag`, `name`), `content.add_files` (`path`, `source_path`), the same under `qm.content`, and `auth.root_password`. `air <image>` takes `--nographics`, `--memory` (default 2G), `--ssh-port`, `--port-forward`, `--snapshot`, `--serial-socket`, `--sharedir`, `--arch`, `--noaccel` and `--watchdog`, and chooses among the accelerators `qemu -accel help` lists (kvm, hvf, tcg).

Status: **verified**

### What the example does not show

Assumed: the image `aib` builds for `--target qemu` is a bootc system that `bootc switch` can update from a container image in a registry, `aib` can also produce that container image and set a label on it, and a guest started by `air` reaches a fleet service and an MQTT broker on the machine that runs it. The example builds only a disk image and never updates one. Neither the build nor `air` was run, on Linux or on macOS.

Status: **unverified**

### MQTT over a passthrough route

Assumed: a device's MQTT connection over TLS, with its client certificate, passes through an OpenShift passthrough route by SNI. Not tried.

Status: **unverified**

## Glossary

- **host**: The AutoSD system outside QM, the safety partition; runs the host agent and the device-state service.
- **QM partition**: The quality-managed partition: a container with its own systemd and podman, in which the apps run as nested containers.
- **QEMU device**: New. An AutoSD image built in this repository, booted in QEMU, locally or through Jumpstarter; the only kind of device in this PRD.
- **host agent**: New. The OTA agent on the host: reports and changes the OS image (bootc) and reports QM's state, at the QM agent's request only.
- **QM agent**: New. The OTA agent in QM: the device's only connection to the cloud; enrolls, reports inventory, and updates the apps in QM.
- **fleet service**: New. The cloud service, `fleetd`, that holds device types, fleets, releases, entitlements and each device's last inventory, sends nudges, and serves the REST API and the MCP server.
- **operator**: Whoever acts on the fleet service through the REST API, `fleetctl` or the MCP server: a person or an AI agent.
- **AI agent**: A program driven by a language model that acts as an operator, with a personal access token. Not to be confused with the host agent and the QM agent, which are the device's OTA software.
- **personal access token (PAT)**: apikit's credential that carries a list of `resource:action` permissions and may do nothing else.
- **device-state service**: New. A simulated service on the host that holds the device's signals (in the demo `idle`, `battery` and `accessory`) and approves disruptive changes.
- **app revision**: An app's image together with its config files; a change to either is a new revision.
- **platform-bound app**: An app whose image is baked into the OS image and changes only with it.
- **independent app**: An app whose image is pulled into QM's storage and updated without an OS update.
- **feature on demand**: An app the device gets only when the operator, an entitlement or an in-device signal calls for it.
- **baked image**: The image and config of an app as built into the OS image; the fallback when an app's newer revisions fail.
- **release**: An immutable set of an OS image digest and app revisions for one device type.
- **desired state**: What a device should run: its override, else its fleet's release, else its type's default release, with config templated from its labels.
- **disruptive change**: A change that restarts an app or reboots the device; in safe mode it waits for approval.
- **nudge**: A message from the fleet service telling a device to reconcile now; it carries a time-to-live and holds no state, so losing one loses nothing.
- **DID**: The device's unique identity, the host's machine id: the common name of its certificate and the authority of its uProtocol addresses.
