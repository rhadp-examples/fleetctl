---
spec_id: "04"
spec_name: "enrollment"
title: "Enroll devices with one-time tokens and operator approval"
status: "draft"
created_at: "2026-12-11T08:56:47Z"
intent_hash: null
schema_version: 3
source: ".specs/prd/01-fleet-service.md"
---

# Enroll devices with one-time tokens and operator approval

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Let a device join the fleet only when two things hold: it presents a one-time token an operator issued, and an operator, a person or an AI agent, approved it. An approved device gets a certificate under the fleet service's certificate authority whose common name is its DID, and from then on is a device of the fleet with a type, labels and a desired state. This is the fleet service's side; what the device does is in `02-device-ota.md`.

## Goals

- An operator issues enrollment tokens with `fleetctl enrollment token create`; each is shown once and admits one enrollment request.
- A device that presents a valid token is listed as `Pending` within 10 s, and a request without a valid token appears nowhere.
- Once an operator approves, the device's next signed request for the outcome answers `Approved` with a certificate valid for 365 days whose common name is the device's DID, and `fleetctl device list` shows the device as `Enrolled` with its type and labels.
- A denied request stays `Rejected` with its reason until an operator reopens it, with no new token.
- The device's endpoints take no operator credential, and the outcome is answered only to the holder of the key the request carried.

## Non-goals

This package is one of six that together implement `.specs/prd/01-fleet-service.md`, implemented in the order of their numbers. What the other five hold is not in this one:

- The fleet service `fleetd` on apikit run locally with `make cloud-up`, its CA and TLS proxy, `fleetctl` with its conventions, `ca show`, callers and permissions, the audit log, and `make check`: the package `01_fleet_service_core`.
- Device types and releases with their endpoints and commands, list paging, and the error set for fleet resources: the package `02_fleet_catalog`.
- Fleets, devices, labels, overrides, desired state and `--wait`: the package `03_fleets_and_devices`.
- The MCP server at `/mcp` with one tool per action: the package `05_mcp_server`.
- The Kustomize manifests, the bootstrap Job, cert-manager's CA and certificates, the edge route, `make images`, and device certificates signed by cert-manager: the package `06_fleet_service_openshift`.
- Signing device certificates through cert-manager: `06_fleet_service_openshift`. This package signs with the CA key the fleet service is given and offers the signer as a setting with one value, `local`.
- The MQTT broker's address in the outcome, renewing a certificate and replacing the CA: `02-device-ota.md`.
- What the device does: generating its key, sending the request, asking again. `02-device-ota.md`.

The non-goals of the PRD as a whole hold for every package:

- Everything on the device and between device and fleet service after enrollment: the device image, the agents, the MQTT broker, inventory, delivering desired state, updates, approvals and features. They are `.specs/prd/02-device-ota.md`, which adds its own endpoints, commands and tools under the rules of this PRD.
- Device metrics. They are `.specs/prd/03-device-metrics.md`.
- A web interface of any kind: no dashboard, no login page other than the identity provider's own during `fleetctl login`.
- Multi-tenancy. apikit's organizations exist in the fleet service but no fleet resource belongs to one; every caller sees the one fleet.
- Roles for people. Every user who logs in may do everything; only personal access tokens are scoped.
- Staged rollouts (canary batches, success thresholds, disruption budgets). A release assigned to a fleet is the desired state of every member. A later PRD.
- Revoking one certificate. Deleting a device refuses its DID (in `02-device-ota.md`), which is not certificate revocation.
- Renewing a device's certificate and what happens while the CA is replaced. They need the device's connection and are in `02-device-ota.md`; this PRD says who signs and which CAs are trusted.
- Replacing the CA of a local fleet service, and an operator starting a CA replacement. Locally the CA is valid for 10 years and is not replaced; on OpenShift cert-manager replaces it on its schedule.
- Compatibility with the flightctl API. The data model follows flightctl's (device spec and status, fleets, templates) so a later move is possible, but no flightctl client or server is used.
- Domain-specific content: vehicle signals, automotive apps, a vehicle data model.
- CI pipelines that build and publish the fleet service's image. It is built and pushed with the repository's own commands.

## Background

