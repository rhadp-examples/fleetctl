# 02. Type client mistakes before a command runs, and leave apikit's commands as they are

Status: accepted (2026-12-11, package `01_fleet_service_core`)

## Context

`fleetctl` exits 2 with `error_type` `usage` for a mistake on the client
side. `fleetctl` also carries apikit's `login`, `user`, `keys`, `tokens`,
`admin` and `version` unchanged, so that it follows apikit's releases without
patches. apikit's commands return errors from inside their run that are not
the operator's mistake (for example `login` failing to fetch its providers),
and apikit's client drops the `error_type` of a refusal of the fleet service.

## Decision

- Every error raised **before** a command's run — cobra's parsing of
  commands, flags and arguments, apikit's credential resolution in the
  root's `PersistentPreRunE`, required flags — gets `error_type` `usage`,
  `code` 2 and exit 2, for every command. The root wraps apikit's
  `PersistentPreRunE` and marks the command's context when its run is
  reached (`internal/cli/root.go`); `cli.UsageError` types an error from a
  command that never reached its run (`internal/cli/errors.go`).
- Errors apikit's own commands raise **inside** their run keep apikit's
  envelope (`code`, `message`, no `error_type`) and apikit's exit code.
  A refusal of the fleet service through one of them is printed with its
  `code` and `message` (for example `{"code": 403, "message": "forbidden"}`
  for `admin users create` with a token that may not create users) and
  without the `error_type` the fleet service sent.

## Consequences

- Step 3.2 of the package asked for `usage` on every client mistake that
  reaches `main` without a type; this decision narrows it to mistakes found
  before the run.
- The smoke check of PATH-2 asserts the 403 of `admin users create` as
  apikit prints it, and asserts separately that the fleet service's answer
  to the same request carries `error_type` `forbidden`
  (`cmd/fleetctl/smoke_test.go`).
