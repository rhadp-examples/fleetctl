---
spec_id: "07"
spec_name: "device_components"
title: "Build the programs that run on a device and keep the host agent behind its boundary"
status: "active"
created_at: "2026-12-11T16:39:48Z"
intent_hash: "b5d31c78af6a4050f89f87959b31037cfbaeaaeed18aeae91481bb1a1639880e"
contract_hash:
  requirements.json: "364eca4ab2016ace2d8c5f7531dc578b4fa2772d751468ddcffeb7325f7c93a9"
  tasks.json: "09954e77ce96c6af6d842e02e20fbea5370ffcdd01b3bfd80d6abbf3df7ddfb4"
schema_version: 3
source: ".specs/prd/02-device-ota.md"
---

# Build the programs that run on a device and keep the host agent behind its boundary

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Give the repository the programs a device runs, written in Rust and held to the same quality command as the Go code: the demo workload `ticker`, the device-state service that holds the device's signals, and the first version of the host agent and the QM agent, which talk to each other in uProtocol messages over Zenoh on one local socket. The host agent answers a fixed list of operations over that socket and nothing else, so that everything later packages add to the device is built on a boundary that already holds.

## Goals

- `make check` runs the formatting check, the linter and the tests of the Rust code as it runs those of the Go code, and exits non-zero when any of them fails; `make build` builds the device programs beside `fleetd` and `fleetctl`.
- `ticker` started with a TOML config logs its message at the configured interval and answers its health check; a config it cannot use stops it before it logs anything.
- `device-state set safe-to-update=true accessory=connected` stores both signals in the device-state service, and `device-state get` prints them.
- The QM agent, started against a running host agent, logs the device's DID, its architecture and its signals within 5 s, having reached the host agent over the shared socket alone.
- A request to the host agent for anything but read status, stage, activate, roll back and read signals is refused and changes nothing.
- Nothing in the device programs names a vehicle or an automotive concept: signals are `name=value` data, and `ticker` stands for any workload.

## Non-goals

This package is the first of the packages that together implement `.specs/prd/02-device-ota.md`, implemented in the order of their numbers. What the later ones hold is not in this one:

- **device_image**: the `aib` manifest of the AutoSD image with its QM partition, the quadlet units and the socket directory shared into QM, `bin/auto-image-builder.sh` and `bin/air`, `make image`, `make device-images` (the PRD's `make images`, renamed because `make images` builds the fleet service's image), `make vm-up`, `make vm-list` and `make vm-down`, and the `device.type` label. Until then the programs of this package run where they are built, started by hand or by a test.
- **device_link**: the MQTT broker, the device's enrollment and its connection to the fleet service, inventory, the device type and the OS image references in the host agent's status, delivering desired state and "update now".
- **qm_app_updates**: app revisions, activation (`ticker` reloading its config among it), health and rollback of apps.
- **os_image_updates**: what stage, activate and roll back do. Here the host agent accepts the three operations and answers that they are not implemented.
- **safe_mode_approval**: update modes, the meaning of `safe-to-update`, the host agent telling the QM agent that a signal changed, operator approval and `--force`.
- **features_on_demand**: features, entitlements and signals that start them.
- **certificate_renewal**: renewing device certificates and replacing the CA.

The non-goals of the PRD as a whole that touch this package:

- Changing anything on the host other than its OS image. The host agent of this package changes nothing at all.
- Simulated devices as a product: the agents' logic against a faked host and QM. The tests of this package start the real programs on the machine that runs them.
- Rules on the device that derive `safe-to-update` from other signals. Signals are set by hand with `device-state set`.
- SOME/IP and BlueChi.
- Domain-specific content: vehicle signals, automotive apps.
- Keeping signals across a restart of the device-state service.
- Running or testing the programs inside an AutoSD image or QEMU; that comes with device_image.

## Background

- The repository holds the fleet service `fleetd` and the CLI `fleetctl`, both in Go, built by `make build` and checked by `make check` (`gofmt -l .`, `go vet ./...`, `go test ./... -count=1`). It holds no Rust code: no `Cargo.toml`, no `crates/`.
- `AGENTS.md` settles the layout: the Rust components are one Cargo workspace with its `Cargo.toml` at the root and one crate per directory under `crates/`; `cargo build` at the root builds all of them and needs no Go; `make check` is the one quality command and each of the Makefile's targets that builds, tests or lints covers both languages.
- QM is a container with its own systemd and podman; the apps in it are nested containers. A host service and a QM service can share a socket directory mounted into QM. In this package the two agents are ordinary processes that share a socket path on one machine.
- The fleet service takes a DID to be 32 lowercase hexadecimal characters (`internal/enrollment/requests.go`), which is the form of `/etc/machine-id`.
- `fleetctl` exits 2 for a mistake in how it was called and 1 for a refusal or failure; the device programs follow the same split.