- This repository holds `README.md`, `LICENSE` and `AGENTS.md` and no code. Everything this PRD names in the repository is new.
- github.com/txsvc/apikit is a Go toolkit for authenticated JSON APIs, used here as a library. Its server (Echo, SQLite through a pure-Go driver, `config.toml`) brings health probes (`/healthz`, `/readyz`, `/version`), a JSON error envelope (`{"error": {"code": N, "message": "...", "error_type": "..."}}`), ETags, users and organizations, and three bearer credentials: an admin token made at first boot, API keys issued at OAuth login (GitHub), and personal access tokens (PATs) that carry `resource:action` permissions and are never admin. A project mounts its own routes on the server's API group (default `/api/v1`) and registers its own permissions.
- apikit's first start is an offline step: given `--admin-email` it writes the admin token to a file `admin_token` in its configuration directory and exits without serving, and a later start refuses to serve while that file exists. Its users are created by an OAuth login, by an admin naming a provider and the user's id at that provider, or by an admin naming neither: that is a local user, which has no API key and acts only through personal access tokens an admin creates for it.
- apikit's CLI is a command tree a project embeds and extends (`akc` is its own client). Its conventions are what makes it usable by agents: JSON only on stdout, human-readable messages on stderr, errors as the same JSON envelope, exit code 0 for success, 1 for an error from the API and 2 for an error on the client side, `--json` on help for discovery, no interactive prompt (a destructive command needs `--confirm`), and credentials from flags, then environment variables, then `$HOME/.<prefix>/config.toml`.
- flightctl's device spec and status, fleets with label selectors and templates are the model for the fleet service's resources.

## Requirements

### Flow: Enrolling a device

A device joins the fleet service only with a token an operator issued and after an operator approved it. This is the fleet service's side; what the device does is in `02-device-ota.md`.

An operator makes enrollment tokens with `fleetctl enrollment token create [--count <n>] [--ttl <duration>]`, at most 100 per call, valid for 24 h by default and 7 days at most. A token is shown once and admits one enrollment request.

A device sends its enrollment request over HTTPS to an endpoint that takes no operator credential: its token, its DID (32 hexadecimal characters), its device type, its architecture and its public key. A request with a valid token uses the token up, and appears in `fleetctl enrollment list` as `Pending` within 10 s. The device then asks for the outcome on a second endpoint, which answers only a request signed with the key the enrollment request carried.

When an operator approves (`fleetctl enrollment approve <did> [--label k=v ...]`), the fleet service has a client certificate issued under its CA, valid for 365 days, whose common name is the DID: signed by itself locally, by cert-manager on OpenShift. The device's next request for the outcome answers `Approved` with the certificate. The device is then listed by `fleetctl device list` with its type and labels, in state `Enrolled`, and its desired state is worked out.

When an operator denies (`fleetctl enrollment deny <did> --reason <text>`), the outcome is `Rejected` with the reason, and stays so. `fleetctl enrollment reopen <did>` puts a rejected request back to `Pending`, with no new token.

Failures: a request without a token, or with one that is unknown, expired, revoked or used, is refused with 401 `invalid-enrollment-token` and appears nowhere. A request whose DID is already pending or enrolled under another key is refused with 409 `did-in-use`. A DID that is not 32 hexadecimal characters is refused with 400 `invalid-request`. A request for the outcome that is not signed with the request's key is refused with 401 `unauthenticated`. Approving a request whose device type the fleet service does not know is refused with 404 `unknown-device-type`, and the request stays `Pending`. On OpenShift, when cert-manager has not issued the certificate within 30 s, approving is refused with 503 `unavailable` and the request stays `Pending`. Approving, denying or reopening a DID with no request in the state that action needs is refused with 409 `wrong-state` naming the state it is in. More than 1000 requests `Pending` at once: the next is refused with 429 `too-many-pending`.

### REST API and fleetctl

Everything an operator, human or AI agent, does and sees.

Constraint: the fleet service is built on github.com/txsvc/apikit's server, and `fleetctl` on apikit's command tree and its conventions. Both are written in Go, as every cloud and offboard component of this repository is, in the Go module `github.com/txsvc/fleetctl`. The repository's one quality command is `make check` (new: no `Makefile` exists yet); it runs the formatting check, the linter and the tests of the Go code, and the first part creates it.

