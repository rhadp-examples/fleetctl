# 06_fleet_service_openshift: the fleet service's image

The package has `make images` build the fleet service's image from
`deploy/Containerfile` and push it to `$(REGISTRY)/$(NAMESPACE)/fleetd:$(TAG)`
and `:latest` (requirements 5.1 and 5.2, tasks 1.1 to 1.4), and its checks
of the cluster start from an image `make images` pushed. Neither the target
nor the Containerfile exists any more.
[ADR 31](../adr/31-build-the-container-images-in-github-actions-from-containers.md)
records the decision.

What the code does: GitHub Actions builds the image from
`containers/fleetd/Containerfile`, with Red Hat's Go toolset on a UBI 10
runtime, for amd64 and arm64, and pushes it as `ghcr.io/rhadp/fleetd`
(`.github/workflows/main.yaml` and `build.yaml`). The Makefile builds no
image of the fleet service, and the checks of `make images`
(`test/images`) are gone with it.

What holds as the package says: the image holds `fleetd` and `fleetctl`,
built with the Makefile's link flags, runs `fleetd serve` as any user id in
group 0, and has `/var/lib/fleetd` as its one writable path. The example
overlay names the image under both of the base's names, `fleetd` and
`fleetd-bootstrap`, now `ghcr.io/rhadp/fleetd:latest`; the checks of the
cluster take the image from `FLEETD_E2E_IMAGE`, wherever it was built.
