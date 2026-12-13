# 06. Serve MCP tools through the REST handlers

Status: accepted (2026-12-11, package `05_mcp_server`)

## Context

The fleet service offers every action of its REST API as an MCP tool at
`/mcp`, on the same port, with the same bearer credentials. A tool has to
return the data the REST endpoint returns, be held to the same permissions,
refuse with the same `code` and `error_type`, and leave the same audit entry.
The tools of later packages have to get all of that as well, without each one
repeating it.

The fleet service listens on the loopback interface locally, behind the TLS
proxy of `internal/local/proxy.go`, which forwards the client's `Host` header.
The MCP Go SDK protects a loopback server against DNS rebinding by answering
403 to a request whose `Host` is not a loopback name, which is every request
that comes through the proxy.

## Decision

- Each tool does its action by sending the action's REST request to the
  fleet service's own Echo handler, in process (`internal/mcpserver`,
  `Action.handle` and `Action.send`): the path under `/api/v1`, the caller's `Authorization`
  header copied from the MCP request, and no `X-Request-ID`, so that the
  request gets an id of its own. apikit's authentication, the permission
  checks, the error-type middleware and the audit middleware run on that
  request as on any other. The answer becomes the tool's result: the JSON as
  structured content and as text, `{}` for an answer without a body, and a
  refusal as a tool error whose content is the error envelope.
- `internal/mcpserver` does not import `internal/fleetd`; the fleet service
  passes it the handler to send requests to and the database to check
  credentials against (`mcpserver.Config`).
- Every request to `/mcp` is authenticated before the SDK sees it, with
  apikit's `ValidateCredential` on its `Authorization` header: none or an
  unknown credential is answered 401 `unauthenticated`, a blocked user's
  credential 403 `forbidden`, with the error envelope.
- The SDK's protection against DNS rebinding is turned off
  (`DisableLocalhostProtection`): every request carries a bearer credential,
  which a page that rebinds a name to the loopback address does not hold.
- The streamable HTTP transport is stateless with JSON responses: every
  request carries its credential and is answered on its own, and there is no
  session to lose when the fleet service restarts. One MCP server, with its
  tools, is built at start and serves every request.
- A call's arguments are checked against the tool's input schema before any
  REST request is made; a mismatch is a tool error `invalid-request` whose
  message names the argument.
- An action is described once, as an `mcpserver.Action`: its tool's name and
  description, the REST method and path, and its typed arguments
  (`mcpserver.Arg`), with `Confirms` set for an action that deletes an object.
  The package's own actions are built in; another part of the fleet service
  passes its actions in `mcpserver.Config.Actions` before the server is
  built, and its tools follow every rule above. `fleetd.Options.Extensions`
  adds a part's permissions, routes under `/api/v1` and actions to the fleet
  service; the fleet service's own parts are wired in `newServer`.
- Building the MCP server checks every tool's name: a name registered twice,
  or one with no `fleetctl` command of that name, is an error that names the
  tool, and `fleetd.New` returns it, so `fleetd serve` exits non-zero. The
  command names are those of `cli.NewRoot()`'s tree below apikit's own
  commands (`mcpserver.FleetctlCommands`), words joined by `_` and `-` read
  as `_`; they are an input of the check (`Config.Commands`,
  `fleetd.Options.Commands`), so that a test can register an action without
  adding a command to `fleetctl`. A command may instead name the tool it is
  offered as, so that several commands are one tool
  ([ADR 26](26-offer-several-fleetctl-commands-as-one-mcp-tool.md)).
  The same check refuses an action that cannot be sent as it is described
  (`checkSendable`): a method other than GET, POST, PUT, PATCH or DELETE, a
  path segment no argument names, a path argument that is not a required
  string, a GET argument a query cannot carry, a DELETE argument outside the
  path, or a whole-body argument beside other body arguments.
- An integer argument is a JSON number without a fraction, never a string;
  `1e2` and `5.0` are taken as `100` and `5` and sent in that form.

## Consequences

- A tool cannot drift from its endpoint: data, permissions, refusals and
  audit entries come from the same handler. A later package that adds an
  endpoint adds its tool by describing the action, not by writing a handler,
  and the fleet service does not start until the action has a `fleetctl`
  command of the same name, or one that names it as its tool
  ([ADR 26](26-offer-several-fleetctl-commands-as-one-mcp-tool.md)).
- `fleetd` links `fleetctl`'s command tree, to read the command names at
  start.
- The request to `/mcp` itself is outside `/api/v1` and is never audited; the
  in-process REST request of a changing tool is, with the caller's user and
  credential.
- A tool call costs one more pass through Echo's middleware than the REST
  request alone.
- The SDK answers requests other than POST with 405, after the credential
  check.