## Requirements

### The Rust workspace under the one quality command

Constraint: the device programs are written in Rust, as everything that runs on a device is; C or C++ is the fallback only where Rust cannot do the job. `make check`, the repository's one quality command, covers the Rust code as it covers the Go code: formatting check, linter and tests.

The repository gains a Cargo workspace at its root with one crate per directory under `crates/`. `make check` runs `cargo fmt --all --check`, `cargo clippy --workspace --all-targets -- -D warnings` and `cargo test --workspace` after the Go checks, and fails when any of them fails. `make build` also builds the workspace in release mode, leaving `ticker`, `device-state`, `host-agent` and `qm-agent` under `target/release/`.

### The demo workload `ticker`

The demo apps are one small program built in this repository, `ticker` (new): it reads a TOML config at start, logs its message at the configured interval, and answers a health check. It runs under three names, one per app class, and stands for any workload in QM.

`ticker --config <path>` (default `/etc/ticker/config.toml`) reads `message` (required), `name` (default `ticker`), `interval_seconds` (1 to 3600, default 10) and `health_listen` (default `127.0.0.1:8080`). It writes the line `<name>: <message>` to stdout at start and then once per interval, and answers `GET /healthz` on `health_listen` with 200. `ticker health --config <path>` is the health check a container runs: it exits 0 when the `ticker` of that config answers within 2 s, else 1.

Failures: a config file that is missing, is not TOML, has an unknown key, has no `message` or an empty one, or an `interval_seconds` outside 1 to 3600 makes `ticker` exit 2 naming the file and the key, with nothing on stdout. A `health_listen` address that cannot be bound makes it exit 1 naming the address. On SIGTERM or SIGINT it exits 0 within 2 s.

### The device-state service

The device-state service (new, on the host) holds the device's signals as `name=value` pairs. The demo sets signals on the device with `device-state set safe-to-update=true accessory=connected`. A signal has no meaning to the service: `safe-to-update` is the one name the PRD defines, and what it means is said where it is used.

`device-state serve` holds the signals in memory and answers on a Unix socket (`--socket`, else `$DEVICE_STATE_SOCKET`, else `/run/device-state/device-state.sock`). `device-state set <name>=<value>...` stores every pair it is given, replacing a value the name already had, and `device-state get` prints every signal; both print `{"signals": {...}}` with the names in order. A name is a lowercase letter followed by up to 63 lowercase letters, digits and hyphens; a value is 1 to 256 characters with no control character. The service holds at most 256 signals.

Failures: `set` with no pair, or with an argument that is not a valid `name=value`, exits 2 and stores nothing of that call. A `set` that would bring the service above 256 signals is refused as a whole with exit 1, `too-many-signals`. `set` and `get` exit 1 with `device-state service unreachable at <socket>` when no service answers on the socket within 2 s. A service that is started again starts with no signals. `serve` on a socket a running service holds exits 1 and leaves that service running.

### The host agent and its boundary

Constraint: messages between the host agent and the QM agent are uProtocol messages over Zenoh, on a local socket shared into QM.

The host agent accepts requests only over the local socket shared with QM, and accepts only these operations: read status, stage, activate, roll back, read signals. Any other request is refused and changes nothing. It changes nothing on the host but the OS image.

`host-agent` listens on the shared socket (`--socket`, else `$HOSTLINK_SOCKET`, else `/run/hostlink/hostlink.sock`) and on nothing else: no network address, no scouting, no outgoing Zenoh connection. In this package:

- read status answers the device's DID, which is the host's machine id (`--machine-id-file`, default `/etc/machine-id`), and its architecture (`aarch64` or `x86_64`);
- read signals answers every signal the device-state service holds;
- stage, activate and roll back are accepted as operations and answered `UNIMPLEMENTED`, `not-implemented`, changing nothing;
- a request for any other operation is answered `PERMISSION_DENIED`, `operation-not-allowed`, and logged.

Failures: when the device-state service does not answer the host agent within 2 s, read signals is answered `UNAVAILABLE`, `device-state-unavailable`, and the other operations keep working. A machine-id file that is missing or does not hold 32 lowercase hexadecimal characters makes the host agent exit 1 naming the file, before it listens. On SIGTERM or SIGINT it exits 0 within 2 s.

### The QM agent's first version

