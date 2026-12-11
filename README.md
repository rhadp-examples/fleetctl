# fleetctl

Fleet Control - Experiments with managing fleets of AutoSD devices

The repository builds two programs, both in Go (module
`github.com/txsvc/fleetctl`), on [apikit](https://github.com/txsvc/apikit)
v0.5.0:

- `fleetd`, the fleet service: apikit's REST API under `/api/v1` with the
  fleet's permissions, the CA endpoint, the audit log, device types and
  releases, fleets and devices with each device's desired state, and the
  enrollment of devices with one-time tokens and operator approval, the
  MCP server at `/mcp` with one tool for every action, plus the commands
  that run it locally behind a TLS proxy.
- `fleetctl`, the CLI people and AI agents drive the fleet service with. It
  prints JSON only on stdout and never prompts.

## Building and checking

Go 1.27 is the only tool needed.

```sh
make build   # bin/fleetd and bin/fleetctl
make check   # gofmt check, go vet ./..., go test ./... -count=1
```

## Running the fleet service locally

```sh
ADMIN_EMAIL=you@example.com make cloud-up
```

The first run does apikit's first start with `ADMIN_EMAIL`, keeps the admin
token in `.fleetd/admin-token` (mode 0600), creates a certificate authority
(valid for 10 years) and a server certificate for `localhost` and the
machine's addresses, starts `fleetd serve` on `127.0.0.1:8080` and the TLS
proxy on port 8443, and prints one JSON object once the fleet service answers
through the proxy:

```json
{"endpoint_url":"https://localhost:8443","admin_token_file":"/abs/path/.fleetd/admin-token","ca_file":"/abs/path/.fleetd/ca.crt"}
```

Later runs reuse the CA, the server certificate, the admin token and the
database, need no `ADMIN_EMAIL`, and print the same. `make cloud-down` stops
both processes and keeps `.fleetd/`. `STATE_DIR=<dir>` selects another state
directory. A first run without `ADMIN_EMAIL`, or with port 8080 or 8443 in
use, starts nothing and exits non-zero naming the variable or the port.

Pass the three printed values to `fleetctl`:

```sh
bin/fleetctl ca show \
  --endpoint-url https://localhost:8443 \
  --api-key "$(cat .fleetd/admin-token)" \
  --ca-file .fleetd/ca.crt
```

or set `FLEETCTL_ENDPOINT_URL`, `FLEETCTL_API_KEY` and `FLEETCTL_CA_FILE`, or
put `endpoint_url`, `api_key` and `ca_file` in `~/.fleetctl/config.toml`.

## Documentation

- [docs/cli.md](docs/cli.md): `fleetctl` and `fleetd`, their commands,
  settings, output and exit codes.
- [docs/api.md](docs/api.md): the REST API, its errors, permissions and the
  audit log; [api/openapi.yaml](api/openapi.yaml) describes the fleet
  service's own endpoints.
- [docs/mcp.md](docs/mcp.md): the MCP server for AI agents, its tools,
  results and refusals, and how another part of the fleet service adds tools.
- [docs/desired-state.md](docs/desired-state.md): fleet membership and how
  each device's desired state is worked out.
- [docs/enrollment.md](docs/enrollment.md): how a device enrolls, its
  endpoints, the signed request for the outcome, and the signer.
- [docs/adr/](docs/adr/): the decisions the code alone does not show.