The REST API is the fleet service's only operator interface besides the MCP server. It is served under `/api/v1` and described by an OpenAPI 3.1 document in the repository that names every endpoint. Every `fleetctl` command is one call to it. These are the actions of this PRD, each one endpoint, one command and one MCP tool:

| `fleetctl` command | What it does | Permission |
|---|---|---|
| `device-type create <file>`, `list`, `show <name>`, `delete <name>` | Device types | `device_types` |
| `release create <file>`, `list`, `show <name>`, `delete <name>` | Releases | `releases` |
| `fleet create <file>`, `list`, `show <name>`, `set <name>`, `delete <name>` | Fleets; `set` changes the release, selector, update mode or config values | `fleets` |
| `device list`, `show <did>`, `label <did> k=v ...`, `override set <did>`, `override clear <did>`, `delete <did>` | Devices | `devices` |
| `enrollment token create`, `token list`, `token revoke <id>` | Enrollment tokens | `enrollments` |
| `enrollment list`, `approve <did>`, `deny <did>`, `reopen <did>` | Enrollment requests | `enrollments` |
| `audit list` | The audit log | `audit` |
| `ca show` | The trusted CA certificates | none: any credential |

`list` and `show` need the resource's `read` permission, every other action its `write`. `fleetctl` also carries apikit's own commands unchanged: `login`, `user`, `keys`, `tokens`, `admin` and `version`.

`fleetctl` writes JSON and nothing else to stdout, and human-readable messages to stderr. It never prompts: a `delete` needs `--confirm` and is refused without it. It exits 0 on success, 1 when the fleet service refused or failed, and 2 for a mistake on the client side (a missing argument, a file it cannot read, no credential), and in both failing cases prints the error envelope with its `error_type` to stdout. `fleetctl <command> --help --json` prints the command's arguments, flags and subcommands as JSON. The endpoint, the credential and the CA come from flags (`--endpoint-url`, `--api-key`, `--ca-file`), then `FLEETCTL_ENDPOINT_URL`, `FLEETCTL_API_KEY` and `FLEETCTL_CA_FILE`, then `$HOME/.fleetctl/config.toml`.

Lists return at most 100 items by default and 1000 with `--limit`, with a cursor for the next page. `fleetctl device list` filters by `--fleet`, `--type`, `--label k=v` and `--state`.

A command that starts something a device finishes later (the commands of `02-device-ota.md` and `03-device-metrics.md`, and `fleet set` when it changes the release) returns as soon as the fleet service has accepted it. With `--wait <seconds>`, at most 3600, it returns when every device it concerns has reached a resting state, printing each device's state; when the time runs out first it prints the states reached so far and exits 1 with `error_type` `timeout`. In this PRD, before any device reports, the resting state of a device is that its desired state has been worked out.

Failures, each as the error envelope with its HTTP status as `code` and its `error_type`: no credential or an unknown one, 401 `unauthenticated`; a personal access token without the permission, 403 `forbidden`; an unknown device, fleet, release or type, 404 with `unknown-device`, `unknown-fleet`, `unknown-release` or `unknown-device-type`; a name that exists already, 409 `already-exists`; a request body that is not valid, 400 `invalid-request` naming the field; deleting something still referred to (a device type with releases, fleets or devices; a release a fleet, a device or a type names), 409 `in-use` naming what refers to it. When the fleet service is unreachable, or its certificate is not signed by the given CA, `fleetctl` exits 2 with `error_type` `unreachable` or `untrusted-certificate`, after 30 s at most.

## Design Decisions