The QM agent is the OTA agent in QM. In this package it does one thing: it proves the link. `qm-agent` connects to the shared socket (`--socket`, else `$HOSTLINK_SOCKET`, else `/run/hostlink/hostlink.sock`), listens on nothing and connects to nothing else, asks the host agent for its status and its signals, and logs both within 5 s of its start.

Failures: when the host agent does not answer within 5 s, the QM agent logs `host-agent-unreachable`, keeps running and asks again every 10 s. On SIGTERM or SIGINT it exits 0 within 2 s.

## Design Decisions

Decisions of the PRD that shape this package, by their numbers there:

1. **Which transport carries messages inside the device?** uProtocol over Zenoh, on a local socket shared into QM. Why: The person's decision; the pattern recurring across Eclipse SDV projects.
7. **What is the demo content?** Generic: one workload, `ticker`, under three names for the three app classes; no vehicle or automotive content. Why: The person's decision; the architecture is to be reusable in other domains.
12. **What may the host agent do?** Read status, stage, activate, roll back, read signals; it changes nothing on the host but the OS image. Why: The person's decision to keep the host untouched.
14. **How does the device approve a disruptive change?** With one signal, `safe-to-update`; no conditions over other signals. Why: The person's decision; it gives no other signal a built-in meaning.

Decisions of this run:

32. **Is device_image one package?** No, two: this one holds the programs, the next one the image, the image commands and the `vm-` commands. Why: The person's decision; together they are at the limit of one package, and the programs can be built and tested on a developer machine without an image.
33. **What is the command that pushes the device's images called?** `make device-images`, not `make images` as decision 9 of the PRD says. Why: The person's decision; `make images` already builds the fleet service's image and the OpenShift checks rely on its output. It belongs to the next package and is recorded here because this run settled it.
34. **How does `ticker` answer a health check?** It serves `GET /healthz` on `health_listen`, and `ticker health` asks it and turns the answer into an exit code. Why: A container's health check is a command run in the container; the image then needs no other tool.
35. **Where does `ticker` get its name?** From `name` in its config, `ticker` unless set; every line it logs starts with it. Why: The three demo apps are one program and must be told apart in a log.
36. **Are signals kept across a restart of the device-state service?** No, they are held in memory. Why: A signal nobody has set since the start is unset, and an unset `safe-to-update` is never an approval; a value from before a reboot would be a claim nobody made.
37. **What is a valid signal?** A name of a lowercase letter and up to 63 lowercase letters, digits and hyphens, a value of 1 to 256 characters without control characters, at most 256 signals. Why: Both PRD examples fit, the pairs are safe as arguments and in JSON, and the service's memory is bounded.
38. **How do `device-state set`, `get` and the host agent reach the service?** Over a Unix socket on the host, each request one line of JSON answered by one line of JSON. Why: The service is on the host only and has two local clients; uProtocol is for the link between host and QM.
39. **Which names do the two agents have on the local link?** The host agent is the uProtocol authority `host`, entity 1, version 1; the QM agent is the authority `qm`, entity 2, version 1. The operations are the host agent's resources 1 read status, 2 stage, 3 activate, 4 roll back, 5 read signals; requests and answers carry JSON. The DID is not the authority here. Why: The QM agent learns the DID over this link, so it cannot need it to open the link; the DID names the device towards the cloud, which device_link adds.
40. **What do stage, activate and roll back answer before os_image_updates exists?** `UNIMPLEMENTED`, which is different from the refusal of an operation that is not on the list. Why: The list of allowed operations is complete from the first version, and a caller can tell "not yet" from "never".
41. **What does read status hold in this package?** The DID and the architecture. Why: They are what the host alone knows and enrollment needs; the device type and the OS image references need the image and come with the packages that use them.
42. **How do the device programs log, and with which exit codes?** `ticker` writes its message lines to stdout; the agents and the device-state service write one JSON object per line to stderr, with `level`, `event` and the event's fields. Exit 2 is a mistake in how the program was called or configured, exit 1 a failure. Why: The lines are read by tests and by the journal; the exit codes follow `fleetctl`.
43. **How often does the QM agent ask again when the host agent is silent?** Every 10 s, after waiting 5 s for an answer. Why: 5 s is the PRD's limit for the host agent's answer; a fixed pause is enough on a local socket.
44. **Where are the checks that need an image?** Nowhere in this package: every check runs the programs on the machine `make check` runs on. Why: The image and QEMU come with the next package.
45. **How does `speca` run a Rust test as evidence?** Through `go run ./internal/evidencetests {tests}`, the package's `evidence_tests` command, which task 1 adds: an identifier that starts with `cargo:` is `cargo:<crate>:<target>:<test>`, the target being `lib`, `bin` or the name of a file under the crate's `tests/`, and is run with `cargo test`; any other identifier is a Go test, `<package>:<Test>[/<subtest>]`, run with `go test`. It prints one JSON line per test with its status. Why: Without such a command the format's tools can run Go tests only, and nearly every test of this package is a Rust test. Added when the package was repaired in place before its first task, by the person's decision.

