# 03. Take fleetd's address and database from its own settings

Status: accepted (2026-12-11, package `01_fleet_service_core`)

## Context

The fleet service listens on a loopback address unless configured otherwise.
apikit's `config.toml` defaults `server.bind` to `0.0.0.0`, and a configured
bind cannot be told apart from the default.

## Decision

`fleetd serve` takes its listen address from `--addr`, else `FLEETD_ADDR`,
else `127.0.0.1:8080`, and its database from `--db`, else `FLEETD_DB`, else
apikit's `database.path`. Both win over `config.toml`'s `server.bind`,
`server.port` and `database.path`; the fleet service's own settings are
`FLEETD_` variables beside apikit's `config.toml` (`internal/fleetd/server.go`,
`Options`).

## Consequences

- A deployment that must listen on all interfaces (inside a pod) sets
  `FLEETD_ADDR=0.0.0.0:8080`.
- `server.bind` and `server.port` in `config.toml` have no effect.
