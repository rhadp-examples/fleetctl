# 30. Name the Go module after the organization the project moves to

Status: accepted (2026-12-14)

## Context

The Go module was `github.com/txsvc/fleetctl` from its first task on
(`01_fleet_service_core`, task 1.1). The project has since moved from the
`txsvc` organization to `rhadp`. The repository is at
`github.com/rhadp-examples/fleetctl` today, where the images are pushed too
(`ghcr.io/rhadp-examples`), and it will move to `github.com/rhadp/fleetctl`.

apikit, which the fleet service and `fleetctl` are built on, does not move:
it stays `github.com/txsvc/apikit`, at v0.5.0.

## Decision

**The module is `github.com/rhadp/fleetctl`.** `go.mod`, every import of
the module's own packages, and the paths the tests build
(`github.com/rhadp/fleetctl/cmd/...`) name it. The path is where the
repository will be, not where it is today: the module is named once, for
its lasting home, so that the move does not rename it again.

**apikit's paths stay as they are.** The imports of
`github.com/txsvc/apikit` and the link flags that set its variables
(`FLEETCTL_LDFLAGS` and `FLEETD_LDFLAGS` in the Makefile,
`testutil.FleetctlLDFlags`) name apikit's packages, not this module's, and
keep `github.com/txsvc/apikit`. They are not left over from the rename.

**The spec packages and PRDs name the new path.** The text of the packages
`01_fleet_service_core` to `05_mcp_server` and of the PRDs
`01-fleet-service` and `02-device-ota` was changed to name
`github.com/rhadp/fleetctl`; [the errata](../errata/go_module_path.md) say
what that leaves behind.

**Nothing else is renamed.** The Rust crates, the binaries, the images'
names and registry, the configuration and every interface (REST, MCP,
MQTT topics) are unchanged.

## Consequences

- Until the repository moves, the module's path names no repository:
  `go install github.com/rhadp/fleetctl/cmd/fleetctl@latest` and `go get`
  by that path fail. Building from a clone (`make build`, `go build ./...`)
  works, since nothing outside the repository imports the module (its
  packages are under `internal/`).
- When the repository moves, the remote and the images' registry
  (`ghcr.io/rhadp-examples`) are a change of their own; the module is not
  renamed again.
- `gofmt` sorts imports by path, so in every file that imports both, the
  module's own packages now come before `github.com/txsvc/apikit`.
- A branch made before the rename imports `github.com/txsvc/fleetctl/...`:
  merged as it is, it does not build. Its imports are renamed before it is
  merged.