1. **Is this one PRD or several?** Three: this one for the fleet service and its interfaces, `02-device-ota.md` for the device and over-the-air updates, `03-device-metrics.md` for metrics. Why: The person's decision; one PRD had grown to 14 areas under an intent that no longer covered them.
2. **How do people and AI agents reach the fleet service?** Over HTTPS only: the REST API, `fleetctl` on top of it, and the MCP server. There is no web interface. Why: The person's decision.
3. **What is the fleet service built on?** github.com/txsvc/apikit: its server, credentials and permissions, and its CLI concept for `fleetctl`; both in Go. Why: The person's decision.
4. **How much may an AI agent do?** Everything a person may: full parity across REST, `fleetctl` and MCP, each action recorded with the user and credential that made it. Why: The person's decision; agents are first-class users.
5. **How do callers identify themselves?** People with the API key from `fleetctl login`, agents with permission-scoped personal access tokens; one tenant, organizations unused. Why: The person's decision; an agent can be given less than its owner.
6. **Who may log in as a person?** Any user of the configured identity provider (GitHub, Google, or an OpenID Connect provider such as Keycloak); whoever logs in is an operator with every permission, and the first becomes an admin. Limiting who may log in is done at the provider. Why: The person's decision; an admin can block a user.
7. **How does an AI agent get a token with no identity provider?** An admin creates a local user, one without an identity provider, and a personal access token for it; apikit does both since v0.5.0. Why: The person's decision.
8. **How does the fleet service come up the first time?** A bootstrap step: `make cloud-up` does it locally and leaves the admin token in a file, a one-time Job does it on OpenShift and leaves it in a Secret. Why: The person's decision; apikit's first start exits without serving.
9. **Where does the fleet service run?** As one process on a developer machine and on OpenShift from Kustomize manifests. Why: The person's decision; local devices need a local fleet service.
10. **How are connections secured?** TLS everywhere under the fleet service's own CA, locally too; on OpenShift cert-manager manages the CA and the certificates. apikit's server stays plain HTTP, so TLS ends in front of `fleetd`, at a local proxy and at the route. Why: The person's decisions, here and for apikit.
11. **What is the CLI called, and the server?** `fleetctl` and `fleetd`. Why: The person's decision.
12. **Where is the MCP server reached, and how are actions exposed?** At `/mcp` on the fleet service, over streamable HTTP, with the REST API's bearer credentials; one typed tool per action, named as the `fleetctl` command; no stdio server in `fleetctl`. Why: The person's decision; one place to authenticate and audit.
13. **Do long-running commands wait?** Not by default; `--wait <seconds>` (at most 3600) and the tools' `wait_seconds` (at most 300) block until every device concerned reaches a resting state. Why: The person's decision; an agent should not have to write a polling loop, and an MCP call should not outlive a client's timeout.
14. **Is there an audit log?** Yes: every operator change is recorded with user, credential, action, resource and request id; reads and what devices do are not recorded; entries are kept for 90 days. Why: The person's decision; with agents able to approve, who did what must be answerable.
15. **How does a device prove it may ask to enroll?** With a one-time enrollment token an operator issued; operator approval still follows. Why: The person's decision; a token keeps strangers from filling the list of pending requests.
16. **What happens after an enrollment is denied?** It stays `Rejected` until an operator reopens it with `fleetctl enrollment reopen`; no new token is needed. Why: The person's decision.
17. **Custom fleet service or flightctl?** A custom fleet service whose data model follows flightctl's, so a later move to flightctl or Red Hat Edge Manager stays possible. Why: Keeps the protocol in our hands now without closing off the product story.
18. **Can a fleet mix device types?** No: one device type per fleet, and a device type has one architecture. Why: A fleet then targets exactly one release, and a release names one OS image digest.
19. **What is a device's desired state?** One definition: the release and the update mode, each from the device's override, else its fleet, else a default, with config rendered from the fleet's values and the device's labels; the later PRDs add features and the metrics switch. Why: The earlier draft defined it three ways.
20. **Does readiness depend on anything but the database?** No. Why: A fleet service taken off its route because a neighbour is down answers nobody.
21. **Which commands does this PRD define?** The table in "REST API and fleetctl"; changing a fleet is `fleet set`, so that `fleet update` stays free for "update now" in `02-device-ota.md`. Why: Parity can only be checked against a list.
22. **Which registry holds the fleet service's image?** A configurable remote one, `quay.io` by default, with the namespace given in `NAMESPACE`. Why: The person's decision.
23. **Who signs device certificates?** cert-manager on OpenShift, at the fleet service's request, so the CA key stays out of the fleet service; the fleet service itself locally, where there is no cert-manager. Why: The person's decision.
24. **Where does TLS end on OpenShift?** At an edge route that reads the server certificate from cert-manager's Secret; route to pod is plain HTTP inside the cluster. Why: The person's decision; no proxy in the pod.
25. **Who creates the local CA?** `make cloud-up`, once, under `.fleetd/`; later runs reuse it. Why: The person's decision; local devices survive a restart of the fleet service.
26. **Is the CA ever replaced?** On OpenShift, by cert-manager on its schedule, with an overlap of 30 days described in `02-device-ota.md`; locally, no. Why: The person's decision.
27. **How does an operator get the CA certificate?** `fleetctl ca show`, open to any credential. Why: During a replacement every `fleetctl` and MCP client needs the new certificate before the old one stops being trusted.
28. **How is the PRD split into packages?** Six, implemented in this order: `01_fleet_service_core`, `02_fleet_catalog`, `03_fleets_and_devices`, `04_enrollment`, `05_mcp_server`, `06_fleet_service_openshift`. Why: The person's decision.
29. **In which form does the enrollment request carry the device's public key?** As a PKCS#10 certificate signing request in PEM form, for an ECDSA P-256 key, whose common name is the DID. Why: cert-manager signs only a signing request made with the device's private key, so the request must be one for both signers to issue the same certificate; it also proves the device holds the key. `02-device-ota.md` says "its public key" and has to say this instead.
30. **How is a request for the outcome signed?** With the header `X-Fleet-Timestamp`, an RFC 3339 time within 300 s of the fleet service's clock, and the header `X-Fleet-Signature`, the base64 ASN.1 ECDSA signature over the SHA-256 of `GET /enroll/requests/<did>` followed by a line feed and the timestamp. Why: The PRD requires a signed request and names no scheme; this one needs nothing but the key the device already has, and the timestamp keeps a recorded request from being replayed later.
31. **Where are the device's endpoints?** `POST /enroll/requests` and `GET /enroll/requests/<did>`, outside `/api/v1`. Why: Everything under `/api/v1` requires an operator credential; the device has none.
32. **What does a repeated enrollment request answer?** A request with the same token, DID and signing request as one already accepted is answered as the first was. Why: A device whose first answer was lost must not be locked out by its own used token.
33. **Can a deleted device enroll again?** Yes, with a new token: `did-in-use` holds only while a request for the DID is `Pending` or `Rejected` or a device with the DID exists. Why: `02-device-ota.md` has a deleted device start again with a new token.
34. **What does acting on a DID with no enrollment request answer?** 404 `unknown-enrollment`. Why: The PRD's `wrong-state` names the state the request is in, and such a DID has none.
35. **What may an unauthenticated caller learn?** Nothing: every refusal of a request for the outcome is 401 `unauthenticated`, whether the DID is unknown, the signature wrong or the timestamp stale. Why: The endpoint is open to the network, and a different answer for a known DID would let anyone list the fleet's devices.
36. **How large may an enrollment request be?** 16 KiB; a larger one is refused with 413. Why: The endpoint is unauthenticated, and a signing request with the few fields beside it is under 2 KiB.
37. **Which signer does this package have?** One, `local`: the fleet service signs with the CA key in the file `FLEETD_CA_KEY_FILE`, under the certificate in `FLEETD_CA_CERT_FILE`; `FLEETD_SIGNER` names the signer and is `local` when unset. `fleetd local up` passes both files. Why: The person's decision on who signs; the second value arrives with the OpenShift package.

