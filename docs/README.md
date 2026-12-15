# Overview

TBD: create a high-level overview, then link to the individual docs for details.

- [docs/broker.md](docs/broker.md): the MQTT broker between the devices and
  the fleet service: who it admits, the topics, the list of enrolled devices
  and its log.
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
- [docs/device.md](docs/device.md): the programs that run on a device, the
  socket between the host agent and the QM agent, the Rust workspace, the
  device image, the images a release names and devices in QEMU.
- [docs/openshift.md](docs/openshift.md): the image, the manifests, the
  first start as a Job, cert-manager's certificates and the checks on a
  cluster.
- [docs/devspace-build.md](docs/devspace-build.md): building the device
  image on OpenShift with caib through `make device-image`, from a DevSpace
  or any machine with caib.
- [docs/adr/](docs/adr/): the decisions the code alone does not show.