## Dependencies

- The package `01_fleet_service_core`: `make check`, `make build` and the Makefile this package extends.
- A Rust toolchain with `cargo`, `rustfmt` and `clippy` on the machine that runs `make check`, at least Rust 1.88, which `up-transport-zenoh` 0.9.1 requires.
- The crates `up-rust` 0.9.0, `up-transport-zenoh` 0.9.1 and `zenoh` 1.10.2 from crates.io.

## Verified External API

### up-transport-zenoh 0.9.1

Read in the crate source (`src/lib.rs`, `examples/rpc_server.rs`, `examples/l2_rpc_client.rs`, `examples/common/mod.rs`, `Cargo.toml`). `UPTransportZenoh::builder<U: Into<String>>(local_authority: U) -> Result<UPTransportZenohBuilder<InitialBuilderState>, UStatus>` refuses an empty or `*` authority; `with_config(self, config: zenoh_config::Config)` then `build().await -> Result<UPTransportZenoh, UStatus>`; `up_transport_zenoh::zenoh_config` is `zenoh::config`. The examples set `mode`, `listen/endpoints`, `connect/endpoints` and `scouting/multicast/enabled` with `Config::insert_json5`. It depends on `up-rust` 0.9 with `default-features = false` and on `zenoh` 1.9.0 or later, and requires Rust 1.88.

Status: **verified**

### up-rust 0.9.0

Read in the crate source (`src/communication/rpc.rs`, `src/communication/in_memory_rpc_client.rs`, `src/communication/in_memory_rpc_server.rs`, `src/communication.rs`, `src/utransport.rs`, `src/uri.rs`, `src/ustatus.rs`). `RpcClient::invoke_method(&self, method: UUri, call_options: CallOptions, payload: Option<UPayload>) -> Result<Option<UPayload>, ServiceInvocationError>`; `RequestHandler::handle_request(&self, resource_id: u16, message_attributes: &UAttributes, request_payload: Option<UPayload>) -> Result<Option<UPayload>, ServiceInvocationError>`; `RpcServer::register_endpoint(&self, origin_filter: Option<&UUri>, resource_id: u16, request_handler: Arc<dyn RequestHandler>) -> Result<(), RegistrationError>`; `InMemoryRpcServer::new(transport, uri_provider)`, `InMemoryRpcClient::new(transport, uri_provider).await`; `CallOptions::for_rpc_request(ttl: u32, message_id: Option<UUID>, token: Option<String>, priority: Option<UPriority>)`; `StaticUriProvider::new(authority, entity_id: u32, major_version: u8)`; `UUri::try_from_parts(authority: &str, entity_id: u32, entity_version: u8, resource_id: u16)`. `ServiceInvocationError` has `PermissionDenied`, `Unavailable`, `Unimplemented` and `DeadlineExceeded`, mapped to and from `UCode`. These types are behind the feature `communication`. `InMemoryRpcServer` registers one listener per resource id, so a request for a resource nobody registered gets no answer from it: refusing every other operation needs a listener of the host agent's own.

Status: **verified**

### zenoh 1.10.2

The default features include `transport_unixsock-stream` (crates.io feature list, read for the PRD). The default configuration of `up-transport-zenoh` lists `unixsock-stream` among the link protocols and has `scouting/gossip/enabled`. The endpoint form `unixsock-stream/<path>` and that a session with scouting off and one such endpoint opens no other socket were not tried.

Status: **unverified**

## Glossary

- **host**: The AutoSD system outside QM, the safety partition; runs the host agent and the device-state service.
- **QM partition**: The quality-managed partition: a container with its own systemd and podman, in which the apps run as nested containers.
- **host agent**: New. The OTA agent on the host. In this package it answers read status and read signals, accepts stage, activate and roll back without doing them, and refuses everything else.
- **QM agent**: New. The OTA agent in QM. In this package it reads the host agent's status and signals and logs them.
- **device-state service**: New. A service on the host that holds the device's signals as `name=value` pairs, among them `safe-to-update`.
- **signal**: A named value on the device that something there sets.
- **shared socket**: The Unix socket the host agent listens on and the QM agent connects to; in the image its directory is mounted into QM.
- **DID**: The device's id, the host's machine id: 32 lowercase hexadecimal characters.
- **ticker**: New. The demo workload: logs a message at an interval and answers a health check.
