# 26. Offer several fleetctl commands as one MCP tool

Status: accepted (2026-12-13, package `16_metrics_desired_state`). Amends
the naming rule of
[ADR 06](06-serve-mcp-tools-through-the-rest-handlers.md).

## Context

[ADR 06](06-serve-mcp-tools-through-the-rest-handlers.md) names each MCP
tool after exactly one `fleetctl` command: the command's words below the
root joined by `_`, a `-` read as `_`. Building the MCP server refuses a tool
with no command of its name (`checkActions` in
`internal/mcpserver/registry.go`, against `mcpserver.FleetctlCommands`), so
`fleetd serve` does not start, and the parity test of `internal/mcpserver`
asks every command to have the tool of its name and every tool a command.

The metrics setting of a fleet or of a device is switched by five commands:
`fleet metrics enable|disable <fleet>` and
`device metrics enable|disable|clear <did>`. Its tools are two:
`metrics_set`, which is the PUT of the fleet's or the device's setting,
with exactly one of `fleet` and `device` and the boolean `enabled`, and
`metrics_clear`, the DELETE of a device's setting. For an agent, enable and
disable differ in one argument, as the fleet and the device do for
`feature_add`; for an operator, `enable` and `disable` read better than a
flag `--enabled false`. Under ADR 06's rule each command would need a tool
of its own name, five tools for two actions.

## Decision

- A `fleetctl` command may name the tool it is offered as, through its
  annotation `tool`, such as `"tool": "metrics_set"`. A command without
  that annotation is offered as the tool of its words joined by `_`, as
  ADR 06 says.
- `mcpserver.FleetctlCommands` returns the tool name of every command so
  derived, each once, sorted. `checkActions` takes those names: a tool is
  offered when at least one command names it, by its words or by its
  annotation.
- The parity test maps each command to its tool by the same rule. Every
  command has exactly one tool and every tool at least one command. A tool
  of one command sends the method and the path the command's annotations
  name (and its `or_path`, for a command over two endpoints). A tool of
  several commands sends, by its arguments, the request of each: every one
  of its commands names the tool's method and one of its two paths, `Path`
  or `OrPath`, as its `path`, and each of those paths is some command's.
- The commands of one tool therefore name the endpoint in the tool's own
  segment names: `fleet metrics enable|disable` the path
  `/fleets/:fleet/metrics` and `device metrics enable|disable` the path
  `/devices/:device/metrics` of `metrics_set`, and `device metrics clear`
  the path `/devices/:did/metrics` of `metrics_clear`.

## Consequences

- A setting that `fleetctl` switches by verbs (`enable`, `disable`) is one
  tool with a boolean argument, and the rest of ADR 06 holds for it as for
  any tool: the same handlers, permissions, refusals and audit entries.
- The name of such a tool is no longer read off its command; `fleetctl`'s
  command tree says it in the annotation, and the parity test fails when a
  command names a tool that does not exist or a tool's commands do not
  cover its endpoints.
- A tool still cannot exist without a command: the fleet service does not
  start until some command is offered as it.