## Dependencies

- The package `01_fleet_service_core` (draft): the fleet service, permissions, the audit log, the CA that `fleetd local up` creates, and `fleetctl`.
- The package `02_fleet_catalog` (draft): device types, and the list paging helper.
- The package `03_fleets_and_devices` (draft): the way to add a device, labels, and the working-out of desired state.
- github.com/txsvc/apikit v0.5.0 (commit ce6dd6f, 2026-12-11): the server, credentials, permissions and CLI command tree. It is the first release with what this PRD needs beyond the earlier ones: local users, a personal access token an admin creates for a local user, the permission checks exported from the root package, and a CA file setting in the CLI. It requires Go 1.27.
- An OpenShift cluster with cert-manager installed, and a persistent volume for the fleet service's database.
- A remote container registry (`quay.io` by default) that holds the fleet service's image.
- An identity provider with a client registered for the fleet service, needed only for `fleetctl login`: a GitHub or Google OAuth application, which apikit v0.5.0 supports, or an OpenID Connect provider such as Keycloak. The last needs a change to apikit that is specified in its `docs/prd/03-log-in-through-any-openid-connect-provider.md` and not yet implemented; so does `fleetctl login` without `--provider`, which until then means `--provider github`. Nothing else in this PRD waits for it.

## Verified External API

