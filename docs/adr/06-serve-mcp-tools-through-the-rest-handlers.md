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
  `action.handle`): the path under `/api/v1`, the caller's `Authorization`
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

## Consequences

- A tool cannot drift from its endpoint: data, permissions, refusals and
  audit entries come from the same handler. A later package that adds an
  endpoint adds its tool by describing the action, not by writing a handler.
- The request to `/mcp` itself is outside `/api/v1` and is never audited; the
  in-process REST request of a changing tool is, with the caller's user and
  credential.
- A tool call costs one more pass through Echo's middleware than the REST
  request alone.
- The SDK answers requests other than POST with 405, after the credential
  check.
