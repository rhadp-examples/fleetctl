# The Go module's path: github.com/rhadp/fleetctl, once github.com/txsvc/fleetctl

The Go module was `github.com/txsvc/fleetctl` and is now
`github.com/rhadp/fleetctl`, because the project moved from the `txsvc`
organization to `rhadp`
([ADR 30](../adr/30-name-the-go-module-after-the-organization-the-project-moves-to.md)).

**The packages' text was changed after they were done.** The packages
`01_fleet_service_core` to `05_mcp_server` and the PRDs `01-fleet-service`
and `02-device-ota` were written, and implemented, with
`github.com/txsvc/fleetctl`. Their text now names `github.com/rhadp/fleetctl`,
where they name the module: the Go constraint of each package's `prd.md`
and `spec.md` and of the two PRDs, and task 1.1 of `01_fleet_service_core`
(in its `tasks.json` and `spec.md`), which creates the module. That task,
recorded done, created it as `github.com/txsvc/fleetctl`; the rename is not
a task of any package.

**What still names the old path.** The history before the rename, and every
branch made from it, imports `github.com/txsvc/fleetctl/...`. The packages
from `06` on do not name the module.

**What is no old path.** `github.com/txsvc/apikit` is apikit's own path and
is unchanged: its imports, and the link flags that set
`github.com/txsvc/apikit/internal/cli.TokenPrefix`, `Version` and `Build`
and `github.com/txsvc/apikit.Version`, `Commit` and `BuildTime`, are right
as they are.

**The repository is not yet at the module's path.** It is at
`github.com/rhadp-examples/fleetctl` until it moves to
`github.com/rhadp/fleetctl`; until then the module cannot be fetched by its
path.