### github.com/txsvc/apikit v0.5.0

Read at tag v0.5.0 (commit ce6dd6f) in `docs/generated/apikit.txt`, `docs/custom-cli.md`, `docs/cli.md` and `docs/authentication.md`. Server: `LoadConfig() (*Config, error)`, `NewServer(cfg *Config, checker HealthChecker) *Server`, `OpenDatabase(path string) (*DB, error)`, `(*Server).MountHandlers(database *DB, permissions ...Permission) error` with `Permission{Resource, Action string}` (both `^[a-z0-9_]+$`), `(*Server).APIGroup() *echo.Group`, `(*Server).Echo() *echo.Echo`, `(*Server).Start() error`, `Bootstrap(ctx context.Context, database *DB, opts BootstrapOptions) error`, `GetAuthInfo(c echo.Context) *AuthInfo`, `WriteAPIErrorWithType(c echo.Context, code int, message, errorType string) error`. CLI: `RootCommand() *cobra.Command`, `LoginCmd()`, `UserCmd()`, `KeysCmd()`, `TokensCmd()`, `OrgsCmd()`, `AdminCmd()`, `CLIClientFromCmd(cmd *cobra.Command) (*CLIClient, error)`, `NewCLIClient(endpointURL, apiKey string) *CLIClient`, `(*CLIClient).DoRequest(ctx context.Context, method, path string, body any) (any, error)` with a 30 s timeout when the context has no deadline, `CLIPrintResult(cmd *cobra.Command, v any) error`, `CLIHandleError(cmd *cobra.Command, err error) error`, `NewCLIError(code int, message string) *CLIError`, `CLIExitCode(err error) int`. The CLI's config directory and environment prefix come from the build-time variable `internal/cli.TokenPrefix`.

Status: **verified**

### github.com/txsvc/apikit v0.5.0: local users, their tokens, permission checks and the CA file

Read at tag v0.5.0 in `docs/generated/apikit.txt`, `docs/cli.md`, `internal/handlers/users.go` and `internal/handlers/pat.go`. Permission checks, from the root package: `RequirePermission(c echo.Context, resourceType, action string) error`, `RequireAdmin(c echo.Context) error`, `RequireOwnerOrAdmin(c echo.Context, resourceOwnerID string) error`; a refusal is an `*echo.HTTPError` with status 403 and the message `forbidden`, which a handler returns unchanged. The admin token and any API key pass `RequirePermission` without a permission list; a personal access token never passes `RequireAdmin`. Local users: `POST /users` without `provider` and `provider_id` creates a user whose provider is `local` and whose provider id is its own id; the provider name `local` in a request is refused with 400 `provider "local" is reserved`; promoting a local user is refused with 409. Tokens: `POST /users/:id/tokens` and `admin tokens create <user_id|username|email> --name <name> --permissions <perms> [--expires <days>]`, with `--expires` 0, 30, 60 or 90 and 90 when left out; for a user that is not local the answer is 409 `tokens can be created only for local users`; the client call is `(*Client).CreateUserToken(ctx context.Context, userID string, req *CreateTokenRequest) (*PATFull, error)`. CA file: `--ca-file`, `<PREFIX>_CA_FILE` and `ca_file` in `config.toml`, trusted in addition to the system's authorities; `login` stores it as an absolute path; only the client `CLIClientFromCmd` returns carries it, one from `NewCLIClient` does not; a server certificate that fails verification gives a `CLIError` with code 2 and the message `server certificate is not trusted: <endpoint_url>: <reason>`, and no `error_type`: the `error_type` values `untrusted-certificate` and `unreachable` of this PRD are `fleetctl`'s own to add. Unchanged: the server has no TLS, so TLS ends in front of `fleetd`; the CLI prints `error_type` in its error envelope; `DoRequest` applies its 30 s timeout only when the context has no deadline, so `--wait` can run longer.

