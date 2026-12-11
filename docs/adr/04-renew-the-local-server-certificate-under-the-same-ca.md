# 04. Renew the local server certificate under the same CA

Status: accepted (2026-12-11, package `01_fleet_service_core`)

## Context

`fleetd local up` reuses the CA, the server certificate, the admin token and
the database on every run after the first, so that devices enrolled earlier
keep working. The CA is valid for 10 years. Clients on macOS and iOS refuse a
TLS server certificate valid for more than 825 days.

## Decision

The server certificate is issued for 825 days. `fleetd local up` reuses it
unless it is not signed by the state directory's CA, expires within 30
days, or misses a name or an address the machine now has; then it issues a
new one under the same CA
(`internal/local/local.go`, `ensureCerts`). The CA and the admin token are
always reused.

## Consequences

- A run more than about two years after the first replaces `server.crt` and
  `server.key`; clients that trust `ca.crt` see no difference.
- The CA is never replaced locally.
