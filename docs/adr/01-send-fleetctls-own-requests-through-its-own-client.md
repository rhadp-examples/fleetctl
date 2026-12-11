# 01. Send fleetctl's own requests through its own client

Status: accepted (2026-12-11, package `01_fleet_service_core`)

## Context

`fleetctl` must print the fleet service's error envelope, `error_type`
included, when the fleet service refuses a request (exit 1), and must tell
`unreachable` and `untrusted-certificate` apart on the client side (exit 2).
apikit v0.5.0's `CLIClient` (`DoRequest`, `DoRequestRaw`) decodes only
`code` and `message` from an error answer and drops `error_type`, and turns
every transport failure into a code-2 error without a type. Its HTTP client,
the one that trusts the CA file, is unexported.

## Decision

The commands this repository adds (`ca show`, `audit list`, and those of
later packages) send their request through `internal/cli.Client`:

- the endpoint URL and the credential come from `apikit.CLIClientFromCmd`,
  so their resolution (flags, `FLEETCTL_*`, `config.toml`) and its refusals
  stay apikit's;
- the CA file is resolved as apikit resolves it (`--ca-file`,
  `FLEETCTL_CA_FILE`, `ca_file` in `$FLEETCTL_CONFIG_DIR` or
  `$HOME/.fleetctl/config.toml`) and trusted in addition to the system's
  authorities;
- each request is bounded to 30 s;
- an answer of 400 or above becomes `*cli.APIError` with the server's
  `code`, `message` and `error_type` (exit 1); a failure on the client side
  becomes `*cli.ClientError` typed `unreachable`, `untrusted-certificate` or
  `usage` (exit 2).

## Consequences

- The fleet service's `error_type` reaches the operator for every command of
  this repository.
- The resolution of the CA file exists twice, in apikit and here; the
  prefix `fleetctl` is a constant here because apikit does not export its
  `TokenPrefix`.
- apikit's own commands keep apikit's client and its envelope without
  `error_type` (ADR 02).
- `Client.Do` caps every request at 30 s; a later `--wait` needs its own
  bound.