Status: **verified**

### github.com/modelcontextprotocol/go-sdk v1.9.1

Read in the package `mcp` of the repository at tag v1.9.1 (commit 028bb33, 2026-12-07): `shared.go`, `streamable.go` and `go doc`. `NewServer(impl *Implementation, options *ServerOptions) *Server` with `Implementation{Name, Title, ...}`; `AddTool[In, Out any](s *Server, t *Tool, h ToolHandlerFor[In, Out])` with `ToolHandlerFor[In, Out any] func(context.Context, *CallToolRequest, In) (*CallToolResult, Out, error)`; `CallToolRequest = ServerRequest[*CallToolParamsRaw]`, and `ServerRequest` has `Extra *RequestExtra` with `Header http.Header`, the HTTP request's headers, so a tool sees the caller's `Authorization` header. `NewStreamableHTTPHandler(getServer func(*http.Request) *Server, opts *StreamableHTTPOptions) *StreamableHTTPHandler` has `ServeHTTP(http.ResponseWriter, *http.Request)`, so it mounts on Echo as an `http.Handler`; `StreamableHTTPOptions` has `Stateless bool` and `JSONResponse bool`. The module requires Go 1.25.0. Not tried: a call through it.

Status: **verified**

### cert-manager on OpenShift

Read with `oc` on a live cluster (2026-12-11): OpenShift 4.22.25, Kubernetes v1.35.10, cert-manager Operator for Red Hat OpenShift v1.21.0 with cert-manager v1.21.3, and cert-manager's `openshift-routes` controller v0.12.0. The resources `issuers`, `clusterissuers`, `certificates` and `certificaterequests` of `cert-manager.io/v1` are served. A server-side dry run, which creates nothing, accepted: a self-signed `Issuer`; a `Certificate` with `isCA: true`, a 10-year duration and an ECDSA P-256 key, into a Secret; an `Issuer` of kind `ca` over that Secret; and a `CertificateRequest` to that issuer carrying a signing request with a DID as common name, `duration: 8760h` and the usages `client auth` and `digital signature`. So a device certificate can be issued either by the fleet service signing with the CA key from the Secret or by a `CertificateRequest`. No `CertificateRequestPolicy` exists and no approver-policy controller runs, so cert-manager's built-in approver approves requests. A route can carry a certificate from a Secret: `route.spec.tls.externalCertificate` exists on this cluster, and the `openshift-routes` controller is installed; passthrough routes are in use on the cluster as well. The cluster also has a `ClusterIssuer` `letsencrypt-prod`, which this PRD does not use. Not tried: issuing a certificate for real, a route serving one, and the right the router needs to read the Secret a route references.

Status: **verified**

## Glossary

- **fleet service**: New. The cloud service, `fleetd`, that holds device types, fleets, releases and devices, works out each device's desired state, and serves the REST API and the MCP server.
- **operator**: Whoever acts on the fleet service through the REST API, `fleetctl` or the MCP server: a person or an AI agent.
- **AI agent**: A program driven by a language model that acts as an operator, with a personal access token. Not the device's own software agents of `02-device-ota.md`.
- **personal access token (PAT)**: apikit's credential that carries a list of `resource:action` permissions and may do nothing else.
- **admin token**: apikit's credential made at the first start; it may do everything and belongs to no user.
- **device type**: A kind of device: a name, an OS image repository and one architecture.
- **release**: An immutable set of an OS image digest and apps for one device type.
- **fleet**: The devices of one type whose labels match the fleet's selector, with the release, update mode and config values they share.
- **override**: A release or update mode set for one device, which wins over its fleet's.
- **desired state**: What a device should run, as the fleet service works it out: the release and update mode from the device's override, else its fleet, else a default, with config rendered from the fleet's values and the device's labels.
- **enrollment token**: A one-time secret an operator issues that admits one enrollment request.
- **DID**: The device's unique identity, 32 hexadecimal characters; the common name of its certificate.
